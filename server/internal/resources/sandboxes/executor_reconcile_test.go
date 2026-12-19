package sandboxes_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/sandboxes"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestReconcileSandboxNoCapacityFailsFast(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "docker"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID}}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	sb := &model.Sandbox{
		ID:                "sandbox-1",
		ProjectID:         "project-1",
		PoolID:            pool.ID,
		CreatedByUserID:   "user-1",
		Name:              "alpha",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1},
	}
	sb.IncrementGeneration()
	if err := appStore.CreateSandbox(ctx, sb); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(noCapacityProvider{}))
	_, err := executor.ReconcileSandbox(ctx, sb)
	if !errors.Is(err, sandboxes.ErrNoSandboxCapacity) {
		t.Fatalf("reconcile error = %v, want ErrNoSandboxCapacity", err)
	}

	updated, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if updated.State != model.SandboxStateFailed {
		t.Fatalf("sandbox state = %q, want failed", updated.State)
	}
	if updated.ErrorMessage == nil || *updated.ErrorMessage != sandboxes.ErrNoSandboxCapacity.Error() {
		t.Fatalf("sandbox error message = %v, want no capacity", updated.ErrorMessage)
	}
}

// A start that could not be delivered is not a failed reconcile. The
// generation asked for the sandbox to exist, and it does; the sandbox is left
// stopped and reported as such, and the next thing to touch it starts it
// (ADR 0017 §§9, 12).
func TestReconcileToleratesAnUndeliverableStart(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)

	startErr := errors.New("worker API returned 500")
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent,
		State:        model.SandboxStatePending,
		Generation:   1,
	})

	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{startErr: startErr}))
	if _, err := executor.ReconcileSandbox(ctx, sb); err != nil {
		t.Fatalf("reconcile = %v, want nil: the sandbox exists, which is what this generation was for", err)
	}

	updated, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if !updated.Converged() {
		t.Fatalf("generations = %d/%d, want converged", updated.ObservedGeneration, updated.Generation)
	}
	if updated.ErrorMessage != nil {
		t.Fatalf("error = %v, want none: a failed instruction is not a failed existence", *updated.ErrorMessage)
	}
}

// A sandbox whose container is gone is rebuilt, and deliberately left stopped:
// recovery brings back what somebody actually uses, not everything that once
// ran (ADR 0017 §13).
func TestReconcileRebuildsAMissingRuntimeWithoutStartingIt(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState:       model.DesiredStatePresent,
		State:              model.SandboxStateReady,
		Generation:         2,
		ObservedGeneration: 1,
	}, model.SandboxRuntimeStateStopped)
	provider := &missingRuntimeProvider{}
	reconciler := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))

	if _, err := reconciler.ReconcileSandbox(ctx, sb); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if provider.createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", provider.createCalls)
	}
	if provider.startCalls != 0 {
		t.Fatalf("start calls = %d, want 0: a rebuilt sandbox stays stopped until used", provider.startCalls)
	}
	updated, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if !updated.Converged() {
		t.Fatalf("generations = %d/%d, want converged", updated.ObservedGeneration, updated.Generation)
	}
	if updated.State != model.SandboxStateReady {
		t.Fatalf("state = %q, want ready: the container exists again", updated.State)
	}
	// The rebuild is an existence change, so it leaves the runtime axis alone.
	// Nothing started the container, and the agent's next report is what says
	// so — the reconciler has no observation of its own to record (ADR 0034 §2).
	if updated.RuntimeState != model.SandboxRuntimeStateStopped {
		t.Fatalf("runtime state = %q, want stopped: a rebuild must not claim to have observed anything", updated.RuntimeState)
	}
}

