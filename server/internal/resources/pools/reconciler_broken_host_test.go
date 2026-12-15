package pools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// brokenHostProvider is a pool runtime whose reconcile answers reconciled,
// and whose repair records why it was asked for and closes placement, as
// every provider's repair does before it replaces anything.
type brokenHostProvider struct {
	stubPoolProvider
	reconciled error
	repairs    []string
	// stoppedFor is, when set, the cause each repair says it stopped the
	// host for, which it says before begin, as a provider does once it has
	// stopped the host and before a new one comes up.
	stoppedFor string
	// repairErr is, when set, what each repair fails with once it has
	// closed placement.
	repairErr error
}

func (p *brokenHostProvider) ReconcilePool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, func(context.Context) error) error {
	return p.reconciled
}

func (p *brokenHostProvider) RepairPool(ctx context.Context, _ sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, _ *model.Pool, reason string, begin func(context.Context) error, hostStopped sandbox.HostStopped) error {
	p.repairs = append(p.repairs, reason)
	if p.stoppedFor != "" {
		hostStopped(ctx, p.stoppedFor)
	}
	if err := begin(ctx); err != nil {
		return err
	}
	return p.repairErr
}

// brokenHostPool is a registered pool, active since long ago, whose agent
// last reported at lastSeen; shape adjusts it before it is stored.
func brokenHostPool(t *testing.T, runtime *brokenHostProvider, lastSeen time.Time, shape func(*model.Pool)) (*store.Store, *PoolReconciler, string) {
	t.Helper()
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC().Add(-24 * time.Hour)
	lastSeen = lastSeen.UTC()
	pool := &model.Pool{
		ID:               "pool-1",
		ProjectID:        "project-1",
		PoolManifest:     model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:            true,
		Schedulable:      true,
		RegisteredAt:     &registeredAt,
		LastSeenAt:       &lastSeen,
		StatusReportedAt: &lastSeen,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.SetState(model.PoolStateActive)
	pool.StateChangedAt = registeredAt
	pool.ObservedGeneration = pool.Generation
	if shape != nil {
		shape(pool)
	}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	return appStore, NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil), PoolDirtyID(pool.ProjectID, pool.ID)
}

func getBrokenHostPool(t *testing.T, appStore *store.Store) *model.Pool {
	t.Helper()
	pool, err := appStore.GetPool(context.Background(), "project-1", "pool-1")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	return pool
}

// errUnresponsiveHost is a provider that reports the pool's host up, whose
// agent does not answer the server.
var errUnresponsiveHost = fmt.Errorf("%w: %w: pool pool-1's agent does not answer the server: connection refused", sandbox.ErrPoolNotReachable, sandbox.ErrPoolHostUnresponsive)

// A registered pool whose agent has been silent past the bound, while its
// provider reports its host up and the host does not answer, is repaired —
// once: the repair moves the pool's clock, so the next pass, finding it
// still silent, waits out the bound again rather than restarting it at every
// pass (ADR 26-12-01-798 §1).
func TestReconcileRepairsAPoolSilentPastTheBoundWhoseHostDoesNotAnswer(t *testing.T) {
	ctx := context.Background()
	runtime := &brokenHostProvider{reconciled: errUnresponsiveHost}
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)

	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 1 || !strings.Contains(runtime.repairs[0], "has not reported since") {
		t.Fatalf("repairs = %q, want one, for the silent agent", runtime.repairs)
	}
	repaired := getBrokenHostPool(t, appStore)
	if repaired.State != model.PoolStateOffline {
		t.Fatalf("state = %q, want offline until the restarted agent reports", repaired.State)
	}
	if time.Since(repaired.StateChangedAt) > time.Minute {
		t.Fatalf("state changed at %s, want the repair's moment: it paces the next one", repaired.StateChangedAt)
	}

	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if len(runtime.repairs) != 1 {
		t.Fatalf("repairs = %d after a second pass, want 1: the next repair waits out the bound", len(runtime.repairs))
	}
}

// A pass whose provider reconcile succeeded repairs nothing however long the
// pool has been silent: its provider reached the host, and the silence may be
// the server's own — one that slept, or one its pools cannot reach.
func TestReconcileDoesNotRepairASilentPoolWhoseReconcileSucceeds(t *testing.T) {
	runtime := &brokenHostProvider{}
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none over a host its provider reached", runtime.repairs)
	}
	if state := getBrokenHostPool(t, appStore).State; state != model.PoolStateOffline {
		t.Fatalf("state = %q, want offline", state)
	}
}

