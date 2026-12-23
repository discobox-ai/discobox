package sandboxes_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// errStalledAnswer is a pool's answer that it lost sight of an operation, as the
// provider maps it (ADR 26-12-12-853 §3).
var errStalledAnswer = fmt.Errorf("%w: apply wrote nothing for 5m0s after its heartbeat", sandbox.ErrPoolOperationStalled)

// A create the pool answered stalled may yet have made the box: it is not
// settled failed. It keeps its state, records no failure, records the stall
// from a first time later retries keep and with the latest message, and is
// retried by the engine. The first create that lands converges it, starts a
// sandbox that has never run, and clears the stall (ADR 26-12-12-853 §4).
func TestReconcileRetriesACreateThePoolAnsweredStalled(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})

	waiting := sb
	var since time.Time
	for attempt := range 2 {
		answer := fmt.Errorf("%w: attempt %d", errStalledAnswer, attempt)
		retrying := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: answer}))
		if _, err := retrying.ReconcileSandbox(ctx, waiting); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
			t.Fatalf("attempt %d: reconcile = %v, want the stall returned for the engine to retry", attempt, err)
		}
		var err error
		if waiting, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); err != nil {
			t.Fatal(err)
		}
		if waiting.Converged() || waiting.State != model.SandboxStatePending || waiting.ErrorMessage != nil {
			t.Fatalf("attempt %d: state %q, observed %d of %d, error %v; want pending, unobserved, no error",
				attempt, waiting.State, waiting.ObservedGeneration, waiting.Generation, waiting.ErrorMessage)
		}
		if waiting.StalledSince == nil || waiting.StallGeneration != 1 {
			t.Fatalf("attempt %d: stalled since %v of generation %d; want this generation's stall", attempt, waiting.StalledSince, waiting.StallGeneration)
		}
		if attempt == 0 {
			since = *waiting.StalledSince
		} else if !waiting.StalledSince.Equal(since) {
			t.Fatalf("a retry moved the stall's start from %v to %v", since, *waiting.StalledSince)
		}
		if got := waiting.RuntimeMessage(); got == nil || *got != answer.Error() {
			t.Fatalf("attempt %d: runtime message = %v, want the latest stall's %q", attempt, got, answer.Error())
		}
		if got := waiting.DisplayState(); got != "starting" {
			t.Fatalf("attempt %d: display state = %q, want starting: a stall changes no state", attempt, got)
		}
	}

	provider := &recordingCreateProvider{}
	back := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))
	if _, err := back.ReconcileSandbox(ctx, waiting); err != nil {
		t.Fatalf("reconcile once the create lands: %v", err)
	}
	converged, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !converged.Converged() || converged.State != model.SandboxStateReady || converged.ErrorMessage != nil {
		t.Fatalf("after the retry: state %q, observed %d of %d, error %v; want ready, converged, no error",
			converged.State, converged.ObservedGeneration, converged.Generation, converged.ErrorMessage)
	}
	if !provider.lastStart {
		t.Fatal("the create that landed did not start a sandbox that has never run")
	}
	if converged.StalledSince != nil || converged.StallError != nil {
		t.Fatalf("stall %v since %v survived the create that landed", converged.StallError, converged.StalledSince)
	}
}

// A create that has stalled for as long as the pool's ceiling is the box that
// never came to life: it settles failed with the last stall's message (ADR
// 26-12-12-853 §4).
func TestReconcileSettlesACreateStalledPastTheCeiling(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	if _, _, err := appStore.RecordSandboxStall(ctx, sb, 1, "an earlier stall", time.Now().Add(-2*time.Hour-time.Minute)); err != nil {
		t.Fatal(err)
	}
	sb, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: errStalledAnswer}))
	if _, err := executor.ReconcileSandbox(ctx, sb); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("reconcile = %v, want the stall", err)
	}
	assertSandboxFailed(t, appStore, sb.ProjectID, sb.ID, errStalledAnswer.Error())
	settled, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !settled.Converged() {
		t.Fatal("the settled create left its generation unobserved")
	}
	if settled.StalledSince != nil {
		t.Fatalf("stall since %v survived the settle", settled.StalledSince)
	}
}

