package service

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestStartRequiresNewPoolHealthReports(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, db := newProviderInstanceTestStore(ctx, t)
	// A pool on a provider this server cannot build is still invalidated; the
	// type keeps the test from booting a real host.
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "test", Type: "unsupported", Disabled: true}
	if err := st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", RegisteredAt: &now,
		PoolManifest:      model.PoolManifest{Name: "Default", ProviderInstanceID: provider.ID},
		ResourceLifecycle: model.ResourceLifecycle{State: model.PoolStateActive, DesiredState: model.DesiredStatePresent}}
	if err := st.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
	// The report has to be from before this run to be one this run distrusts,
	// and startup stamps its health check with the same clock this status was
	// stamped with. On a coarse clock — Windows moves in ~15ms steps — both land
	// on the same instant and the report reads as current. Age it so the test
	// is about startup invalidating an old report rather than about how finely
	// the host's clock ticks.
	if err := db.Write.Model(&model.Pool{}).Where("id = ?", pool.ID).
		UpdateColumn("status_reported_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, engine, Options{AssetDir: t.TempDir()})
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := svc.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	pool, err = st.GetPoolByID(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pool.Health(time.Now()) != model.PoolHealthUnknown || pool.IsReady() {
		t.Fatalf("service started trusting old health: %+v", pool)
	}
	if pool.RegisteredAt == nil || pool.State != model.PoolStateActive {
		t.Fatal("startup discarded lifecycle or registration")
	}
	pool, _, err = st.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !pool.IsReady() {
		t.Fatal("fresh status did not recover health")
	}
}
