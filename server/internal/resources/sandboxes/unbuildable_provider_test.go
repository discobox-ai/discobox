package sandboxes_test

import (
	"context"
	"errors"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A box on a pool whose provider type this server cannot build, such as one
// whose provider was removed from the server, is deleted as its row alone,
// so its pool's delete can finish (ADR 26-12-03-800 §4). The provider
// instance here is of type "test", for which nothing is registered.
func TestReconcileDeletesABoxOnAProviderThatCannotBeBuiltAsItsRow(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState:       model.DesiredStateDeleted,
		State:              model.SandboxStateReady,
		Generation:         2,
		ObservedGeneration: 1,
	})

	manager := sandboxes.NewProviderManager(appStore)
	r := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProviderManager(manager))
	if _, err := r.Reconcile(ctx, sandboxes.SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil {
		t.Fatalf("reconcile delete on a provider that cannot be built: %v", err)
	}
	if _, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get deleted sandbox = %v, want not found", err)
	}
	assigned, err := appStore.CountSandboxesForPool(ctx, sb.ProjectID, sb.PoolID)
	if err != nil {
		t.Fatal(err)
	}
	if assigned != 0 {
		t.Fatalf("assigned sandboxes = %d, want 0 so the pool's delete can finish", assigned)
	}
}

// A provider type this server builds but whose build fails is a failure, not
// a type it cannot build: the box's delete is retried, never dropped.
func TestReconcileKeepsADeleteWhoseProviderFailsToBuild(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState:       model.DesiredStateDeleted,
		State:              model.SandboxStateReady,
		Generation:         2,
		ObservedGeneration: 1,
	})

	buildErr := errors.New("provider does not build")
	manager := sandboxes.NewProviderManager(appStore)
	manager.RegisterFactory("test", func(context.Context, *model.SandboxProviderInstance) (sandboxes.Provider, error) {
		return nil, buildErr
	})
	r := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProviderManager(manager))
	if _, err := r.Reconcile(ctx, sandboxes.SandboxDirtyID(sb.ProjectID, sb.ID)); !errors.Is(err, buildErr) {
		t.Fatalf("reconcile delete on a provider that fails to build = %v, want %v for the engine to retry", err, buildErr)
	}
	pending, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if pending.Converged() || pending.DisplayState() != "deleting" {
		t.Fatalf("after a failed build: converged %v, display %q; want deleting, unsettled", pending.Converged(), pending.DisplayState())
	}
}
