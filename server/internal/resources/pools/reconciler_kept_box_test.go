package pools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// failingApplyProvider is a provider whose in-place apply fails on every
// pass, as discovm's and dockerworker's do on a running pool: it closes
// placement, reports the box kept and settles cleanly. kept is what it
// reports, the host's read-only root by default, and applies makes the next
// pass's apply succeed.
type failingApplyProvider struct {
	brokenHostProvider
	kept    error
	applies bool
}

// errReadOnlyRoot is what poolruntime reports of a pool's box whose root
// refused the box's own tree (ADR 26-12-08-241 §3).
var errReadOnlyRoot = fmt.Errorf("its moved bundles did not apply: %w", hostFilesystem{errors.New("make the pool's identity: a filesystem in the pool's box is read-only: place the tree in /: boxd: copy into /: exit 2: tar: opt/discobox: Cannot mkdir: Read-only file system")})

type hostFilesystem struct{ error }

func (e hostFilesystem) Unwrap() error        { return e.error }
func (e hostFilesystem) Is(target error) bool { return target == sandbox.ErrPoolHostFilesystem }

func (p *failingApplyProvider) ReconcilePool(ctx context.Context, _ sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, _ *model.Pool, begin func(context.Context) error) error {
	if err := begin(ctx); err != nil {
		return err
	}
	if p.applies {
		return nil
	}
	sandbox.ReportBoxKept(ctx, cmp.Or(p.kept, errReadOnlyRoot))
	return nil
}

// A pool whose in-place apply has failed past the repair bound, on a
// read-only filesystem, says so on its row and is repaired, though its old
// agent goes on reporting ready.
func TestReconcileActsOnAnApplyThatKeepsFailing(t *testing.T) {
	ctx := context.Background()
	defer func(bound time.Duration) { poolHostRepairAfter = bound }(poolHostRepairAfter)
	poolHostRepairAfter = 50 * time.Millisecond

	runtime := &failingApplyProvider{}
	appStore, _, id := brokenHostPool(t, &runtime.brokenHostProvider, time.Now(), nil)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)
	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)

	for pass := range 5 {
		if _, err := reconciler.Reconcile(ctx, id); err != nil {
			t.Fatalf("reconcile %d: %v", pass, err)
		}
		pool := getBrokenHostPool(t, appStore)
		t.Logf("pass %d: state=%s ready=%t schedulable=%t stateChangedAt=%s", pass, pool.State, pool.Ready, pool.Schedulable, pool.StateChangedAt.Format("15:04:05.000"))
		time.Sleep(2 * poolHostRepairAfter)
	}

	row, err := json.Marshal(getBrokenHostPool(t, appStore))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(row), "did not apply") {
		t.Errorf("the pool's row says nothing of 5 failed applies: %s", row)
	}
	if len(runtime.repairs) == 0 {
		t.Errorf("repairs = none, want one: the host is read-only and every apply has failed past the bound")
	}
}

// A pass that kept the box settles without a retry, and says it failed, so
// the failure counter sees it.
func TestAKeptBoxSettlesAsAFailure(t *testing.T) {
	runtime := &failingApplyProvider{}
	reconciler, _, id := failingApplyPool(t, runtime)
	result, err := reconciler.Reconcile(context.Background(), id)
	if err != nil || !errors.Is(result.Failure, sandbox.ErrPoolHostFilesystem) {
		t.Fatalf("reconcile = %+v, %v; want a settle whose failure is the kept box's", result, err)
	}
	runtime.applies = true
	if result, err = reconciler.Reconcile(context.Background(), id); err != nil || result.Failure != nil {
		t.Fatalf("reconcile = %+v, %v; want a clean settle once the apply succeeds", result, err)
	}
}

// failingApplyPool is a ready pool on runtime, whose reconciler is runtime's.
func failingApplyPool(t *testing.T, runtime *failingApplyProvider) (*PoolReconciler, func() *model.Pool, string) {
	t.Helper()
	appStore, _, id := brokenHostPool(t, &runtime.brokenHostProvider, time.Now(), nil)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)
	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	return reconciler, func() *model.Pool { return getBrokenHostPool(t, appStore) }, id
}