// A brand-new sandbox is created with Start set, because asking for a sandbox
// means asking for one that runs. A rebuild is not — that is the whole
// difference between restoring a sandbox and resurrecting it (ADR 0017 §13).
func TestReconcileOnlyStartsASandboxThatHasNeverRun(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		state     string
		wantStart bool
	}{
		{name: "first create", state: model.SandboxStatePending, wantStart: true},
		{name: "resumed after its push", state: model.SandboxStateAwaitingSource, wantStart: true},
		{name: "rebuild after the container was lost", state: model.SandboxStateReady, wantStart: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appStore := newExecutorTestStore(t)
			sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
				DesiredState:       model.DesiredStatePresent,
				State:              tc.state,
				Generation:         2,
				ObservedGeneration: 1,
			})
			provider := &recordingCreateProvider{}
			reconciler := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))

			if _, err := reconciler.ReconcileSandbox(ctx, sb); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if provider.lastStart != tc.wantStart {
				t.Fatalf("create asked to start = %v, want %v", provider.lastStart, tc.wantStart)
			}
		})
	}
}

type recordingCreateProvider struct {
	sandboxes.Provider
	lastStart bool
}

func (p *recordingCreateProvider) Create(_ context.Context, _ sandboxes.SandboxRef, state []byte, opts sandboxes.CreateOptions) (*sandboxes.Sandbox, []byte, error) {
	p.lastStart = opts.Start
	return &sandboxes.Sandbox{ID: "runtime-1"}, state, nil
}

type missingRuntimeProvider struct {
	sandboxes.Provider
	createCalls int
	startCalls  int
	stopCalls   int
}

func (p *missingRuntimeProvider) Create(context.Context, sandboxes.SandboxRef, []byte, sandboxes.CreateOptions) (*sandboxes.Sandbox, []byte, error) {
	p.createCalls++
	return &sandboxes.Sandbox{ID: "runtime-1", Status: sandboxes.StatusCreated}, []byte(`{"runtime":"created"}`), nil
}

func (p *missingRuntimeProvider) Start(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	p.startCalls++
	return nil, nil
}

func (p *missingRuntimeProvider) Stop(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	p.stopCalls++
	if p.stopCalls == 1 {
		return nil, sandboxes.ErrNotFound
	}
	return []byte(`{"runtime":"stopped"}`), nil
}

func (p *missingRuntimeProvider) PowerDown(_ context.Context, _ sandboxes.SandboxRef, state []byte, _ sandboxes.PowerDownReason) (sandboxes.Wake, []byte, error) {
	return sandboxes.Wake{}, state, nil
}

func (p *missingRuntimeProvider) Suspend(_ context.Context, _ sandboxes.SandboxRef, state []byte) ([]byte, error) {
	return state, nil
}

func (p *missingRuntimeProvider) Restart(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}

// A pool that cannot obtain a sandbox's pinned image has answered for the pin,
// not failed an attempt. The reconciler records that as the failure's reason, so
// a client can say what is wrong and offer the upgrade that re-pins it; any
// other failure is recorded with no reason at all.
func TestReconcileRecordsAnUnavailableImageAsTheFailureReason(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		createErr error
		reason    string
	}{
		"image unavailable": {&sandboxes.ImageUnavailableError{Message: `"harness:local" is not on this pool`}, model.FailureReasonImageUnavailable},
		"anything else":     {errors.New("pool agent returned 500"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			appStore := newExecutorTestStore(t)
			sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
				DesiredState: model.DesiredStatePresent,
				State:        model.SandboxStatePending,
				Generation:   1,
			})
			executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: tc.createErr}))
			if _, err := executor.ReconcileSandbox(ctx, sb); err == nil {
				t.Fatal("reconcile succeeded against a failing create")
			}
			assertSandboxFailed(t, appStore, sb.ProjectID, sb.ID, tc.createErr.Error())
			updated, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
			if err != nil {
				t.Fatal(err)
			}
			if updated.ErrorReason != tc.reason {
				t.Fatalf("error reason = %q, want %q", updated.ErrorReason, tc.reason)
			}
		})
	}
}

