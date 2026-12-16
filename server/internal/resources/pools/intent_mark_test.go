package pools

import (
	"context"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// An edit to a pool is intent: it cuts the failure backoff the pool is
// waiting out, so a pool failing on a setting the edit fixes is retried now.
// Nothing else does this for it: the periodic scan marks only as drift.
func TestUpdatePoolCutsAFailureBackoff(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("create reconcile engine: %v", err)
	}
	if err := appStore.UpsertProject(ctx, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "project-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "test", Name: "Test"}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := appStore.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "provider-1"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	id := PoolDirtyID("project-1", "pool-1")
	backoff := time.Now().Add(time.Hour)
	if err := db.Write.Exec(`INSERT INTO reconcile_dirty (resource_type, resource_id, seq, not_before, attempts, last_error, marked_at, created_at, updated_at)
		VALUES (?, ?, 1, ?, 7, 'host unreachable', ?, ?, ?)`, PoolResourceType, id, backoff, time.Now(), time.Now(), time.Now()).Error; err != nil {
		t.Fatalf("seed failing row: %v", err)
	}

	svc := NewService(appStore, nil, NewControlPlane(appStore, nil, engine), &recordedDelivery{}, sandbox.EndpointPolicy{})
	if _, err := svc.UpdatePool(ctx, "project-1", "pool-1", services.UpdatePoolBody{
		DisableAgentEndpointTls: serverapi.NewOptBool(true),
	}); err != nil {
		t.Fatalf("update pool: %v", err)
	}

	dirty, err := engine.ListDirty(ctx, PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != id {
		t.Fatalf("dirty = %+v, want the pool's row", dirty)
	}
	if dirty[0].NotBefore.After(time.Now()) {
		t.Fatalf("not_before = %v, want the edit to cut the backoff due at %v", dirty[0].NotBefore, backoff)
	}
}
