package server

import (
	"context"
	"errors"
	"testing"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// pendingRuntime answers every create's wait with a pending snapshot. It embeds
// no runtime, so a call to anything else panics.
type pendingRuntime struct {
	sandboxruntime.Runtime
	asked int
}

// CreateSandbox answers as a create does when it waits for its plan's snapshot
// before it is accepted: with nothing run, so the source pull marked on its
// context is never started.
func (p *pendingRuntime) FenceDestinations(context.Context, *workerapimodel.PoolSandboxCreateRequest) error {
	return nil
}

func (p *pendingRuntime) CreateSandbox(context.Context, *workerapimodel.PoolSandboxCreateRequest, bool) (*sandboxruntime.Sandbox, error) {
	p.asked++
	return nil, &sandboxruntime.SnapshotPendingError{Reason: "its plan's snapshot is being built"}
}

// A create that waits for its plan's snapshot answers the wait before it pulls
// a source (the runtime starts the pull once it accepts the create): the control plane asks again every
// few seconds, and each ask would otherwise fetch every remote source.
func TestAWaitingCreatePullsNothingAndCreatesNothing(t *testing.T) {
	runtime := &pendingRuntime{}
	service := &sandboxService{identity: Identity{ProjectID: "proj_1", PoolID: "pool_1"}, runtime: runtime}
	req := &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sbx_1", PullSources: workerapi.NewOptBool(true)}
	_, err := service.PoolCreateSandbox(context.Background(), req, workerapi.PoolCreateSandboxParams{ProjectId: "proj_1", PoolId: "pool_1"})
	var status statusError
	if !errors.As(err, &status) || status.status != 425 {
		t.Fatalf("PoolCreateSandbox = %v, want a 425", err)
	}
	if runtime.asked != 1 {
		t.Fatalf("the runtime was asked %d times, want 1", runtime.asked)
	}
}
