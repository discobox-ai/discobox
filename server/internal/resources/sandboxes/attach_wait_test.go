package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// provisioningProvider answers acquires the way the pool-backed provider does
// for a sandbox that has not been dispatched yet: ErrNotFound until the runtime
// state names a pool, a lease once it does.
//
// hostDown stands in for the driver seeing the pool host itself still coming
// up while the pool row reads ready.
type provisioningProvider struct {
	recordingProvider
	ready    atomic.Bool
	hostDown atomic.Bool
	// unreached has the acquire wait, as for a pool whose host is being
	// replaced, until its context ends.
	unreached atomic.Bool
	// refused, when set, runs each time the acquire answers "not yet".
	refused func()
	// agent, when set, is the pool agent's address that clients lead to. scopes
	// and use are what the last one was asked for with.
	agent  string
	scopes []string
	use    sandbox.Use
}

func (p *provisioningProvider) AcquireHTTPClient(ctx context.Context, _ sandbox.SandboxRef, _ []byte, scopes []string, use sandbox.Use, _ execcaller.Caller) (*transport.HTTPClientLease, error) {
	if !p.ready.Load() {
		if p.refused != nil {
			p.refused()
		}
		return nil, sandbox.ErrNotFound
	}
	if p.unreached.Load() {
		<-ctx.Done()
		return nil, fmt.Errorf("wait for the pool: %w", ctx.Err())
	}
	if p.hostDown.Load() {
		return nil, fmt.Errorf(`pool "pool-1": %w: container abc health check is starting`, sandbox.ErrPoolNotReachable)
	}
	if p.agent != "" {
		p.scopes, p.use = scopes, use
		return transport.NewHTTPClientLeaseWithBaseURLAndAuth(http.DefaultClient, p.agent, "pool-token", func() {}), nil
	}
	return transport.NewHTTPClientLease(http.DefaultClient, func() {}), nil
}

// attachWaitFixture is a sandbox on a ready pool whose provider is still
// provisioning it.
func attachWaitFixture(t *testing.T) (*Service, *provisioningProvider, *database.DB) {
	t.Helper()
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
	if err := db.Write.WithContext(ctx).Create(&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{
		ID: "prov-1", ProjectID: "project-1", Type: "test", Name: "test",
	}); err != nil {
		t.Fatalf("create provider instance: %v", err)
	}
	// The report comes from before any restart a test begins. Windows' clock
	// can return the same instant for both, which reads as a report from after
	// the restart, so it is backdated well inside the heartbeat timeout.
	reportedAt := time.Now().Add(-time.Second)
	pool := &model.Pool{
		StatusReportedAt: &reportedAt,
		ID:               "pool-1", ProjectID: "project-1", Ready: true,
		PoolManifest:      model.PoolManifest{Name: "pool-1", ProviderInstanceID: "prov-1"},
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.PoolStateActive},
	}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := appStore.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending},
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	provider := &provisioningProvider{}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("test", provider)
	manager.SetDefault("test")

	service := NewService(appStore, manager, "user-1", nil)
	return service, provider, db
}

// The launcher creates a sandbox and attaches to it immediately, which is the
// whole point of ADR 0039: the attach lands while the sandbox is still being
// provisioned and waits for it instead of being told "sandbox not found".
func TestAnActionWaitsForProvisioning(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxRead); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("acquire on a provisioning sandbox = %v, want %v", err, sandbox.ErrNotFound)
	}

	type result struct {
		lease *transport.HTTPClientLease
		err   error
	}
	done := make(chan result, 1)
	go func() {
		lease, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
		done <- result{lease: lease, err: err}
	}()

	select {
	case got := <-done:
		t.Fatalf("await returned before the sandbox was reachable: lease=%v err=%v", got.lease, got.err)
	case <-time.After(100 * time.Millisecond):
	}

	// Provisioning finishes, and the next pass sees it.
	provider.ready.Store(true)
	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("await after provisioning: %v", got.err)
		}
		if got.lease == nil {
			t.Fatal("await returned no lease")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await did not wake once the sandbox was reachable")
	}
}

