package server

import (
	"context"
	"errors"
	"testing"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// fenceRuntime records the order of the calls a create makes. It embeds no
// runtime, so a call to anything else panics.
type fenceRuntime struct {
	sandboxruntime.Runtime
	calls    []string
	fenceErr error
}

func (f *fenceRuntime) AwaitSnapshot(context.Context, *workerapimodel.PoolSandboxCreateRequest) error {
	f.calls = append(f.calls, "await")
	return nil
}

func (f *fenceRuntime) FenceDestinations(context.Context, *workerapimodel.PoolSandboxCreateRequest) error {
	f.calls = append(f.calls, "fence")
	return f.fenceErr
}

func (f *fenceRuntime) CreateSandbox(context.Context, *workerapimodel.PoolSandboxCreateRequest) (*sandboxruntime.Sandbox, error) {
	f.calls = append(f.calls, "create")
	return nil, errors.New("stop here")
}

// The pool's destination rule is loaded before the create pulls a source or
// stages the sandbox: the Git fetch runs beside the create, and the rules are
// otherwise loaded when the sandbox is staged, after the image and volumes.
func TestACreateLoadsTheDestinationRuleBeforeItPullsOrCreates(t *testing.T) {
	runtime := &fenceRuntime{}
	service := &sandboxService{identity: Identity{ProjectID: "proj_1", PoolID: "pool_1"}, runtime: runtime}
	req := &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sbx_1", PullSources: workerapi.NewOptBool(true)}
	_, _ = service.PoolCreateSandbox(context.Background(), req, workerapi.PoolCreateSandboxParams{ProjectId: "proj_1", PoolId: "pool_1"})
	if got := runtime.calls; len(got) != 3 || got[0] != "await" || got[1] != "fence" || got[2] != "create" {
		t.Fatalf("calls = %v, want await, fence, create", got)
	}
}

// A pool that cannot load its rule fetches nothing and creates nothing.
func TestACreateThatCannotLoadTheDestinationRuleDoesNothingElse(t *testing.T) {
	runtime := &fenceRuntime{fenceErr: errors.New("no nft")}
	service := &sandboxService{identity: Identity{ProjectID: "proj_1", PoolID: "pool_1"}, runtime: runtime}
	req := &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sbx_1", PullSources: workerapi.NewOptBool(true)}
	if _, err := service.PoolCreateSandbox(context.Background(), req, workerapi.PoolCreateSandboxParams{ProjectId: "proj_1", PoolId: "pool_1"}); err == nil {
		t.Fatal("PoolCreateSandbox succeeded without its destination rule")
	}
	for _, call := range runtime.calls {
		if call == "create" {
			t.Fatalf("calls = %v, want no create", runtime.calls)
		}
	}
}