// A create the pool did not take is not a failure of the sandbox. An agent
// older than this server is the window of an upgrade: the server restarts
// first, and the pool's agent is replaced after it; settling that latched it
// for good, and a stopped sandbox re-pinned in the window stayed in error after
// its pool had caught up (#523). An unreachable pool (an agent restart, a
// dropped tunnel) settled a create the same way (#2298). The reconcile says why
// it waits, leaves the generation unobserved for the engine's retry, and the
// first create the pool takes converges it, starting one that has never run as
// it would have.
func TestReconcileWaitsOutACreateThePoolDidNotTake(t *testing.T) {
	ctx := context.Background()
	for errName, notTaken := range map[string]error{
		"an older agent":      fmt.Errorf("%w: status 400: decode request: unexpected field \"pullSources\"", sandboxes.ErrPoolAgentUnsupported),
		"an unreachable pool": fmt.Errorf("%w: pool pool-1 has no host running", sandbox.ErrPoolNotReachable),
	} {
		for name, tc := range map[string]struct {
			lifecycle model.ResourceLifecycle
			started   bool
		}{
			"a re-pinned stopped sandbox": {model.ResourceLifecycle{
				DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady, Generation: 3, ObservedGeneration: 2,
			}, false},
			"a sandbox that has never run": {model.ResourceLifecycle{
				DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
			}, true},
		} {
			t.Run(errName+"/"+name, func(t *testing.T) {
				appStore := newExecutorTestStore(t)
				sb := createSandboxForReconcile(t, appStore, tc.lifecycle)

				down := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: notTaken}))
				if _, err := down.ReconcileSandbox(ctx, sb); !errors.Is(err, notTaken) {
					t.Fatalf("reconcile = %v, want %v returned for the engine to retry", err, notTaken)
				}
				waiting, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
				if err != nil {
					t.Fatal(err)
				}
				if waiting.Converged() {
					t.Fatal("the reconcile settled the generation; nothing would try the create again")
				}
				if waiting.State != tc.lifecycle.State {
					t.Fatalf("state = %q, want %q kept while it waits", waiting.State, tc.lifecycle.State)
				}
				if waiting.ErrorMessage == nil || *waiting.ErrorMessage != notTaken.Error() {
					t.Fatalf("error message = %v, want why it waits", waiting.ErrorMessage)
				}

				provider := &recordingCreateProvider{}
				up := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))
				if _, err := up.ReconcileSandbox(ctx, waiting); err != nil {
					t.Fatalf("reconcile once the pool takes the create: %v", err)
				}
				converged, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !converged.Converged() || converged.State != model.SandboxStateReady || converged.ErrorMessage != nil {
					t.Fatalf("after the retry: state %q, observed %d of %d, error %v; want ready, converged, no error",
						converged.State, converged.ObservedGeneration, converged.Generation, converged.ErrorMessage)
				}
				if provider.lastStart != tc.started {
					t.Fatalf("create asked to start = %v, want %v", provider.lastStart, tc.started)
				}
			})
		}
	}
}

// A create whose wait ran out on a pool that has served before — one
// re-registering after a server restart, its agent being handed over — is not
// settled failed: it keeps its state, records nothing as its error, and is
// retried by the engine, from a wait start that later retries keep. The first
// create the pool takes converges it, starting one that has never run (#2281).
func TestReconcileRetriesACreateWhosePoolIsComingBack(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	// Unreachable as well as coming back: the cap wins over the uncapped retry.
	away := &sandboxes.PoolComingBack{PoolID: "pool-1", Err: fmt.Errorf("pool pool-1 failed: %w", sandbox.ErrPoolNotReachable)}

	waiting := sb
	var since time.Time
	for attempt := range 2 {
		retrying := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: away}))
		if _, err := retrying.ReconcileSandbox(ctx, waiting); !errors.As(err, new(*sandboxes.PoolComingBack)) {
			t.Fatalf("attempt %d: reconcile = %v, want the pool's absence returned for the engine to retry", attempt, err)
		}
		var err error
		waiting, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
		if err != nil {
			t.Fatal(err)
		}
		if waiting.Converged() || waiting.State != model.SandboxStatePending || waiting.ErrorMessage != nil {
			t.Fatalf("attempt %d: state %q, observed %d of %d, error %v; want pending, unobserved, no error",
				attempt, waiting.State, waiting.ObservedGeneration, waiting.Generation, waiting.ErrorMessage)
		}
		if waiting.PoolWaitSince == nil || waiting.PoolWaitGeneration != waiting.Generation {
			t.Fatalf("attempt %d: wait since %v of generation %d; want the start of this generation's wait", attempt, waiting.PoolWaitSince, waiting.PoolWaitGeneration)
		}
		if attempt == 0 {
			since = *waiting.PoolWaitSince
		} else if !waiting.PoolWaitSince.Equal(since) {
			t.Fatalf("a retry moved the wait's start from %v to %v", since, *waiting.PoolWaitSince)
		}
	}

	provider := &recordingCreateProvider{}
	back := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))
	if _, err := back.ReconcileSandbox(ctx, waiting); err != nil {
		t.Fatalf("reconcile once the pool is back: %v", err)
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
	if converged.PoolWaitSince != nil {
		t.Fatalf("wait since %v survived the create that landed; a later rebuild would start its wait from it", converged.PoolWaitSince)
	}
}