// An apply that keeps failing for a reason not the host's is counted on the
// pool from its first failure, and past the bound the pool is still active,
// with no reconcile failure recorded, and is never repaired over it: its
// reconcile did not fail, and it runs what it last provisioned. The first
// apply that succeeds clears the record (ADR 26-12-08-241 §§1–2).
func TestAKeptBoxIsCountedAndNeverFailsOrRepairsThePool(t *testing.T) {
	ctx := context.Background()
	defer func(bound time.Duration) { poolHostRepairAfter = bound }(poolHostRepairAfter)
	poolHostRepairAfter = time.Millisecond

	runtime := &failingApplyProvider{kept: errors.New("its moved bundles did not apply: provision the pool's box: pool-builder: restart.sh: exit status 1")}
	reconciler, get, id := failingApplyPool(t, runtime)
	for pass := range 3 {
		if _, err := reconciler.Reconcile(ctx, id); err != nil {
			t.Fatalf("reconcile %d: %v", pass, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	pool := get()
	failure := pool.ApplyFailure
	if failure == nil || failure.Failures != 3 || failure.HostSince != nil || !strings.Contains(failure.Reason, "restart.sh") {
		t.Fatalf("apply failure = %+v, want 3 failures, not the host's, with the reason", failure)
	}
	if pool.ErrorMessage != nil || pool.State != model.PoolStateActive || !pool.InService() {
		t.Fatalf("state %q, error %v; want active and in service, with no reconcile failure", pool.State, pool.ErrorMessage)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none: the failure is not the host's", runtime.repairs)
	}

	runtime.applies = true
	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile that applies: %v", err)
	}
	if pool = get(); pool.ApplyFailure != nil {
		t.Fatalf("apply failure %+v, want it cleared by an apply that succeeded", pool.ApplyFailure)
	}
}

// A run that failed otherwise for long, then fails on the host, has failed on
// the host only since then: it is not repaired until that has lasted past the
// bound, and a pass between that is not the host's starts the host's stretch
// again (ADR 26-12-08-241 §4).
func TestAHostFailureIsMeasuredFromWhenTheApplyBeganFailingOnTheHost(t *testing.T) {
	ctx := context.Background()
	defer func(bound time.Duration) { poolHostRepairAfter = bound }(poolHostRepairAfter)
	poolHostRepairAfter = 30 * time.Minute

	notHost := errors.New("its moved bundles did not apply: pool-builder: restart.sh: exit status 1")
	runtime := &failingApplyProvider{kept: notHost}
	reconciler, get, id := failingApplyPool(t, runtime)
	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// The run began an hour ago, failing otherwise.
	pool := get()
	pool.ApplyFailure.Since = pool.ApplyFailure.Since.Add(-time.Hour)
	if err := reconciler.store.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatalf("backdate the run: %v", err)
	}

	runtime.kept = nil // the host's read-only root, from now on
	for pass := range 2 {
		if _, err := reconciler.Reconcile(ctx, id); err != nil {
			t.Fatalf("reconcile on the host %d: %v", pass, err)
		}
	}
	pool = get()
	if pool.ApplyFailure.HostSince == nil || time.Since(*pool.ApplyFailure.HostSince) > time.Minute || time.Since(pool.ApplyFailure.Since) < time.Hour {
		t.Fatalf("apply failure = %+v, want the run an hour old, failing on the host only since now", pool.ApplyFailure)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none: the host's failure is younger than the bound", runtime.repairs)
	}

	runtime.kept = notHost
	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile not on the host: %v", err)
	}
	if pool = get(); pool.ApplyFailure.HostSince != nil {
		t.Fatalf("host since = %s, want none once a pass fails otherwise", pool.ApplyFailure.HostSince)
	}
}

// A host failure seen in an apply is repaired once past the bound, and the
// repair restarts the bound: a repair whose own provisioning fails leaves
// the record standing, with when it was repaired, and the next pass does
// not repair again inside the bound (ADR 26-12-08-241 §4).
func TestAHostFailureSeenInAnApplyIsRepairedOncePerBound(t *testing.T) {
	ctx := context.Background()
	defer func(bound time.Duration) { poolHostRepairAfter = bound }(poolHostRepairAfter)
	poolHostRepairAfter = time.Hour

	runtime := &failingApplyProvider{}
	runtime.repairErr = errReadOnlyRoot
	reconciler, get, id := failingApplyPool(t, runtime)
	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	pool := get()
	if failure, ok := pool.HostFailure(); !ok || !failure.Applied {
		t.Fatalf("host failure = %+v, %t; want the one the apply saw", failure, ok)
	}
	if len(runtime.repairs) != 0 {
		t.Fatalf("repairs = %q, want none inside the bound", runtime.repairs)
	}

	poolHostRepairAfter = 20 * time.Millisecond
	time.Sleep(30 * time.Millisecond)
	if _, err := reconciler.Reconcile(ctx, id); err == nil {
		t.Fatal("reconcile whose repair fails = nil, want its error")
	}
	if len(runtime.repairs) != 1 || !strings.Contains(runtime.repairs[0], "refused the pool's own files") {
		t.Fatalf("repairs = %q, want one, for the host's refusal", runtime.repairs)
	}
	pool = get()
	if pool.ApplyFailure == nil || pool.ApplyFailure.RepairedAt == nil || pool.ApplyFailure.Failures != 2 {
		t.Fatalf("apply failure = %+v, want it standing, counted, with its repair", pool.ApplyFailure)
	}

	// The run has failed on the host since long before the bound; only the
	// repair keeps the next one off.
	backdated := pool.ApplyFailure.HostSince.Add(-time.Hour)
	pool.ApplyFailure.HostSince = &backdated
	if err := reconciler.store.UpdatePoolWithGeneration(ctx, pool, pool.Generation); err != nil {
		t.Fatalf("backdate the run: %v", err)
	}
	poolHostRepairAfter = 30 * time.Minute
	if _, err := reconciler.Reconcile(ctx, id); err != nil {
		t.Fatalf("reconcile inside the repair's bound: %v", err)
	}
	if len(runtime.repairs) != 1 {
		t.Fatalf("repairs = %q, want still one: the repair restarted the bound", runtime.repairs)
	}
	poolHostRepairAfter = time.Millisecond
	_, _ = reconciler.Reconcile(ctx, id)
	if len(runtime.repairs) != 2 {
		t.Fatalf("repairs = %q, want a second one bound after the first", runtime.repairs)
	}
}
