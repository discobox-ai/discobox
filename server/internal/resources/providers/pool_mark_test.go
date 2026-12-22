package providers_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	resourceproviders "github.com/discobox-ai/discobox/server/internal/resources/providers"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A config change is intent for the instance's pools: a pool failing on the
// old credential or endpoint is retried now, not when its backoff runs out.
// Nothing else does this for it: the periodic scan marks only as drift.
func TestUpdatingAProviderConfigCutsItsPoolsFailureBackoff(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	st := store.New(db.Write, db.Read)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("create reconcile engine: %v", err)
	}
	if err := st.UpsertProject(ctx, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "project-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	manager := sandbox.NewProviderManager(st)
	manager.RegisterFactory("plain", func(context.Context, *model.SandboxProviderInstance) (sandbox.Provider, error) {
		return nil, errors.New("not resolved in this test")
	})
	manager.RegisterProviderDefinition("plain", sandbox.ProviderDefinition{ConfigFields: []sandbox.ProviderConfigField{
		{Key: "endpoint", Label: "Endpoint", Type: "string"},
	}})
	if err := st.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "plain", Name: "plain", Config: model.RawJSON(`{"endpoint":"a"}`)}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "provider-1"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	id := pools.PoolDirtyID("project-1", "pool-1")
	backoff := time.Now().Add(time.Hour)
	if err := db.Write.Exec(`INSERT INTO reconcile_dirty (resource_type, resource_id, seq, not_before, attempts, last_error, marked_at, created_at, updated_at)
		VALUES (?, ?, 1, ?, 7, 'credential refused', ?, ?, ?)`, pools.PoolResourceType, id, backoff, time.Now(), time.Now(), time.Now()).Error; err != nil {
		t.Fatalf("seed failing row: %v", err)
	}
	svc := resourceproviders.NewService(st, catalog{manager: manager}, pools.NewControlPlane(st, manager, engine), resourceproviders.Configured{}, "user-1")

	if _, err := svc.UpdateSandboxProviderInstance(ctx, "project-1", "provider-1", services.UpdateSandboxProviderInstanceBody{
		Config: []byte(`{"endpoint":"b"}`),
	}); err != nil {
		t.Fatalf("update provider: %v", err)
	}

	dirty, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != id {
		t.Fatalf("dirty = %+v, want the pool's row", dirty)
	}
	if dirty[0].NotBefore.After(time.Now()) {
		t.Fatalf("not_before = %v, want the config change to cut the backoff due at %v", dirty[0].NotBefore, backoff)
	}
}
