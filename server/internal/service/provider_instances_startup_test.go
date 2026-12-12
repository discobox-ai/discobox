package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func newProviderInstanceTestStore(ctx context.Context, t *testing.T) (*store.Store, *database.DB) {
	t.Helper()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
	})
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)
	project := &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}
	if err := appStore.UpsertProject(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return appStore, db
}

func createProviderWithPool(ctx context.Context, t *testing.T, appStore *store.Store, providerID, poolID string) {
	t.Helper()
	if _, err := appStore.GetSandboxProviderInstance(ctx, "project-1", providerID); err != nil {
		provider := &model.SandboxProviderInstance{ID: providerID, ProjectID: "project-1", Type: "docker", Name: providerID}
		if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
			t.Fatalf("create provider %s: %v", providerID, err)
		}
	}
	if err := appStore.CreatePool(ctx, &model.Pool{ID: poolID, ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: poolID, ProviderInstanceID: providerID}}); err != nil {
		t.Fatalf("create pool %s: %v", poolID, err)
	}
}

func TestEnqueueProviderPoolsMarksEveryProviderPoolDirty(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-1")
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-2")
	createProviderWithPool(ctx, t, appStore, "provider-2", "pool-3")

	engine := newStartedTestReconcileEngine(ctx, t, db)
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	if err := svc.enqueueProviderPools(ctx, "project-1", "provider-1"); err != nil {
		t.Fatalf("enqueue provider pools: %v", err)
	}

	dirty, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	got := map[string]bool{}
	for _, mark := range dirty {
		got[mark.ResourceID] = true
	}
	for _, id := range []string{pools.PoolDirtyID("project-1", "pool-1"), pools.PoolDirtyID("project-1", "pool-2")} {
		if !got[id] {
			t.Fatalf("missing dirty mark for %s; got %#v", id, got)
		}
	}
	if got[pools.PoolDirtyID("project-1", "pool-3")] {
		t.Fatalf("marked pool from a different provider: %#v", got)
	}
}

func TestEnsureExistingSandboxProviderInstancesSchedulesPoolReconcile(t *testing.T) {
	skipWithoutDocker(t)
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-1")

	engine := newStartedTestReconcileEngine(ctx, t, db)
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	if err := svc.EnsureExistingSandboxProviderInstances(ctx); err != nil {
		t.Fatalf("ensure existing providers: %v", err)
	}

	// Pool reconciliation rides the level-triggered reconcile engine: startup
	// must mark the provider's pools dirty.
	dirty, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	if len(dirty) != 1 {
		t.Fatalf("dirty pool marks = %d, want 1 (%#v)", len(dirty), dirty)
	}
	if want := pools.PoolDirtyID("project-1", "pool-1"); dirty[0].ResourceID != want {
		t.Fatalf("dirty pool id = %q, want %q", dirty[0].ResourceID, want)
	}
}

// An instance that cannot resolve (here a type this server builds, whose
// build fails) is that instance's failure, not the server's: startup goes on
// and marks its pools, whose reconciles retry the resolve with backoff.
func TestEnsureExistingSandboxProviderInstancesToleratesUnresolvableInstance(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "fails-to-build", Name: "provider-1"}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-1")

	engine := newStartedTestReconcileEngine(ctx, t, db)
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	svc.SandboxProviderManager().RegisterFactory("fails-to-build", func(context.Context, *model.SandboxProviderInstance) (sandbox.Provider, error) {
		return nil, errors.New("the service refused the key")
	})
	if err := svc.EnsureExistingSandboxProviderInstances(ctx); err != nil {
		t.Fatalf("ensure existing providers: %v", err)
	}

	dirty, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != pools.PoolDirtyID("project-1", "pool-1") {
		t.Fatalf("dirty pool marks = %#v, want only pool-1", dirty)
	}
}