// The pool row outlives the pool host. A container being replaced or restarted
// still reads ready until its agent is noticed gone, and the new one refuses
// traffic until its healthcheck passes. Only the driver sees that, and an
// attach landing then waits for the host rather than failing with "health check
// is starting".
func TestAnActionWaitsForAPoolHostComingUp(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	provider.hostDown.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}

	// A caller that cannot wait is told the same thing the pool row would
	// have told it: a conflict, not a server error.
	_, _, err = service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxRead)
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("acquire on a pool host coming up = %v, want %v", err, sandbox.ErrPoolNotReachable)
	}
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusConflict {
		t.Fatalf("acquire on a pool host coming up = %v, want a %d", err, http.StatusConflict)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("await returned while the pool host was still coming up: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	provider.hostDown.Store(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await once the pool host was up: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await did not wake once the pool host was up")
	}
}

// A server that has just started trusts no pool until it hears from it, so the
// judge's pool reads not ready for up to a heartbeat. The judge is reached by
// the server itself, and it waits out that window instead of refusing the
// credential it was asked about.
func TestAServerActionWaitsForAPoolHeartbeat(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}
	if err := service.store.BeginPoolHealthChecks(ctx); err != nil {
		t.Fatalf("begin pool health checks: %v", err)
	}

	_, _, err = service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxRead)
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("acquire before the first heartbeat = %v, want %v", err, sandbox.ErrPoolNotReachable)
	}

	done := make(chan error, 1)
	go func() {
		lease, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("start"))
		if lease != nil {
			lease.Release()
		}
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("await returned before the pool's first heartbeat: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if _, _, err := service.store.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1, 1, nil); err != nil {
		t.Fatalf("report pool status: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await once the pool reported in: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await did not wake once the pool reported in")
	}
}

// A caller's deadline ends the wait with the refusal that never cleared, the
// same answer the stall budget and the host ceiling give: "context deadline
// exceeded" would tell its caller nothing.
func TestAnActionAnswersADeadlineWithTheRefusal(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	ctx := context.Background()

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}
	if err := service.store.BeginPoolHealthChecks(ctx); err != nil {
		t.Fatalf("begin pool health checks: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 2*sandboxReachablePollInterval)
	defer cancel()
	_, _, err = service.AcquireSandboxHTTPClient(waitCtx, "project-1", "sb-1", nil, services.SandboxAction("start"))
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("await past its deadline = %v, want the pool's refusal (%v)", err, sandbox.ErrPoolNotReachable)
	}
	// An observe is refused at once, begun with the words clients wait out.
	_, _, err = service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxObserve)
	if !errors.Is(err, sandbox.ErrPoolNotReachable) || !strings.HasPrefix(err.Error(), poolNotReachableRefusal+": ") {
		t.Fatalf("observe refused with %v, want it begun with %q, which clients wait out", err, poolNotReachableRefusal)
	}

	// A cancel is the caller leaving, and is told so.
	cancelCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _, err = service.AcquireSandboxHTTPClient(cancelCtx, "project-1", "sb-1", nil, services.SandboxAction("start"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("await after a cancel = %v, want %v", err, context.Canceled)
	}
}

// The ceiling is the only thing that ends this wait. Every pass marks the pool
// for reconcile, every reconcile stamps the pool progress provisioningMark
// reads as movement, so a host that is never coming back renews the stall
// budget for as long as the pool keeps reconciling. What comes back is the
// host's own refusal, which names what never became true — not a deadline.
func TestAnActionGivesUpOnAPoolHostAtTheCeiling(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	provider.hostDown.Store(true)
	restore := sandboxPoolHostWaitCeiling
	sandboxPoolHostWaitCeiling = 50 * time.Millisecond
	t.Cleanup(func() { sandboxPoolHostWaitCeiling = restore })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}

	started := time.Now()
	_, _, err = service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("await at the ceiling = %v, want the host's own refusal (%v)", err, sandbox.ErrPoolNotReachable)
	}
	// An observe (a terminal wait) is refused at once. The pool reads ready,
	// so the words are all a client has to tell this refusal apart by: the
	// same as the gate's (ADR 26-12-02-200 §6).
	_, _, err = service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxObserve)
	if !errors.Is(err, sandbox.ErrPoolNotReachable) || !strings.HasPrefix(err.Error(), poolNotReachableRefusal+": ") {
		t.Fatalf("observe refused with %v, want it begun with %q, which clients wait out", err, poolNotReachableRefusal)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await at the ceiling = %v, want the refusal rather than the caller's deadline", err)
	}
	// The stall budget is two minutes and nothing here moves the mark, so a
	// wait that ran to any other bound would have outlived this.
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("await took %s, want the ceiling to end it", elapsed)
	}
}

