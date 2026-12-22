package sandboxes_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/metrictest"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

const provisionDuration = "discobox.sandbox.provision.duration"

func pendingSandbox(t *testing.T, appStore *store.Store) *model.Sandbox {
	t.Helper()
	return createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent,
		State:        model.SandboxStatePending,
		Generation:   1,
	})
}

func reload(t *testing.T, appStore *store.Store, sb *model.Sandbox) *model.Sandbox {
	t.Helper()
	current, err := appStore.GetSandbox(context.Background(), sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	return current
}

// A create that is retried is one attempt, timed from the sandbox's creation,
// and a rebuild after it is none.
func TestProvisioningIsRecordedOnceAcrossRetries(t *testing.T) {
	ctx := context.Background()
	metrics := metrictest.Install(t)
	appStore := newExecutorTestStore(t)
	// Created a minute ago, which only its insert can say: no update writes
	// a row's creation time.
	sb := &model.Sandbox{
		ID: "sandbox-2", ProjectID: "project-1", PoolID: pendingSandbox(t, appStore).PoolID, CreatedByUserID: "user-1", Name: "beta",
		CreatedAt: time.Now().Add(-time.Minute),
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
		},
	}
	if err := appStore.CreateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}

	stalled := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: sandbox.ErrPoolOperationStalled}))
	for range 2 {
		if _, err := stalled.ReconcileSandbox(ctx, reload(t, appStore, sb)); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
			t.Fatalf("reconcile = %v, want the stall", err)
		}
	}
	if got := metrics.Collect(t, provisionDuration); len(got) != 0 {
		t.Fatalf("recorded %v while the create is retried, want nothing", got)
	}

	working := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{}))
	// The rebuild after the first is a lost container's: it settles `ready`
	// again, on the same generation.
	for range 2 {
		if _, err := working.ReconcileSandbox(ctx, reload(t, appStore, sb)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if got, want := metrics.Collect(t, provisionDuration), map[string]float64{"outcome=ready": 1}; !maps.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
	if took := metrics.HistogramSum(t, provisionDuration, "outcome=ready"); took < 60 || took > 120 {
		t.Fatalf("duration = %vs, want the minute since the sandbox was created", took)
	}
}

// A request's own reconcile can run beside the engine's, both from a copy
// loaded before either settled.
func TestProvisioningIsRecordedOnceByTwoRunsOfOneCreate(t *testing.T) {
	ctx := context.Background()
	metrics := metrictest.Install(t)
	appStore := newExecutorTestStore(t)
	sb := pendingSandbox(t, appStore)
	first, second := reload(t, appStore, sb), reload(t, appStore, sb)
	reconciler := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{}))
	for _, loaded := range []*model.Sandbox{first, second} {
		if _, err := reconciler.ReconcileSandbox(ctx, loaded); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if got, want := metrics.Collect(t, provisionDuration), map[string]float64{"outcome=ready": 1}; !maps.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
}

// A create that settles failed ends the attempt. The engine is told of the
// failure, and the repair that mends it is no provisioning.
func TestFailedProvisioningIsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	metrics := metrictest.Install(t)
	appStore := newExecutorTestStore(t)
	sb := pendingSandbox(t, appStore)
	refused := errors.New("refused")
	failing := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: refused}))
	result, err := failing.Reconcile(ctx, sandboxes.SandboxDirtyID(sb.ProjectID, sb.ID))
	if err != nil || !errors.Is(result.Failure, refused) {
		t.Fatalf("reconcile = %+v, %v; want a settle that says it failed", result, err)
	}
	if result, err = failing.Reconcile(ctx, sandboxes.SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil || result.Failure != nil {
		t.Fatalf("reconcile of a settled failure = %+v, %v; want nothing", result, err)
	}

	failed := reload(t, appStore, sb)
	previous := failed.Generation
	failed.IncrementGeneration()
	failed.RecordIntent(model.DesiredStatePresent)
	if err := appStore.UpdateSandbox(ctx, failed, store.WithGeneration(previous)); err != nil {
		t.Fatal(err)
	}
	working := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{}))
	if _, err := working.ReconcileSandbox(ctx, reload(t, appStore, sb)); err != nil {
		t.Fatalf("repair: %v", err)
	}
	if current := reload(t, appStore, sb); current.State != model.SandboxStateReady {
		t.Fatalf("state = %q, want ready", current.State)
	}
	if got, want := metrics.Collect(t, provisionDuration), map[string]float64{"outcome=failed": 1}; !maps.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
}

// A settle that lost to newer intent recorded nothing on the row, so it
// records no measurement either.
func TestSupersededProvisioningIsNotRecorded(t *testing.T) {
	ctx := context.Background()
	metrics := metrictest.Install(t)
	appStore := newExecutorTestStore(t)
	sb := pendingSandbox(t, appStore)
	stale := reload(t, appStore, sb)
	sb.IncrementGeneration()
	if err := appStore.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	reconciler := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{}))
	if _, err := reconciler.ReconcileSandbox(ctx, stale); err == nil {
		t.Fatal("reconcile of a superseded generation succeeded")
	}
	if got := metrics.Collect(t, provisionDuration); len(got) != 0 {
		t.Fatalf("recorded %v, want nothing", got)
	}
}