// A lost container is rebuilt by an ensure on a generation already observed.
// Its wait for a pool coming back is recorded and capped all the same: a wait
// recorded only on an unobserved generation started afresh on every retry,
// and the rebuild was retried for ever (#2281).
func TestReconcileCapsARebuildWhosePoolIsComingBack(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady, Generation: 2, ObservedGeneration: 2,
	})
	// Unreachable as well as coming back: the cap wins over the uncapped retry.
	away := &sandboxes.PoolComingBack{PoolID: "pool-1", Err: fmt.Errorf("pool pool-1 failed: %w", sandbox.ErrPoolNotReachable)}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: away}))
	if _, err := executor.ReconcileSandbox(ctx, sb); !errors.As(err, new(*sandboxes.PoolComingBack)) {
		t.Fatalf("reconcile = %v, want the pool's absence returned for the engine to retry", err)
	}
	waiting, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.PoolWaitSince == nil || waiting.PoolWaitGeneration != 2 || waiting.ErrorMessage != nil {
		t.Fatalf("wait since %v of generation %d, error %v; want this generation's wait recorded and no error", waiting.PoolWaitSince, waiting.PoolWaitGeneration, waiting.ErrorMessage)
	}

	// The same wait, thirty-one minutes on.
	if err := appStore.RecordSandboxPoolWait(ctx, waiting, 2, nil); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-31 * time.Minute)
	if err := appStore.RecordSandboxPoolWait(ctx, waiting, 2, &longAgo); err != nil {
		t.Fatal(err)
	}
	if waiting, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.ReconcileSandbox(ctx, waiting); err == nil {
		t.Fatal("reconcile succeeded against a pool that stayed away")
	}
	assertSandboxFailed(t, appStore, sb.ProjectID, sb.ID, "pool pool-1 failed: pool agent is not reachable")
}

// A create that lands but parks for its client's push ends its pool wait too.
// Left recorded, the generation's next run — the push's re-run, a lost
// container rebuilt — met an away pool with a start more than thirty minutes
// old and settled failed on its first try (#2281).
func TestReconcileClearsThePoolWaitOfACreateThatParksForItsPush(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	sb.Source = &model.GitSource{Kind: "git", Delivery: model.GitSourceDeliveryPush}
	if err := appStore.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-10 * time.Minute)
	if err := appStore.RecordSandboxPoolWait(ctx, sb, 1, &longAgo); err != nil {
		t.Fatal(err)
	}
	sb, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}

	back := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(&recordingCreateProvider{}))
	if _, err := back.ReconcileSandbox(ctx, sb); err != nil {
		t.Fatalf("reconcile once the pool is back: %v", err)
	}
	parked, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != model.SandboxStateAwaitingSource {
		t.Fatalf("state = %q, want awaiting_source: the push is still owed", parked.State)
	}
	if parked.PoolWaitSince != nil {
		t.Fatalf("wait since %v survived the create that landed and parked", parked.PoolWaitSince)
	}
}