// A pool silent for less than the bound is offline, and only that.
func TestReconcileDoesNotRepairAPoolSilentWithinTheBound(t *testing.T) {
	runtime := &brokenHostProvider{reconciled: errUnresponsiveHost}
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-2*poolHeartbeatTimeout), nil)

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none within the bound", runtime.repairs)
	}
	if state := getBrokenHostPool(t, appStore).State; state != model.PoolStateOffline {
		t.Fatalf("state = %q, want offline", state)
	}
}

// A provider whose own service does not answer is waited on however long the
// pool has been silent: restarting every pool on a provider that is down
// would take down every box that outlived the outage. The wait says what it
// is on, on the pool, so it reads without the server log (§3).
func TestReconcileWaitsOutAProviderThatDoesNotAnswer(t *testing.T) {
	runtime := &brokenHostProvider{reconciled: fmt.Errorf("pool pool-1's machine cannot be looked up: dial tcp: i/o timeout: %w", sandbox.ErrPoolNotReachable)}
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)

	result, err := reconciler.Reconcile(context.Background(), id)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if result.RequeueAt.IsZero() {
		t.Fatal("the wait did not ask to be looked at again")
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none over a provider that does not answer", runtime.repairs)
	}
	pool := getBrokenHostPool(t, appStore)
	if pool.State != model.PoolStateOffline || pool.ErrorMessage == nil ||
		!strings.Contains(*pool.ErrorMessage, "waiting on its host") || !strings.Contains(*pool.ErrorMessage, "cannot be looked up") {
		t.Fatalf("state %q, error %v; want offline, waiting on its host, saying why", pool.State, pool.ErrorMessage)
	}
	if pool.ObservedGeneration != pool.Generation {
		t.Fatalf("observed generation = %d, want %d unchanged", pool.ObservedGeneration, pool.Generation)
	}
}

// A host its provider reports up, whose guest does not answer, is repaired
// past the bound, though every wait reads it as not reachable (§2).
func TestReconcileRepairsAnUnresponsiveHostPastTheBound(t *testing.T) {
	runtime := &brokenHostProvider{reconciled: fmt.Errorf("reach pool pool-1's machine: %w: %w", sandbox.ErrPoolNotReachable, sandbox.ErrPoolHostUnresponsive)}
	_, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 1 || !strings.Contains(runtime.repairs[0], "reach pool pool-1's machine") {
		t.Fatalf("repairs = %q, want one, naming the guest that does not answer", runtime.repairs)
	}
}

// A guest that answers with a failure (archil's "systemd is not running in
// the guest") is a provider that answered: repaired past the bound with no
// sandbox assigned, where a failed reconcile alone repairs only a pool with
// one.
func TestReconcileRepairsAPoolWhoseReconcileFailsPastTheBound(t *testing.T) {
	runtime := &brokenHostProvider{reconciled: errors.New("exit 125: systemd is not running in the guest")}
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 1 {
		t.Fatalf("repairs = %q, want one", runtime.repairs)
	}
	if pool := getBrokenHostPool(t, appStore); pool.ErrorMessage == nil || !strings.Contains(*pool.ErrorMessage, "has not reported") {
		t.Fatalf("error = %v, want the offline verdict", pool.ErrorMessage)
	}
}

// A server that has just started gives every pool a fresh bound: its first
// passes never repair over the previous run's silence.
func TestReconcileDoesNotRepairOverThePreviousRunsSilence(t *testing.T) {
	runtime := &brokenHostProvider{reconciled: errUnresponsiveHost}
	_, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), func(pool *model.Pool) {
		started := time.Now().UTC().Add(-poolHeartbeatTimeout - time.Minute)
		pool.HealthCheckStartedAt = &started
	})

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none within the bound since this server started", runtime.repairs)
	}
}

// hostFailed is a pool's agent reporting, fresh, a host that cannot write its
// disk since since.
func hostFailed(since time.Time) func(*model.Pool) {
	return func(pool *model.Pool) {
		pool.Schedulable, pool.Degraded = false, true
		since := since.UTC()
		pool.HealthConditions = []poolhealth.Condition{
			{Type: poolhealth.TypeHost, Status: poolhealth.StatusFailed, Message: "the pool's host cannot write its disk: /var/lib/discobox: read-only file system", Since: &since},
			{Type: poolhealth.TypeDisk, Status: poolhealth.StatusOK},
		}
	}
}

// A heartbeating pool whose agent reports a host that cannot write its disk
// is repaired once the failure has lasted past the bound, naming it (§5).
func TestReconcileRepairsAPoolReportingAFailedHostPastTheBound(t *testing.T) {
	runtime := &brokenHostProvider{}
	_, reconciler, id := brokenHostPool(t, runtime, time.Now(), hostFailed(time.Now().Add(-time.Hour)))

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 1 || !strings.Contains(runtime.repairs[0], "read-only file system") {
		t.Fatalf("repairs = %q, want one, naming the host's failure", runtime.repairs)
	}
}

