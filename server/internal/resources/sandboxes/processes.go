package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

const (
	// sandboxProcessesTimeout bounds asking a pool agent for what it already
	// holds.
	sandboxProcessesTimeout = 10 * time.Second
	// maxSandboxProcesses bounds what its answer makes the server hold: ten
	// processes, whose command lines the sandbox wrote.
	maxSandboxProcesses = 4 << 20
)

// SandboxProcesses lists a running sandbox's busiest processes, as its pool's
// agent last ranked them (ADR 27-01-01-163 §2). The request goes no further
// than the pool agent, and carries an observe, so it starts no sandbox.
func (s *Service) SandboxProcesses(ctx context.Context, projectID, sandboxID string) (*apimodel.SandboxProcesses, error) {
	// The roles of a sandbox and a workload do not list this route. Refused
	// here too, since a command line can hold a secret (§4).
	if principal, ok := auth.PrincipalFromContext(ctx); ok && services.ReadsAsProgram(principal) {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "a discobox's processes are not read by another discobox or a workload")
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxProcessesTimeout)
	defer cancel()
	lease, sandboxModel, err := s.AcquireRunningSandboxHTTPClient(ctx, projectID, sandboxID, []string{poolagentauth.ScopeProcessRead}, services.SandboxObserve)
	if errors.Is(err, sandbox.ErrNotRunning) {
		return nil, s.SandboxNotRunning(ctx, projectID, sandboxID)
	}
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	target, err := sandboxagentclient.TargetURL(lease.BaseURL, sandboxModel.ProjectID, sandboxModel.PoolID, sandboxModel.ID, "/processes")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := sandboxagentclient.HTTPClient(lease).Do(req)
	if err != nil {
		return nil, apperrors.StatusError{Status: http.StatusBadGateway, Message: "the discobox's pool could not be reached; try again once it is connected", Cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict && resp.Header.Get(poolapimodel.SandboxNotRunningHeader) != "" {
		return nil, s.SandboxNotRunning(ctx, projectID, sandboxID)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSandboxProcesses))
	if err != nil {
		return nil, apperrors.StatusError{Status: http.StatusBadGateway, Message: "the discobox's pool stopped answering", Cause: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, sandboxProcessesRefusal(resp, body, sandboxModel.PoolID)
	}
	var processes apimodel.SandboxProcesses
	if err := processes.UnmarshalJSON(body); err != nil {
		return nil, apperrors.StatusError{Status: http.StatusBadGateway, Message: "the discobox's pool answered with processes that cannot be read", Cause: err}
	}
	return &processes, nil
}

// sandboxProcessesRefusal is the pool agent's refusal in its own words. The
// router's plain 404 is an agent from before the route.
func sandboxProcessesRefusal(resp *http.Response, body []byte, poolID string) error {
	var problem struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &problem) == nil && problem.Detail != "" {
		return apperrors.NewStatusError(resp.StatusCode, problem.Detail)
	}
	if resp.StatusCode == http.StatusNotFound {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("the agent of pool %s is too old to be asked for a discobox's processes; upgrade the pool", poolID))
	}
	return apperrors.NewStatusError(http.StatusBadGateway, fmt.Sprintf("the discobox's pool refused to list its processes: %s", strings.TrimSpace(resp.Status)))
}
