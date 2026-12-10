package sandboxes

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// The fake takes creates for the healthy pool and never answers pool-1's,
// as a pool whose host is down holds each create for its whole wait.
// Cancellation ends the wait during cleanup.
type unreachableCreatePool struct {
	recordingProvider
	healthyCreates   chan struct{}
	healthySandboxID string
	hungCreates      atomic.Int32
}

func (p *unreachableCreatePool) Create(ctx context.Context, ref sandbox.SandboxRef, state []byte, _ sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	if ref.SandboxID != p.healthySandboxID {
		p.hungCreates.Add(1)
		<-ctx.Done()
		return nil, state, ctx.Err()
	}
	p.healthyCreates <- struct{}{}
	return nil, state, nil
}

// A create waits out a pool that does not answer, with no ceiling, and holds
// its reconcile slot while it does (#2298). One pool's boxes take at most half
// the sandbox type's slots, so a pool that stays down leaves the other half to
// every other pool's boxes.
func TestSandboxCreatesContinueAcrossPools(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	ensurePool(t, st)
	agent := &unreachableCreatePool{healthyCreates: make(chan struct{}, 1)}
	svc.sandboxProviders = sandbox.NewProviderManager(st)
	svc.sandboxProviders.RegisterProvider("docker", agent)

	if err := st.CreatePool(ctx, &model.Pool{
		ID: "healthy", ProjectID: "project-1",
		PoolManifest: model.PoolManifest{Name: "healthy", ProviderInstanceID: "provider-1"},
	}); err != nil {
		t.Fatal(err)
	}

	engine := svc.engine
	if err := svc.RegisterJobs(JobConcurrency{Sandbox: 4}); err != nil {
		t.Fatal(err)
	}

	pending := func(sb *model.Sandbox) {
		sb.State = model.SandboxStatePending
		sb.Generation = 1
	}
	mark := func(sb *model.Sandbox) {
		t.Helper()
		if err := engine.MarkDirty(ctx, SandboxResourceType, SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil {
			t.Fatal(err)
		}
	}
	// The unreachable pool has more pending creates than the claim candidate
	// window, and more than the type's slots.
	for range 12 {
		mark(eligibleSandbox(t, st, "", codexBundle, codexBundleV1, pending))
	}
	healthy := eligibleSandbox(t, st, "", codexBundle, codexBundleV1, pending, func(sb *model.Sandbox) {
		sb.PoolID = "healthy"
	})
	agent.healthySandboxID = healthy.ID
	mark(healthy)

	if err := engine.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := engine.Stop(ctx); err != nil {
			t.Error(err)
		}
	})

	select {
	case <-agent.healthyCreates:
	case <-time.After(5 * time.Second):
		t.Fatalf("healthy pool received no create while %d creates hung on pool-1", agent.hungCreates.Load())
	}
	rows, err := engine.ListDirty(ctx, SandboxResourceType)
	if err != nil {
		t.Fatal(err)
	}
	var claimed int
	for _, row := range rows {
		if row.ResourceID != SandboxDirtyID(healthy.ProjectID, healthy.ID) && row.ClaimedBy != nil {
			claimed++
		}
	}
	if claimed != 2 {
		t.Fatalf("unreachable pool holds %d slots, want 2 of 4", claimed)
	}
}