// A push-delivered sandbox is reachable long before it is usable: it has a
// container — and so a runtime state naming its pool — from the moment it parks
// waiting for the client's push. Handing an attach through then would start it
// against an empty workspace, so the wait covers delivery too: `awaiting_source`
// while the push is outstanding, and an unobserved generation while the
// reconciler materializes what was pushed.
func TestAnActionWaitsForSourceDelivery(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	park := func(state string, generation, observed int64) {
		t.Helper()
		sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		sb.SetState(state)
		sb.Generation, sb.ObservedGeneration = generation, observed
		if err := service.store.UpdateSandbox(ctx, sb); err != nil {
			t.Fatalf("update sandbox: %v", err)
		}
	}

	// Parked for the push. The plain acquire is happy — that is the hazard.
	park(model.SandboxStateAwaitingSource, 1, 1)
	if _, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxRead); err != nil {
		t.Fatalf("acquire on a parked sandbox = %v, want success (this is what the wait exists to cover)", err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("await returned while the source was still outstanding: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// complete-source-push records the intent: the generation moves and the
	// reconciler has not acted on it yet.
	park(model.SandboxStateAwaitingSource, 2, 1)
	select {
	case err := <-done:
		t.Fatalf("await returned while the pushed source was still being materialized: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// The reconciler materializes the source and converges.
	park(model.SandboxStateReady, 2, 2)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await after the source landed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await did not wake once the sandbox was usable")
	}
}

// The stall budget only holds a wait open while something is actually moving,
// so the mark has to tell progress from liveness. Both rows it reads are
// rewritten on a timer by things that are neither — the pool agent's status
// heartbeat, and the complete state sync restamping every sandbox it hosts —
// and a mark that moved for those could never expire.
func TestProvisioningMarkIgnoresLiveness(t *testing.T) {
	service, _, _ := attachWaitFixture(t)
	ctx := context.Background()

	mark := func() provisioningMark {
		t.Helper()
		sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		return service.provisioningMark(ctx, sb)
	}
	base := mark()

	// The pool agent's status heartbeat: a whole-row save every 30 seconds,
	// reporting the same capacity and the same readiness as last time.
	if _, _, err := service.store.UpdatePoolStatus(ctx, "pool-1", platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 4, 1<<30, 1<<30, nil); err != nil {
		t.Fatalf("pool status: %v", err)
	}
	if got := mark(); got != base {
		t.Fatalf("a pool heartbeat moved the mark:\n got %+v\nwant %+v", got, base)
	}

	// The complete sync re-reports every sandbox on the pool on its interval,
	// restamping the report watermark whether or not the state moved.
	for seq := int64(1); seq <= 2; seq++ {
		if _, err := service.store.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
			PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(), Complete: true,
			Reports: []store.SandboxStateReport{{SandboxID: "sb-1", State: model.SandboxRuntimeStateStopped}},
		}); err != nil {
			t.Fatalf("state report: %v", err)
		}
	}
	stopped := mark()
	if stopped == base {
		t.Fatal("the runtime state moving did not move the mark")
	}
	// The second identical report is the restamp, and must not count.
	if _, err := service.store.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 3, ReportedAt: time.Now().UTC(), Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sb-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatalf("state report: %v", err)
	}
	if got := mark(); got != stopped {
		t.Fatalf("a repeated state report moved the mark:\n got %+v\nwant %+v", got, stopped)
	}
}

// What the mark does have to see is progress, wherever it happens: an image
// pulling into the sandbox, and the pool host itself coming up. The pool half
// matters most while a sandbox is waiting on a pool that is not ready, because
// then the sandbox row does not change at all.
func TestProvisioningMarkSeesProgress(t *testing.T) {
	service, _, _ := attachWaitFixture(t)
	ctx := context.Background()

	mark := func() provisioningMark {
		t.Helper()
		sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		return service.provisioningMark(ctx, sb)
	}

	previous := mark()
	for _, step := range []struct {
		name string
		do   func() error
	}{
		{"sandbox pull progress", func() error {
			return service.store.ApplySandboxProgressReports(ctx, "pool-1", time.Now().UTC(),
				[]store.SandboxProgressReport{{SandboxID: "sb-1", Progress: []byte(`{"phase":"pull"}`)}})
		}},
		{"pool provisioning progress", func() error {
			return service.store.RecordPoolProvisionProgress(ctx, "pool-1", []byte(`{"phase":"boot"}`), time.Now().UTC())
		}},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got := mark()
		if got == previous {
			t.Fatalf("%s did not move the mark: %+v", step.name, got)
		}
		previous = got
	}
}

