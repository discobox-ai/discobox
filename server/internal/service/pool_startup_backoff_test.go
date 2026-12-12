package service

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
)

// A pool that was failing when the server stopped carries its backoff in its
// durable dirty row. The startup mark makes it eligible at once, keeping its
// failure count (ADR 26-12-08-903 §1, §2).
func TestStartupPoolMarkMakesPreviouslyFailedPoolEligible(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-1")

	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	id := pools.PoolDirtyID("project-1", "pool-1")
	deadline := time.Now().Add(reconcile.DefaultBackoffMax)
	if err := engine.MarkDirtyAt(ctx, pools.PoolResourceType, id, deadline); err != nil {
		t.Fatal(err)
	}
	// Model the durable row left by a failed pass in the previous run.
	if err := db.Write.Exec("UPDATE reconcile_dirty SET attempts = ?, last_error = ? WHERE resource_type = ? AND resource_id = ?",
		10, "provider unavailable", pools.PoolResourceType, id).Error; err != nil {
		t.Fatal(err)
	}

	reconcileEveryPool(ctx, appStore, svc.poolControlPlane.SchedulePoolStartupPass, "the server started")
	marks, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(marks) != 1 || marks[0].ResourceID != id {
		t.Fatalf("dirty pool marks = %#v, want only %s", marks, id)
	}
	if wait := time.Until(marks[0].NotBefore); wait > 0 {
		t.Fatalf("startup left the first pool reconcile delayed by %s; want it eligible now", wait.Round(time.Second))
	}
	if marks[0].Attempts != 10 {
		t.Fatalf("startup mark left attempts = %d, want the failure count kept at 10", marks[0].Attempts)
	}
}

// A moved release bundle marks every pool as drift, which leaves a failure
// backoff alone (ADR 26-12-08-903 §3).
func TestReleaseMovePoolMarkKeepsFailureBackoff(t *testing.T) {
	ctx := context.Background()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	createProviderWithPool(ctx, t, appStore, "provider-1", "pool-1")

	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	id := pools.PoolDirtyID("project-1", "pool-1")
	deadline := time.Now().Add(reconcile.DefaultBackoffMax)
	if err := engine.MarkDirtyAt(ctx, pools.PoolResourceType, id, deadline); err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec("UPDATE reconcile_dirty SET attempts = ?, last_error = ? WHERE resource_type = ? AND resource_id = ?",
		10, "provider unavailable", pools.PoolResourceType, id).Error; err != nil {
		t.Fatal(err)
	}

	reconcileEveryPool(ctx, appStore, svc.poolControlPlane.SchedulePoolReconciliation, "a release bundle moved")
	marks, err := engine.ListDirty(ctx, pools.PoolResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(marks) != 1 || marks[0].ResourceID != id {
		t.Fatalf("dirty pool marks = %#v, want only %s", marks, id)
	}
	if wait := time.Until(marks[0].NotBefore); wait < time.Minute {
		t.Fatalf("a release move cut the pool's failure backoff to %s; want it kept", wait.Round(time.Second))
	}
}

// Through Service.Start: a pool left backing off by the last run is claimed
// within seconds of the server starting, not when its old backoff runs out
// (ADR 26-12-08-903 §1).
func TestStartReconcilesPoolBackingOffFromLastRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	appStore, db := newProviderInstanceTestStore(ctx, t)
	// A provider this server cannot build keeps the pass from booting a real
	// host; the pass still claims the row.
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Name: "test", Type: "unsupported", Disabled: true}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1",
		PoolManifest:      model.PoolManifest{Name: "Default", ProviderInstanceID: provider.ID},
		ResourceLifecycle: model.ResourceLifecycle{State: model.PoolStateActive, DesiredState: model.DesiredStatePresent}}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	id := pools.PoolDirtyID("project-1", "pool-1")
	// The durable row a failed pass of the last run left: no engine is running.
	if err := reconcile.MarkAtTx(ctx, db.Write, pools.PoolResourceType, id, time.Now().Add(reconcile.DefaultBackoffMax)); err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec("UPDATE reconcile_dirty SET attempts = ?, last_error = ? WHERE resource_type = ? AND resource_id = ?",
		10, "provider unavailable", pools.PoolResourceType, id).Error; err != nil {
		t.Fatal(err)
	}

	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(appStore, appStore, engine, Options{Cluster: joinMember(t, db.Write), AssetDir: t.TempDir()})
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})

	// A pass of this run either settles the row (removing it) or fails it
	// again (counting an eleventh attempt). Either says it ran.
	deadline := time.Now().Add(10 * time.Second)
	for {
		marks, err := engine.ListDirty(ctx, pools.PoolResourceType)
		if err != nil {
			t.Fatal(err)
		}
		if len(marks) == 0 || marks[0].Attempts > 10 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pool pass within 10s of start; row %+v still waits %s", marks[0], time.Until(marks[0].NotBefore).Round(time.Second))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