// A wait recorded after this reconcile read the row, by another reconcile of
// the same generation (a repair's own, beside the engine's), is still cleared
// by the create that lands: kept, it would cap a later rebuild of this
// generation from a start long past (#2281).
func TestReconcileClearsAPoolWaitRecordedAfterItReadTheRow(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	stale, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-10 * time.Minute)
	if err := appStore.RecordSandboxPoolWait(ctx, sb, 1, &since); err != nil {
		t.Fatal(err)
	}

	back := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(&recordingCreateProvider{}))
	if _, err := back.ReconcileSandbox(ctx, stale); err != nil {
		t.Fatalf("reconcile once the pool is back: %v", err)
	}
	landed, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if landed.PoolWaitSince != nil {
		t.Fatalf("wait since %v survived the create that landed", landed.PoolWaitSince)
	}
}

// New intent starts a new wait. A start recorded for an earlier generation is
// not this one's: judged by it, the new create settled failed on its first
// try against a clock it never ran (#2281).
func TestReconcileStartsANewPoolWaitForNewIntent(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	longAgo := time.Now().Add(-31 * time.Minute)
	if err := appStore.RecordSandboxPoolWait(ctx, sb, 1, &longAgo); err != nil {
		t.Fatal(err)
	}
	sb, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sb.PoolWaitSince == nil || sb.PoolWaitGeneration != 1 {
		t.Fatalf("fixture: wait since %v of generation %d, want generation 1's", sb.PoolWaitSince, sb.PoolWaitGeneration)
	}
	sb.Generation = 2
	if err := appStore.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if sb, err = appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); err != nil {
		t.Fatal(err)
	}

	away := &sandboxes.PoolComingBack{PoolID: "pool-1", Err: errors.New("pool pool-1 failed: timed out waiting for the pool agent to become ready")}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: away}))
	if _, err := executor.ReconcileSandbox(ctx, sb); !errors.As(err, new(*sandboxes.PoolComingBack)) {
		t.Fatalf("reconcile = %v, want the pool's absence returned for the engine to retry", err)
	}
	waiting, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.Converged() || waiting.ErrorMessage != nil {
		t.Fatalf("observed %d of %d, error %v; want generation 2 retried, not settled on generation 1's clock",
			waiting.ObservedGeneration, waiting.Generation, waiting.ErrorMessage)
	}
	if waiting.PoolWaitGeneration != 2 || waiting.PoolWaitSince == nil || time.Since(*waiting.PoolWaitSince) > time.Minute {
		t.Fatalf("wait since %v of generation %d; want a fresh start for generation 2", waiting.PoolWaitSince, waiting.PoolWaitGeneration)
	}
}

// The retry is capped: a create still finding its pool away thirty minutes
// after it first did is settled failed, with the last attempt's account as its
// error (#2281).
func TestReconcileSettlesACreateWhosePoolStaysAway(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	longAgo := time.Now().Add(-31 * time.Minute)
	if err := appStore.RecordSandboxPoolWait(ctx, sb, sb.Generation, &longAgo); err != nil {
		t.Fatal(err)
	}
	sb, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	away := &sandboxes.PoolComingBack{PoolID: "pool-1", Err: errors.New("pool pool-1 failed: timed out waiting for the pool agent to become ready")}
	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: away}))
	if _, err := executor.ReconcileSandbox(ctx, sb); err == nil {
		t.Fatal("reconcile succeeded against a pool that stayed away")
	}
	assertSandboxFailed(t, appStore, sb.ProjectID, sb.ID, "pool pool-1 failed: timed out waiting for the pool agent to become ready")
}