// Another sandbox in the project is not this wait's business: the mark is built
// from this sandbox's own row and the pool hosting it, so a busy project cannot
// hold a stalled sandbox open.
func TestProvisioningMarkIgnoresOtherSandboxes(t *testing.T) {
	service, _, _ := attachWaitFixture(t)
	ctx := context.Background()

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	base := service.provisioningMark(ctx, sb)

	other := &model.Sandbox{
		ID: "sb-2", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-2",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStatePending},
	}
	if err := service.store.CreateSandbox(ctx, other); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	other.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, other); err != nil {
		t.Fatalf("update sandbox: %v", err)
	}
	if got := service.provisioningMark(ctx, sb); got != base {
		t.Fatalf("another sandbox moved the mark:\n got %+v\nwant %+v", got, base)
	}
}

// Waiting is for a sandbox that is on its way. A sandbox on its way out
// produces the same "not yet" refusal and never resolves, so it is answered
// rather than waited on — as is a failure that needs new intent, and an error
// that says something other than "not yet".
func TestSandboxCanBecomeReachableAnswersTerminalConditions(t *testing.T) {
	present := func(state string) *model.Sandbox {
		return &model.Sandbox{ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: state}}
	}
	if !sandboxCanBecomeReachable(sandbox.ErrNotFound, present(model.SandboxStatePending)) {
		t.Fatal("a pending sandbox is not waited for")
	}
	if !sandboxCanBecomeReachable(sandbox.ErrPoolNotReachable, present(model.SandboxStateReady)) {
		t.Fatal("a pool that is not up yet is not waited for")
	}
	if sandboxCanBecomeReachable(errors.New("provider is not configured"), present(model.SandboxStatePending)) {
		t.Fatal("an error that is not 'not yet' is waited on")
	}
	if sandboxCanBecomeReachable(sandbox.ErrNotFound, nil) {
		t.Fatal("a sandbox with no row is waited on")
	}
	for _, state := range []string{model.SandboxStateFailed, model.SandboxStateArchived, model.SandboxStateDeleted} {
		if sandboxCanBecomeReachable(sandbox.ErrNotFound, present(state)) {
			t.Fatalf("a %s sandbox is waited on", state)
		}
	}
	// A failure with new intent recorded is a retry in flight, not an answer.
	retrying := present(model.SandboxStateFailed)
	retrying.Generation = 2
	retrying.ObservedGeneration = 1
	if !sandboxCanBecomeReachable(ErrSandboxProvisioning, retrying) {
		t.Fatal("a failed sandbox being retried is answered rather than waited for")
	}
	archived := present(model.SandboxStateReady)
	archived.DesiredState = model.DesiredStateArchived
	if sandboxCanBecomeReachable(sandbox.ErrNotFound, archived) {
		t.Fatal("a sandbox being archived is waited on")
	}
}

// A client that goes away takes its wait with it, rather than holding a
// request open until the stall budget runs out.
func TestAnActionEndsWithItsCaller(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	ctx, cancel := context.WithCancel(context.Background())

	// The provider's first "not yet" says the call is in the wait.
	waiting := make(chan struct{})
	var once sync.Once
	provider.refused = func() { once.Do(func() { close(waiting) }) }

	done := make(chan error, 1)
	go func() {
		_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the action never reached the wait")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("await after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await outlived its caller")
	}
}

