package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// What the pool answers from its own records when someone asks, and does not
// report (ADR 27-01-01-163): its snapshots, and its sandboxes' busiest
// processes. Neither reaches a sandbox.

// registerLiveReadRoutes wires the read of one sandbox's processes. It is not
// in the generated API, as the two reads of the whole pool are, because its
// refusal of a stopped sandbox is requireRunning's: a 409 with a header that the
// generated error cannot carry.
//
// Only a running sandbox has processes, so a stopped one is refused like a
// read of what is inside it, though the pool answers this one. No token starts
// a sandbox here, whatever use it is marked for.
func registerLiveReadRoutes(router chi.Router, service *sandboxService) {
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/processes", service.requireRunning(refuseBooting, service.sandboxProcessesHandler()))
}

// PoolListSnapshots lists the pool's snapshots at this moment. A listing that
// fails is an error, never an empty list.
func (s *sandboxService) PoolListSnapshots(ctx context.Context, params workerapi.PoolListSnapshotsParams) (*workerapimodel.PoolSnapshots, error) {
	if err := s.authorizeWholePool(ctx, params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	report, err := s.runtime.Snapshots(ctx)
	if err != nil {
		return nil, newStatusError(statusCodeForTreeError(err), "list the pool's snapshots: "+err.Error())
	}
	// The runtime's report is already the contract's JSON.
	body, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("encode the pool's snapshots: %w", err)
	}
	var snapshots workerapimodel.PoolSnapshots
	if err := snapshots.UnmarshalJSON(body); err != nil {
		return nil, fmt.Errorf("encode the pool's snapshots: %w", err)
	}
	return &snapshots, nil
}

// PoolListProcesses lists the busiest processes of the pool's running
// sandboxes.
func (s *sandboxService) PoolListProcesses(ctx context.Context, params workerapi.PoolListProcessesParams) (*workerapimodel.PoolProcesses, error) {
	if err := s.authorizeWholePool(ctx, params.ProjectId, params.PoolId); err != nil {
		return nil, err
	}
	sandboxes, err := s.runtime.ListSandboxes(ctx)
	if err != nil {
		return nil, newStatusError(statusCodeForTreeError(err), "list the pool's discoboxes: "+err.Error())
	}
	out := &workerapimodel.PoolProcesses{Sandboxes: []workerapimodel.SandboxProcesses{}}
	for _, sb := range sandboxes {
		if sb == nil || sb.SandboxID == "" || sb.Status != sandboxruntime.StatusRunning || s.runtime.SandboxBooting(sb.SandboxID) {
			continue
		}
		out.Sandboxes = append(out.Sandboxes, s.sandboxProcesses(sb.SandboxID))
	}
	slices.SortFunc(out.Sandboxes, func(x, y workerapimodel.SandboxProcesses) int { return strings.Compare(x.SandboxId, y.SandboxId) })
	return out, nil
}

// authorizeWholePool is authorize for an answer about every sandbox of the
// pool, which a token that names one may not read.
func (s *sandboxService) authorizeWholePool(ctx context.Context, projectID, poolID string) error {
	if err := s.authorize(projectID, poolID); err != nil {
		return err
	}
	if claims, _ := SignedTokenClaimsFromContext(ctx); claims.SandboxID != "" {
		return newStatusError(http.StatusForbidden, http.StatusText(http.StatusForbidden))
	}
	return nil
}

// sandboxProcesses is what was last ranked of a running sandbox. One not
// measured yet has no sample time, which is a different claim from one with no
// processes.
func (s *sandboxService) sandboxProcesses(sandboxID string) workerapimodel.SandboxProcesses {
	if s.processes != nil {
		if found, ok := s.processes(sandboxID); ok {
			return found
		}
	}
	return workerapimodel.SandboxProcesses{SandboxId: sandboxID, Processes: []workerapimodel.ProcessUsage{}}
}

func (s *sandboxService) sandboxProcessesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeTree(r, ScopeProcessRead); err != nil {
			writeProblem(w, statusCodeForTreeError(err), err.Error())
			return
		}
		// requireRunning passes on a sandbox it cannot read, for the route to refuse.
		sandboxID := chi.URLParam(r, "sandboxId")
		if _, err := s.runtime.GetSandbox(r.Context(), sandboxID); err != nil {
			writeProblem(w, statusCodeForTreeError(err), err.Error())
			return
		}
		processes := s.sandboxProcesses(sandboxID)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(&processes); err != nil {
			slog.Warn("answer a read of a sandbox's processes", "error", err)
		}
	})
}