// A pool that is not making a box until its plan's snapshot is built is a
// wait, not a failure: the create is asked again on an interval, the box keeps
// its state and no error, its generation stays unobserved, and the reason it
// waits is recorded as provisioning progress, which a client attaching reads.
func TestReconcileWaitsForAPoolsSnapshotWithoutFailing(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending, Generation: 1,
	})
	pending := fmt.Errorf("create: %w", &sandboxes.SnapshotPendingError{Reason: "its plan's snapshot is being built"})

	waiting := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{createErr: pending}))
	result, err := waiting.ReconcileSandbox(ctx, sb)
	if err != nil {
		t.Fatalf("reconcile while the pool waits for its snapshot = %v, want no error", err)
	}
	if result.RequeueAt.IsZero() {
		t.Fatal("the create is not asked again: no requeue")
	}
	got, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Converged() || got.State != model.SandboxStatePending || got.ErrorMessage != nil {
		t.Fatalf("state %q, converged %v, error %v; want pending, unobserved, no error", got.State, got.Converged(), got.ErrorMessage)
	}
	var progress struct{ Phase, Reason string }
	if err := json.Unmarshal(got.ProvisionProgress, &progress); err != nil {
		t.Fatalf("progress %q: %v", got.ProvisionProgress, err)
	}
	if progress.Phase != "waiting_for_snapshot" || progress.Reason != "its plan's snapshot is being built" || got.ProvisionProgressAt == nil {
		t.Fatalf("progress = %+v at %v, want it waiting for the snapshot, stamped", progress, got.ProvisionProgressAt)
	}

	provider := &recordingCreateProvider{}
	current := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(provider))
	if _, err := current.ReconcileSandbox(ctx, got); err != nil {
		t.Fatalf("reconcile once the snapshot is built: %v", err)
	}
	done, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !done.Converged() || done.ErrorMessage != nil {
		t.Fatalf("after the retry: converged %v, error %v; want converged", done.Converged(), done.ErrorMessage)
	}
}

// A removal the pool refuses is not settled: the purge stays unobserved, reads
// `deleting`, and the engine retries it (ADR 0022 §3).
func TestReconcileSandboxKeepsAFailedDeletePending(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)

	removeErr := errors.New("remove failed")
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState:       model.DesiredStateDeleted,
		State:              model.SandboxStateReady,
		Generation:         2,
		ObservedGeneration: 1,
	})

	executor := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{removeErr: removeErr}))
	_, err := executor.ReconcileSandbox(ctx, sb)
	if !errors.Is(err, removeErr) {
		t.Fatalf("reconcile error = %v, want %v", err, removeErr)
	}

	pending, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.Converged() || pending.ErrorMessage != nil || pending.DisplayState() != "deleting" {
		t.Fatalf("after a removal the pool refused: state %q, converged %v, error %v, display %q; want deleting, unsettled",
			pending.State, pending.Converged(), pending.ErrorMessage, pending.DisplayState())
	}
}

func TestReconcileSandboxSoftDeletesAfterRuntimeRemoval(t *testing.T) {
	ctx := context.Background()
	appStore := newExecutorTestStore(t)
	sb := createSandboxForReconcile(t, appStore, model.ResourceLifecycle{
		DesiredState:       model.DesiredStateDeleted,
		State:              model.SandboxStateReady,
		Generation:         2,
		ObservedGeneration: 1,
	})

	reconciler := sandboxes.NewSandboxReconciler(appStore, sandboxes.WithSandboxProvider(failingSandboxProvider{}))
	if _, err := reconciler.ReconcileSandbox(ctx, sb); err != nil {
		t.Fatalf("reconcile delete: %v", err)
	}

	if _, err := appStore.GetSandbox(ctx, sb.ProjectID, sb.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get deleted sandbox = %v, want not found", err)
	}
	assigned, err := appStore.CountSandboxesForPool(ctx, sb.ProjectID, sb.PoolID)
	if err != nil {
		t.Fatalf("count assigned sandboxes: %v", err)
	}
	if assigned != 0 {
		t.Fatalf("assigned sandboxes = %d, want 0", assigned)
	}
}

type noCapacityProvider struct {
	sandboxes.Provider
}