// A caller that leaves while the wait looks again at a sandbox the pool has
// not been given yet is told it left, not that the sandbox is missing: the
// read the cancel cut short says nothing about the sandbox.
func TestAnActionCancelledDuringItsRowReadEndsAsCancelled(t *testing.T) {
	service, provider, db := attachWaitFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The provider's "not yet" arms the cancel; it lands as the wait's next
	// read of the sandbox row starts, after the attempt has returned.
	var armed atomic.Bool
	provider.refused = func() { armed.Store(true) }
	if err := db.Write.Callback().Query().Before("gorm:query").Register("test:cancel_on_reread", func(tx *gorm.DB) {
		if tx.Statement.Table == "sandboxes" && armed.CompareAndSwap(true, false) {
			cancel()
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire canceled during the wait's row read = %v, want context.Canceled", err)
	}
}

func (*provisioningProvider) ExportTree(context.Context, sandbox.SandboxRef, sandbox.Delivery, []byte) (io.ReadCloser, error) {
	return nil, nil
}

func (*provisioningProvider) ImportTree(_ context.Context, _ sandbox.SandboxRef, poolID string, _ platform.Platform, _ io.Reader) (string, error) {
	return poolID, nil
}

func initialBootstrapFixture(t *testing.T) (*Service, *model.Pool) {
	t.Helper()
	service, _, _ := attachWaitFixture(t)
	ctx := context.Background()
	pool, err := service.store.GetPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	pool.ID = "initial-pool"
	pool.Name = "initial-pool"
	pool.Ready = false
	pool.State = model.PoolStatePending
	pool.Bootstrap = nil
	if err := service.store.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sb.PoolID = pool.ID
	sb.Pool = nil
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	return service, pool
}

func TestActionBootstrapApplyOutlastsRecoveryCeiling(t *testing.T) {
	service, pool := initialBootstrapFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b := pool.BootstrapFacts()
	if _, err := service.store.RecordPoolBootstrap(ctx, pool.ID, b.Attempt, pool.Generation, model.BootstrapEvidence{Operation: "provision_pool_box", Bounded: true}); err != nil {
		t.Fatal(err)
	}
	old := sandboxPoolHostWaitCeiling
	sandboxPoolHostWaitCeiling = 10 * time.Millisecond
	t.Cleanup(func() { sandboxPoolHostWaitCeiling = old })
	started := time.Now()
	calls := 0
	_, err := service.awaitUsable(ctx, "project-1", "sb-1", services.SandboxAction("exec attach"), waitFromTheStart, func(ctx context.Context, _ *useWaitBudget) (*model.Sandbox, error) {
		calls++
		sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			return nil, err
		}
		if calls < 2 {
			return sb, sandbox.ErrPoolNotReachable
		}
		return sb, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) <= sandboxPoolHostWaitCeiling {
		t.Fatal("did not exercise recovery ceiling")
	}
}

func TestActionGetsTerminalBootstrapFailureBeforeSandboxSettles(t *testing.T) {
	service, pool := initialBootstrapFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b := pool.BootstrapFacts()
	if _, err := service.store.RecordPoolBootstrap(ctx, pool.ID, b.Attempt, pool.Generation, model.BootstrapEvidence{Operation: "apply", Failure: "apt exited with status 100"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if err == nil || !strings.Contains(err.Error(), "apt exited with status 100") {
		t.Fatalf("terminal failure: %v", err)
	}
}

func TestActionFollowsBootstrapWorkAndResetsReadinessAfterRegistration(t *testing.T) {
	service, pool := initialBootstrapFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Now()
	oldNow, oldPoll := sandboxWaitNow, sandboxReachablePollInterval
	sandboxWaitNow = func() time.Time { return now }
	sandboxReachablePollInterval = 0
	t.Cleanup(func() { sandboxWaitNow = oldNow; sandboxReachablePollInterval = oldPoll })
	facts := pool.BootstrapFacts()
	calls := 0
	_, err := service.awaitUsable(ctx, "project-1", "sb-1", services.SandboxAction("exec attach"), waitFromTheStart, func(ctx context.Context, _ *useWaitBudget) (*model.Sandbox, error) {
		calls++
		sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			return nil, err
		}
		updates := map[string]any{}
		switch {
		case calls <= 7:
			facts.Accept(model.BootstrapEvidence{Operation: "transfer", Bytes: int64(calls)}, now)
		case calls == 8:
			facts.Accept(model.BootstrapEvidence{Operation: "apply", Bounded: true}, now)
		case calls == 14:
			facts.Accept(model.BootstrapEvidence{Operation: "apply", Complete: true, Registration: true}, now)
		case calls == 15:
			updates["registered_at"] = now
		case calls == 17:
			return sb, nil
		}
		data, marshalErr := json.Marshal(facts)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		updates["bootstrap"] = model.RawJSON(data)
		if err := service.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
			return tx.Model(&model.Pool{}).Where("id = ?", pool.ID).Updates(updates).Error
		}); err != nil {
			return nil, err
		}
		now = now.Add(time.Minute)
		return sb, sandbox.ErrPoolNotReachable
	})
	if err != nil {
		t.Fatalf("after %d simulated minutes: %v", calls, err)
	}
}