// A disabled instance is resolved at startup like an enabled one, since its
// pools keep working; one whose type this server cannot build is skipped,
// since nothing of its pools could be reached (ADR 26-11-22-507).
func TestEnsureExistingSandboxProviderInstancesResolvesDisabledAndSkipsUnbuildable(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	for _, instance := range []*model.SandboxProviderInstance{
		{ID: "provider-off", ProjectID: "project-1", Type: "counted", Name: "off", Disabled: true},
		{ID: "provider-gone", ProjectID: "project-1", Type: "unsupported", Name: "gone", Disabled: true},
	} {
		if err := appStore.CreateSandboxProviderInstance(ctx, instance); err != nil {
			t.Fatalf("create provider: %v", err)
		}
	}
	createProviderWithPool(ctx, t, appStore, "provider-gone", "pool-gone")

	engine := newStartedTestReconcileEngine(ctx, t, db)
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	var built []string
	svc.SandboxProviderManager().RegisterFactory("counted", func(_ context.Context, instance *model.SandboxProviderInstance) (sandbox.Provider, error) {
		built = append(built, instance.ID)
		return nil, errors.New("not reached")
	})
	if err := svc.EnsureExistingSandboxProviderInstances(ctx); err != nil {
		t.Fatalf("ensure existing providers: %v", err)
	}
	if len(built) != 1 || built[0] != "provider-off" {
		t.Fatalf("built %v, want the disabled instance resolved", built)
	}
	dirty, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatalf("list dirty: %v", err)
	}
	if len(dirty) != 0 {
		t.Fatalf("dirty pool marks = %#v, want none for a provider this server cannot build", dirty)
	}
}

func newStartedTestReconcileEngine(ctx context.Context, t *testing.T, db *database.DB) *reconcile.Engine {
	t.Helper()

	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("new reconcile engine: %v", err)
	}
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start reconcile engine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := engine.Stop(stopCtx); err != nil {
			t.Fatalf("stop reconcile engine: %v", err)
		}
	})
	return engine
}

// Run again while the server runs, it resolves each instance created, or
// changed, since it last ran: one made through another server sharing the
// database, whose pools' channels this server must watch to take one over.
// An instance it already tried, unchanged, is left to its pools' reconciles.
func TestEnsureExistingSandboxProviderInstancesResolvesOnlyWhatIsNewOrChanged(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	create := func(id string) {
		t.Helper()
		if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: id, ProjectID: "project-1", Type: "counted", Name: id}); err != nil {
			t.Fatalf("create provider %s: %v", id, err)
		}
	}
	create("provider-1")

	engine := newStartedTestReconcileEngine(ctx, t, db)
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	var built []string
	svc.SandboxProviderManager().RegisterFactory("counted", func(_ context.Context, instance *model.SandboxProviderInstance) (sandbox.Provider, error) {
		built = append(built, instance.ID)
		return nil, errors.New("not reached")
	})
	ensure := func(want ...string) {
		t.Helper()
		built = nil
		if err := svc.EnsureExistingSandboxProviderInstances(ctx); err != nil {
			t.Fatalf("ensure providers: %v", err)
		}
		if len(built) != len(want) || (len(want) == 1 && built[0] != want[0]) {
			t.Fatalf("built %v, want %v", built, want)
		}
	}
	ensure("provider-1")

	// Created through another server.
	create("provider-2")
	ensure("provider-2")
	ensure()

	// Changed through another server.
	changed, err := appStore.GetSandboxProviderInstance(ctx, "project-1", "provider-1")
	if err != nil {
		t.Fatal(err)
	}
	changed.Name = "renamed"
	if err := appStore.UpdateSandboxProviderInstance(ctx, changed); err != nil {
		t.Fatal(err)
	}
	ensure("provider-1")
}

// The watch for instances other servers create runs only on a database other
// servers can share: on SQLite nothing else creates one, and it would poll for
// nothing.
func TestTheProviderInstanceWatchRunsOnlyOnASharedDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	engine := newStartedTestReconcileEngine(ctx, t, db)
	for _, single := range []bool{true, false} {
		member, err := cluster.Join(ctx, db.Write, cluster.Options{SingleNode: single})
		if err != nil {
			t.Fatal(err)
		}
		svc := New(appStore, appStore, engine, Options{Cluster: member, AssetDir: t.TempDir()})
		svc.watchProviderInstances(ctx)
		if watching := svc.stopWatchingProviders != nil; watching == single {
			t.Fatalf("single-node %v: watching %v", single, watching)
		}
		if svc.stopWatchingProviders != nil {
			svc.stopWatchingProviders()
		}
		member.Leave()
	}
}