// A host failure younger than the bound — one slow write — repairs nothing.
func TestReconcileDoesNotRepairAFreshHostFailure(t *testing.T) {
	runtime := &brokenHostProvider{}
	_, reconciler, id := brokenHostPool(t, runtime, time.Now(), hostFailed(time.Now().Add(-time.Minute)))

	if _, err := reconciler.Reconcile(context.Background(), id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none within the bound", runtime.repairs)
	}
}

// A settle over a pool that is still silent leaves when it went offline as
// it was: it is the clock the pool's repair is paced by.
func TestSettlingAnOfflinePoolKeepsWhenItWentOffline(t *testing.T) {
	ctx := context.Background()
	runtime := &brokenHostProvider{}
	wentOffline := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-2*poolHeartbeatTimeout), func(pool *model.Pool) {
		message := "pool agent has not reported"
		pool.State, pool.StateChangedAt, pool.ErrorMessage = model.PoolStateOffline, wentOffline, &message
	})

	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	pool := getBrokenHostPool(t, appStore)
	if pool.State != model.PoolStateOffline || !pool.StateChangedAt.Equal(wentOffline) {
		t.Fatalf("state %q changed at %s, want offline since %s", pool.State, pool.StateChangedAt, wentOffline)
	}
}

// A repair that stopped the pool's host is recorded on the pool, with the
// reconciler's reason and the provider's cause, and on each of its boxes that
// was up when it began; a box already stopped is not one it stopped
// (ADR 26-12-02-200 §§2–3). A repair that stopped nothing records nothing.
func TestReconcileRecordsARepairThatStoppedThePoolsBoxes(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			ctx := context.Background()
			runtime := &brokenHostProvider{reconciled: errUnresponsiveHost}
			if stopped {
				runtime.stoppedFor = "the pool's VM did not answer: its Docker daemon did not answer within 15s"
			}
			appStore, reconciler, id := brokenHostPool(t, runtime, time.Now().Add(-time.Hour), nil)
			for i, state := range []string{model.SandboxRuntimeStateRunning, model.SandboxRuntimeStateStopped} {
				row := &model.Sandbox{ID: fmt.Sprintf("sandbox-%d", i), ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: fmt.Sprintf("box-%d", i)}
				row.DesiredState = model.DesiredStatePresent
				if err := appStore.CreateSandbox(ctx, row); err != nil {
					t.Fatal(err)
				}
				if _, err := appStore.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
					PoolID: "pool-1", BootID: "boot-1", Sequence: int64(i + 1), ReportedAt: time.Now().UTC().Add(-time.Hour),
					Reports: []store.SandboxStateReport{{SandboxID: row.ID, State: state}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := time.Now().UTC()

			if _, err := reconciler.Reconcile(ctx, id); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if len(runtime.repairs) != 1 {
				t.Fatalf("repairs = %q, want one", runtime.repairs)
			}
			restart := getBrokenHostPool(t, appStore).LastRestart
			running, err := appStore.GetSandbox(ctx, "project-1", "sandbox-0")
			if err != nil {
				t.Fatal(err)
			}
			idle, err := appStore.GetSandbox(ctx, "project-1", "sandbox-1")
			if err != nil {
				t.Fatal(err)
			}
			if !stopped {
				if restart != nil || running.PoolRestart != nil {
					t.Fatalf("a repair that stopped no box recorded %+v and %+v", restart, running.PoolRestart)
				}
				return
			}
			if restart == nil {
				t.Fatal("the pool records no restart")
			}
			if restart.At.Before(before.Add(-time.Second)) || !strings.HasPrefix(restart.Reason, "pool agent has not reported since") ||
				!strings.HasSuffix(restart.Reason, "; "+runtime.stoppedFor) {
				t.Fatalf("restart = %+v, want the repair's moment and its reason then the provider's cause", restart)
			}
			if len(restart.SandboxIDs) != 1 || restart.SandboxIDs[0] != "sandbox-0" {
				t.Fatalf("restart stopped %v, want the running box alone", restart.SandboxIDs)
			}
			// A box is told the provider's cause alone, not the pool's
			// failure text, which a box is not sent.
			if running.PoolRestart == nil || !running.PoolRestart.At.Equal(restart.At) || running.PoolRestart.Reason != runtime.stoppedFor {
				t.Fatalf("running box records %+v, want the restart's time and the provider's cause", running.PoolRestart)
			}
			if idle.PoolRestart != nil {
				t.Fatalf("a box already stopped records %+v", idle.PoolRestart)
			}
		})
	}
}
