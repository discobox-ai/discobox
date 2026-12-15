package pools

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// drainingPool stores a pool whose provider's reconcile is reconcile, shaped
// by shape, and answers its store, the reconciler and the sandbox a placement
// for it is asked for.
func drainingPool(t *testing.T, shape func(*model.Pool), reconcile func(context.Context, func(context.Context) error) error) (*store.Store, *PoolReconciler, *model.Sandbox) {
	t.Helper()
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "draining", Name: "draining"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pool := &model.Pool{ID: "pool-1", ProjectID: provider.ProjectID,
		PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: provider.ID},
		Ready:        true, Schedulable: true, RegisteredAt: &now, LastSeenAt: &now, StatusReportedAt: &now,
		Platform:  platform.Pool(),
		ImageKind: platform.OCI,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.SetState(model.PoolStateActive)
	if shape != nil {
		shape(pool)
	}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	manager.RegisterProvider("draining", startingPoolProvider{observe: func(ctx context.Context, _ sandbox.PoolManager, _ *model.Pool, begin func(context.Context) error) error {
		return reconcile(ctx, begin)
	}})
	sb := &model.Sandbox{ProjectID: pool.ProjectID, PoolID: pool.ID, Platform: platform.Pool()}
	return appStore, NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil), sb
}

// closeThenDrain is a move that closes placement, as a provider does before
// it moves a box, and then finds a slot still draining, so moves nothing.
func closeThenDrain(ctx context.Context, begin func(context.Context) error) error {
	if err := begin(ctx); err != nil {
		return err
	}
	return fmt.Errorf("pool pool-1: start the pool's agent: %w", sandbox.ErrPoolSlotDraining)
}

func reconcileDrainingPool(t *testing.T, r *PoolReconciler) {
	t.Helper()
	result, err := r.Reconcile(context.Background(), PoolDirtyID("project-1", "pool-1"))
	if err != nil || result.RequeueAt.IsZero() {
		t.Fatalf("draining pass: result=%+v err=%v; want a requeue and no error", result, err)
	}
}

// A box that moved nothing because its last handover still drains keeps the
// agent that was serving, so the pool keeps taking sandboxes: the gate its
// move closed is opened again, not held for the drain's 30 minutes.
func TestABoxThatMovedNothingWhileASlotDrainsTakesSandboxes(t *testing.T) {
	appStore, r, sb := drainingPool(t, nil, closeThenDrain)
	reconcileDrainingPool(t, r)
	if _, err := appStore.SchedulablePoolForSandbox(context.Background(), sb); err != nil {
		t.Fatalf("a pool that moved nothing takes no sandboxes: %v", err)
	}
	if pool, _ := appStore.GetPool(context.Background(), "project-1", "pool-1"); pool.State != model.PoolStateActive || pool.ErrorMessage != nil {
		t.Fatalf("state = %q, error %v; want active with no failure", pool.State, pool.ErrorMessage)
	}
}

// A gate an earlier pass closed and never opened — the server stopped
// mid-move — is opened by a pass that finds the drain, though it closed
// nothing itself.
func TestADrainingPassReopensAGateAnEarlierPassLeftClosed(t *testing.T) {
	appStore, r, sb := drainingPool(t, func(pool *model.Pool) { pool.SetState(model.PoolStateRegistering) },
		func(context.Context, func(context.Context) error) error {
			return fmt.Errorf("pool pool-1: start the pool's agent: %w", sandbox.ErrPoolSlotDraining)
		})
	reconcileDrainingPool(t, r)
	if _, err := appStore.SchedulablePoolForSandbox(context.Background(), sb); err != nil {
		t.Fatalf("a gate an interrupted move closed stays closed: %v", err)
	}
}

// A pool whose agent never registered has no agent serving to reopen for: a
// drain leaves it registering.
func TestADrainingPassLeavesAPoolThatNeverRegisteredRegistering(t *testing.T) {
	appStore, r, sb := drainingPool(t, func(pool *model.Pool) {
		pool.RegisteredAt, pool.Ready, pool.Schedulable = nil, false, false
		pool.SetState(model.PoolStateRegistering)
	}, closeThenDrain)
	reconcileDrainingPool(t, r)
	if _, err := appStore.SchedulablePoolForSandbox(context.Background(), sb); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a pool that never registered was opened: %v", err)
	}
	if pool, _ := appStore.GetPool(context.Background(), "project-1", "pool-1"); pool.State != model.PoolStateRegistering {
		t.Fatalf("state = %q, want registering", pool.State)
	}
}
