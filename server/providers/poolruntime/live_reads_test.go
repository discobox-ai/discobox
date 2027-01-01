package poolruntime

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

func liveReadProvider(t *testing.T, handler http.Handler, token string) *Provider {
	t.Helper()
	agent := httptest.NewServer(handler)
	t.Cleanup(agent.Close)
	return New(&testRuntimeProvider{baseURL: agent.URL, client: agent.Client(), token: token},
		sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: activePool("pool-1"), schedulable: true}, nil, nil, nil)
}

// A pool's snapshots and processes are read from its agent, with the scopes
// its routes need.
func TestPoolProviderReadsSnapshotsAndProcessesFromTheAgent(t *testing.T) {
	controlPlaneKey, token := newPoolAgentTestAuth(t, "project-1", "pool-1", poolagentserver.ScopeSnapshotRead, poolagentserver.ScopeProcessRead)
	runtime := sandboxruntime.NewMemorySandboxRuntime()
	if _, err := runtime.CreateSandbox(t.Context(), &poolapimodel.PoolSandboxCreateRequest{SandboxId: "box-a"}); err != nil {
		t.Fatal(err)
	}
	observedAt := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	router, err := poolagentserver.NewRouter(poolagentserver.Config{
		Identity: poolagentserver.Identity{ProjectID: "project-1", PoolID: "pool-1"}, Runtime: runtime, ControlPlanePublicKey: controlPlaneKey,
		Processes: func(sandboxID string) (poolapimodel.SandboxProcesses, bool) {
			return poolapimodel.SandboxProcesses{SandboxId: sandboxID, ObservedAt: poolclient.NewOptDateTime(observedAt), Processes: []poolapimodel.ProcessUsage{{Pid: 7, Command: "go"}}}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	provider := liveReadProvider(t, router, token)
	snapshots, err := provider.PoolSnapshots(t.Context(), activePool("pool-1"))
	if err != nil || snapshots.Held == nil || len(snapshots.Held) != 0 {
		t.Errorf("snapshots = %+v, %v; want none held", snapshots, err)
	}
	processes, err := provider.PoolProcesses(t.Context(), activePool("pool-1"))
	if err != nil || len(processes.Sandboxes) != 1 || processes.Sandboxes[0].SandboxId != "box-a" || processes.Sandboxes[0].Processes[0].Command != "go" {
		t.Errorf("processes = %+v, %v", processes, err)
	}
}

// An agent from before the routes is told from one that fails, and an answer
// that is not a list is an error, never an empty list.
func TestPoolProviderTellsAnAgentWithoutTheReadsFromOneThatFails(t *testing.T) {
	old := liveReadProvider(t, http.NotFoundHandler(), "token")
	if _, err := old.PoolSnapshots(t.Context(), activePool("pool-1")); !errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Errorf("an old agent = %v, want ErrPoolAgentUnsupported", err)
	}
	if _, err := old.PoolProcesses(t.Context(), activePool("pool-1")); !errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Errorf("an old agent = %v, want ErrPoolAgentUnsupported", err)
	}
	for name, answer := range map[string]http.HandlerFunc{
		"fails": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"status":500,"detail":"list the pool's snapshots: the image store is away"}`))
		},
		"answers something else": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
	} {
		snapshots, err := liveReadProvider(t, answer, "token").PoolSnapshots(t.Context(), activePool("pool-1"))
		if err == nil || errors.Is(err, sandbox.ErrPoolAgentUnsupported) || snapshots != nil {
			t.Errorf("an agent that %s: %+v, %v, want an error of its own", name, snapshots, err)
		}
		var status apperrors.StatusError
		if name == "fails" && (!errors.As(err, &status) || status.Status != http.StatusInternalServerError || status.Message != "list the pool's snapshots: the image store is away") {
			t.Errorf("error = %#v, want the agent's status and its words", err)
		}
	}
}
