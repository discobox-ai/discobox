package poolruntime

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// What a pool agent answers from its own records when asked, and does not
// report (ADR 27-01-01-163): its snapshots, and its sandboxes' processes.

// PoolSnapshots lists the pool's snapshots as its agent does now.
func (p *Provider) PoolSnapshots(ctx context.Context, pool *model.Pool) (*poolapimodel.PoolSnapshots, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	agent, err := p.agentClientForPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	client, release, err := agent.poolClient(sandbox.SandboxRef{ProjectID: pool.ProjectID}, poolagentauth.ScopeSnapshotRead)
	if err != nil {
		return nil, err
	}
	defer release()
	snapshots, err := client.PoolListSnapshots(ctx, poolclient.PoolListSnapshotsParams{ProjectId: pool.ProjectID, PoolId: agent.poolID})
	if err != nil {
		return nil, liveReadError(err)
	}
	return snapshots, nil
}

// PoolProcesses lists the busiest processes of the pool's running sandboxes.
func (p *Provider) PoolProcesses(ctx context.Context, pool *model.Pool) (*poolapimodel.PoolProcesses, error) {
	if pool == nil {
		return nil, fmt.Errorf("pool is required")
	}
	agent, err := p.agentClientForPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	client, release, err := agent.poolClient(sandbox.SandboxRef{ProjectID: pool.ProjectID}, poolagentauth.ScopeProcessRead)
	if err != nil {
		return nil, err
	}
	defer release()
	processes, err := client.PoolListProcesses(ctx, poolclient.PoolListProcessesParams{ProjectId: pool.ProjectID, PoolId: agent.poolID})
	if err != nil {
		return nil, liveReadError(err)
	}
	return processes, nil
}

// liveReadError keeps the status and the words of an agent that answered with
// an error: these reads have no sandbox or operation for mapPoolClientError to
// read the status as being about. A 503 is the pool unavailable, here as there.
func liveReadError(err error) error {
	var answered *poolclient.ErrorModelStatusCode
	if errors.As(err, &answered) && answered.StatusCode != http.StatusServiceUnavailable {
		return apperrors.NewStatusError(answered.StatusCode, poolClientErrorMessage(answered))
	}
	return mapPoolClientError(err)
}