func (noCapacityProvider) Create(context.Context, sandboxes.SandboxRef, []byte, sandboxes.CreateOptions) (*sandboxes.Sandbox, []byte, error) {
	return nil, nil, sandboxes.ErrNoSandboxCapacity
}

type failingSandboxProvider struct {
	sandboxes.Provider
	createErr  error
	startErr   error
	stopErr    error
	archiveErr error
	removeErr  error
}

func (p failingSandboxProvider) Create(context.Context, sandboxes.SandboxRef, []byte, sandboxes.CreateOptions) (*sandboxes.Sandbox, []byte, error) {
	if p.createErr != nil {
		return nil, nil, p.createErr
	}
	return &sandboxes.Sandbox{ID: "runtime-1", Status: sandboxes.StatusCreated}, []byte(`{"runtime":"created"}`), nil
}

func (p failingSandboxProvider) Start(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	if p.startErr != nil {
		return nil, p.startErr
	}
	return []byte(`{"runtime":"running"}`), nil
}

func (p failingSandboxProvider) Stop(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	if p.stopErr != nil {
		return nil, p.stopErr
	}
	return []byte(`{"runtime":"stopped"}`), nil
}

func (p failingSandboxProvider) PowerDown(_ context.Context, _ sandboxes.SandboxRef, state []byte, _ sandboxes.PowerDownReason) (sandboxes.Wake, []byte, error) {
	return sandboxes.Wake{}, state, nil
}

func (p failingSandboxProvider) Suspend(_ context.Context, _ sandboxes.SandboxRef, state []byte) ([]byte, error) {
	return state, nil
}

func (p failingSandboxProvider) Restart(context.Context, sandboxes.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}

func (p failingSandboxProvider) Archive(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	return nil, p.archiveErr
}

func (p failingSandboxProvider) Remove(context.Context, sandboxes.SandboxRef, []byte) ([]byte, error) {
	if p.removeErr != nil {
		return nil, p.removeErr
	}
	return nil, nil
}

// createSandboxForReconcile builds a sandbox on a fresh pool. runtimeState is
// optional and names what the pool agent last observed, which since ADR 0034 is
// a different field from the lifecycle's existence state.
func createSandboxForReconcile(t *testing.T, appStore *store.Store, lifecycle model.ResourceLifecycle, runtimeState ...string) *model.Sandbox {
	t.Helper()
	ctx := context.Background()
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "test", Name: "test"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID}}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	sb := &model.Sandbox{
		ID:                "sandbox-1",
		ProjectID:         "project-1",
		PoolID:            pool.ID,
		CreatedByUserID:   "user-1",
		Name:              "alpha",
		ResourceLifecycle: lifecycle,
	}
	if len(runtimeState) > 0 {
		sb.RuntimeState = runtimeState[0]
	}
	if err := appStore.CreateSandbox(ctx, sb); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	return sb
}

func assertSandboxFailed(t *testing.T, appStore *store.Store, projectID, sandboxID, message string) {
	t.Helper()
	updated, err := appStore.GetSandbox(context.Background(), projectID, sandboxID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if updated.State != model.SandboxStateFailed {
		t.Fatalf("sandbox state = %q, want failed", updated.State)
	}
	if updated.ErrorMessage == nil || *updated.ErrorMessage != message {
		t.Fatalf("sandbox error message = %v, want %q", updated.ErrorMessage, message)
	}
}

func newExecutorTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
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
	project := &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}
	if err := db.Write.WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	return store.New(db.Write, db.Read)
}

func (p *missingRuntimeProvider) PullSource(context.Context, sandboxes.SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error) {
	panic("unexpected source pull")
}

func (p *missingRuntimeProvider) RefreshSource(context.Context, sandboxes.SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	panic("unexpected source refresh")
}

func (p failingSandboxProvider) PullSource(context.Context, sandboxes.SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error) {
	panic("unexpected source pull")
}

func (p failingSandboxProvider) RefreshSource(context.Context, sandboxes.SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	panic("unexpected source refresh")
}
