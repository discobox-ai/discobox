package sandboxes

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// The fake answers updates for the healthy pool and never replies for pool-1.
// Cancellation ends the wait during cleanup, just as it would at a call deadline.
type unresponsivePolicyPool struct {
	recordingProvider
	healthyUpdates   chan struct{}
	healthySandboxID string
	hungUpdates      atomic.Int32
}

func (p *unresponsivePolicyPool) Update(ctx context.Context, ref sandbox.SandboxRef, state []byte, _ sandbox.UpdateOptions) (*sandbox.Sandbox, []byte, error) {
	if ref.SandboxID != p.healthySandboxID {
		p.hungUpdates.Add(1)
		<-ctx.Done()
		return nil, state, ctx.Err()
	}
	p.healthyUpdates <- struct{}{}
	return nil, state, nil
}

func TestDeliveryContinuesAcrossPools(t *testing.T) {
	for _, resourceType := range []string{SandboxProxyPolicyResourceType, SentinelsResourceType} {
		t.Run(resourceType, func(t *testing.T) {
			testDeliveryContinuesAcrossPools(t, resourceType)
		})
	}
}

func testDeliveryContinuesAcrossPools(t *testing.T, resourceType string) {
	t.Helper()
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	ensurePool(t, st)
	agent := &unresponsivePolicyPool{healthyUpdates: make(chan struct{}, 1)}
	svc.sandboxProviders = sandbox.NewProviderManager(st)
	svc.sandboxProviders.RegisterProvider("docker", agent)

	err := svc.store.CreatePool(ctx, &model.Pool{
		ID: "healthy", ProjectID: "project-1",
		PoolManifest: model.PoolManifest{Name: "healthy", ProviderInstanceID: "provider-1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	engine := svc.engine
	if err := svc.RegisterJobs(JobConcurrency{}); err != nil {
		t.Fatal(err)
	}

	mark := func(sb *model.Sandbox) {
		t.Helper()
		if err := engine.MarkDirty(ctx, resourceType, SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil {
			t.Fatal(err)
		}
	}
	// The saturated pool has more pending rows than the claim candidate window.
	for range 12 {
		mark(eligibleSandbox(t, svc.store, "", codexBundle, codexBundleV1, func(sb *model.Sandbox) {
			sb.ProviderState = model.RawJSON(`{}`)
		}))
	}
	healthy := eligibleSandbox(t, svc.store, "", codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.PoolID = "healthy"
		sb.ProviderState = model.RawJSON(`{}`)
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
	case <-agent.healthyUpdates:
	case <-time.After(5 * time.Second):
		t.Fatalf("healthy pool received no delivery while %d updates hung on pool-1", agent.hungUpdates.Load())
	}
	rows, err := engine.ListDirty(ctx, resourceType)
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
		t.Fatalf("hung pool holds %d slots, want 2", claimed)
	}
}