// A rebuild of a lost machine runs on a generation already observed. Its
// stall is recorded all the same, and shown while the box does not run, so it
// is capped and seen (ADR 26-12-12-853 §4).
func TestReconcileRecordsTheStallOfARebuild(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady, Generation: 2, ObservedGeneration: 2,
	}, model.SandboxRuntimeStateStopped)
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: errStalledAnswer}))
	if _, err := executor.ReconcileSandbox(ctx, sb); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("reconcile = %v, want the stall returned for the engine to retry", err)
	}
	rebuilding, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilding.State != model.SandboxStateReady || rebuilding.ErrorMessage != nil {
		t.Fatalf("state %q, error %v; want ready and no failure", rebuilding.State, rebuilding.ErrorMessage)
	}
	if rebuilding.StallGeneration != 2 || rebuilding.StalledSince == nil {
		t.Fatalf("stall of generation %d since %v; want this generation's", rebuilding.StallGeneration, rebuilding.StalledSince)
	}
	if got := rebuilding.RuntimeMessage(); got == nil || *got != errStalledAnswer.Error() {
		t.Fatalf("runtime message = %v, want the stall's", got)
	}
}

// The stop of an archive the pool answered stalled may yet take: the archive
// is not settled, reads archiving with the stall's message, and is retried;
// once it has stalled past the ceiling it settles failed (ADR 26-12-12-853
// §4).
func TestReconcileRetriesAnArchiveWhoseStopStalled(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStateArchived, State: model.SandboxStateReady, Generation: 2, ObservedGeneration: 1,
	}, model.SandboxRuntimeStateRunning)
	sb.ProviderState = model.RawJSON(`{"runtime":"running"}`)
	if err := appStore.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{archiveErr: errStalledAnswer}))
	if _, err := executor.ReconcileSandbox(ctx, sb); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("reconcile = %v, want the stall returned for the engine to retry", err)
	}
	archiving, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if archiving.Converged() || archiving.ErrorMessage != nil || archiving.StalledSince == nil {
		t.Fatalf("observed %d of %d, error %v, stalled since %v; want unobserved, no failure, the stall recorded",
			archiving.ObservedGeneration, archiving.Generation, archiving.ErrorMessage, archiving.StalledSince)
	}
	if got := archiving.DisplayState(); got != "archiving" {
		t.Fatalf("display state = %q, want archiving", got)
	}
	if got := archiving.RuntimeMessage(); got == nil || *got != errStalledAnswer.Error() {
		t.Fatalf("runtime message = %v, want the stall's", got)
	}

	// The same stall, two hours on.
	if err := appStore.ClearSandboxStall(ctx, archiving, 2); err != nil {
		t.Fatal(err)
	}
	if archiving, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := appStore.RecordSandboxStall(ctx, archiving, 2, "an earlier stall", time.Now().Add(-2*time.Hour-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if archiving, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.ReconcileSandbox(ctx, archiving); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("reconcile = %v, want the stall", err)
	}
	assertSandboxFailed(t, appStore, sb.ProjectID, sb.ID, errStalledAnswer.Error())
}

// A create that settles failed is not retried, so the engine, which logs the
// runs it retries, never logs it: the reconciler does, with the sandbox's ID
// and the pool's answer (#2676).
func TestReconcileLogsACreateThatSettlesFailed(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	refused := errors.New("instance is already running " + strings.Repeat("x", 1<<20))
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: refused}))
	result, err := executor.Reconcile(ctx, sandboxes.SandboxDirtyID(sb.ProjectID, sb.ID))
	if err != nil || !errors.Is(result.Failure, refused) {
		t.Fatalf("reconcile = %+v, %v; want the failure settled", result, err)
	}
	if line := logged.String(); !strings.Contains(line, "sandboxId="+sb.ID) || !strings.Contains(line, "instance is already running") || len(line) > 4096 {
		t.Fatalf("logged %d bytes, %.200q; want the sandbox and why its create failed, cut short", len(line), line)
	}
}
