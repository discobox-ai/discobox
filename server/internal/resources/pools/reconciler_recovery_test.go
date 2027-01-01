package pools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/platform"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport"
	"gorm.io/gorm"
)

// TestReconcileClearsARecordedFailureOnSuccess pins the half of the pool's
// status the reconciler owns. ErrorMessage used to be a one-way latch: a
// successful reconcile re-read the row, saw the error from the attempt it had
// just superseded, and returned before reaching the clear. The pool then
// reported a failure forever — indefinitely, and with text describing a
// condition that no longer existed.
func TestReconcileClearsARecordedFailureOnSuccess(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", stubPoolProvider{})

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC()
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true,
		Schedulable:  true,
		RegisteredAt: &registeredAt,
		LastSeenAt:   &registeredAt,
	}
	// A previous proxied revision must not certify the replacement direct route.
	pool.OutboundAppliedRevision = "old-proxied-revision"
	pool.OutboundProbes = []byte(`{"server":{"http":{"state":"reachable","httpStatus":299},"https":{"state":"reachable","httpStatus":299}}}`)
	pool.DesiredState = model.DesiredStatePresent
	// The state an earlier failure left behind: offline with the reason
	// recorded against its generation (the shape a stale-heartbeat verdict
	// writes, and what pre-liveness-semantics failures wrote).
	pool.RecordFailure(model.PoolStateOffline, "runtime did not converge", "")
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	var observations map[string]pooloutbound.Probes
	if err := json.Unmarshal(updated.OutboundProbes, &observations); err != nil {
		t.Fatal(err)
	}
	if observations["server"].HTTP.HTTPStatus == 299 || observations["server"].HTTPS.HTTPStatus == 299 {
		t.Fatal("replacement direct route retained the previous proxy observations")
	}

	if updated.ErrorMessage != nil {
		t.Fatalf("error message = %q, want none: the reconcile that just succeeded disproves it", *updated.ErrorMessage)
	}
	if updated.State != model.PoolStateActive {
		t.Fatalf("state = %q, want %q", updated.State, model.PoolStateActive)
	}
	if !updated.Converged() {
		t.Fatalf("generations = %d/%d, want converged", updated.ObservedGeneration, updated.Generation)
	}
}

// TestReconcilePromotesAPoolThatRegisteredAfterConverging pins the derivation
// that replaced carrying State forward. The create reconcile converges the
// generation while the pool is still `registering`, so by the time the agent
// calls home the pool is already "successful" and every later pass is a drift
// re-check. A re-check that preserved the recorded state would leave a
// registered, heartbeating pool reading `registering` forever — the promotion
// only used to happen because registration wrote `active` itself, which is the
// API layer writing the reconciler's fields.
func TestReconcilePromotesAPoolThatRegisteredAfterConverging(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", stubPoolProvider{})

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC()
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		RegisteredAt: &registeredAt,
		LastSeenAt:   &registeredAt,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.SetState(model.PoolStateRegistering)
	// Converged with no error: the runtime came up and this generation is done.
	pool.ObservedGeneration = pool.Generation
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if updated.State != model.PoolStateActive {
		t.Fatalf("state = %q, want %q: the agent has registered", updated.State, model.PoolStateActive)
	}
}

// TestFailedReconcileKeepsALiveCreatedPoolActive pins the offline/degraded
// split: a created pool whose agent is heartbeating stays `active` when a
// reconcile fails — the failure lands as ErrorMessage, and the agent-owned
// health flags are left alone. Spelling every failed convergence as `offline`
// is what made a live, serving pool read as unreachable (and blocked traffic
// onto its sandboxes) over an image-sync error that only affects future
// creates.
func TestFailedReconcileKeepsALiveCreatedPoolActive(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", failingPoolProvider{stubPoolProvider{}})

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	now := time.Now().UTC()
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true,
		Schedulable:  true,
		RegisteredAt: &now,
		LastSeenAt:   &now,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.SetState(model.PoolStateActive)
	pool.ObservedGeneration = pool.Generation
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err == nil {
		t.Fatal("reconcile succeeded, want the provider's failure")
	}

	updated, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if updated.State != model.PoolStateActive {
		t.Fatalf("state = %q, want %q: a heartbeating pool with a failing reconcile is degraded, not offline", updated.State, model.PoolStateActive)
	}
	if updated.ErrorMessage == nil || *updated.ErrorMessage != "runtime did not converge" {
		t.Fatalf("error message = %v, want the reconcile failure recorded", updated.ErrorMessage)
	}
	if !updated.Ready || !updated.Schedulable {
		t.Fatalf("ready=%t schedulable=%t, want the agent's flags left alone", updated.Ready, updated.Schedulable)
	}
	if !updated.Converged() {
		t.Fatalf("generations = %d/%d, want the failure attributed to the attempted generation", updated.ObservedGeneration, updated.Generation)
	}
}

// TestStaleHeartbeatReadsOffline pins what `offline` now means (ADR 0017 §4):
// the agent stopped answering. The runtime converges fine — the container is
// there — but the last heartbeat is past the timeout, so the reconciler's
// verdict is offline, with a freshly derived message. A resumed heartbeat plus
// the reconcile it triggers reads the pool back to active.
func TestStaleHeartbeatReadsOffline(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", stubPoolProvider{})

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC().Add(-time.Hour)
	stale := time.Now().UTC().Add(-2 * poolHeartbeatTimeout)
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true,
		Schedulable:  true,
		RegisteredAt: &registeredAt,
		LastSeenAt:   &stale,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.SetState(model.PoolStateActive)
	pool.ObservedGeneration = pool.Generation
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if updated.State != model.PoolStateOffline {
		t.Fatalf("state = %q, want %q: the agent has not heartbeated within the timeout", updated.State, model.PoolStateOffline)
	}
	if updated.ErrorMessage == nil || !strings.Contains(*updated.ErrorMessage, "has not reported") {
		t.Fatalf("error message = %v, want the staleness cause", updated.ErrorMessage)
	}

	// The agent comes back: a heartbeat refreshes LastSeenAt, and the
	// reconcile it triggers proves recovery.
	if _, _, err := appStore.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 1, 1<<30, 1<<30, nil); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile after recovery: %v", err)
	}
	recovered, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if recovered.State != model.PoolStateActive {
		t.Fatalf("state = %q, want %q after the agent resumed heartbeating", recovered.State, model.PoolStateActive)
	}
	if recovered.ErrorMessage != nil {
		t.Fatalf("error message = %q, want none after recovery", *recovered.ErrorMessage)
	}
}

// failingPoolProvider converges nothing: every pool reconcile fails the same
// way, standing in for a runtime step that keeps losing (an unpullable image,
// an unreachable daemon).
type failingPoolProvider struct{ stubPoolProvider }

func (failingPoolProvider) ReconcilePool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, func(context.Context) error) error {
	return errors.New("runtime did not converge")
}

func newPoolReconcilerTestStore(t *testing.T) (*store.Store, *gorm.DB) {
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
	if err := db.Write.WithContext(ctx).Create(&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	return store.New(db.Write, db.Read), db.Write
}

// stubPoolProvider is a provider whose pool runtime always converges. Only the
// PoolRuntime half is exercised; the sandbox surface is present
// because the reconciler resolves providers through sandbox.Provider.
// A pool container whose healthcheck has not passed yet is a host on its way
// up, not a broken one, and the reconcile reports it as such rather than
// failing. A failed reconcile of a pool with sandboxes assigned repairs it —
// removing and recreating the container, restarting the very healthcheck
// something is waiting on (ADR 0039 tier 1) — and a pool container restarts
// for ordinary reasons: a Docker restart, a development image rebuild.
func TestReconcileRequeuesAPoolHostThatIsStillComingUp(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	runtime := &hostComingUpProvider{}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC()
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true,
		Schedulable:  true,
		RegisteredAt: &registeredAt,
		LastSeenAt:   &registeredAt,
	}
	pool.DesiredState = model.DesiredStatePresent
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	// The case that matters: a sandbox is assigned, so a failed reconcile is
	// the path that repairs the host rather than recording the failure.
	if err := appStore.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady},
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if assigned, err := appStore.CountSandboxesForPool(ctx, "project-1", "pool-1"); err != nil || assigned == 0 {
		t.Fatalf("assigned sandboxes = %d (err %v), want at least one or this test proves nothing", assigned, err)
	}

	before, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	result, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if result.RequeueAt.IsZero() {
		t.Fatal("a host that is still coming up did not ask to be looked at again")
	}
	if runtime.repairs != 0 {
		t.Fatalf("repairs = %d, want none: a repair restarts the healthcheck being waited on", runtime.repairs)
	}
	updated, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if updated.ErrorMessage != nil {
		t.Fatalf("error message = %q, want none: a host coming up is not a failure", *updated.ErrorMessage)
	}
	// Settles nothing: the pass that found a host coming up leaves the row as
	// it was and asks again, rather than advancing this generation over a
	// runtime it never reached.
	if updated.State != before.State {
		t.Fatalf("state = %q, want %q unchanged", updated.State, before.State)
	}
	if updated.ObservedGeneration != before.ObservedGeneration {
		t.Fatalf("observed generation = %d, want %d unchanged", updated.ObservedGeneration, before.ObservedGeneration)
	}
}

// hostComingUpProvider is a pool runtime whose host is up but not yet taking
// traffic — the verdict dockerworker.PoolAgentUnreachable returns for a
// container whose healthcheck has not passed.
type hostComingUpProvider struct {
	stubPoolProvider
	repairs int
}

func (p *hostComingUpProvider) ReconcilePool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, func(context.Context) error) error {
	return fmt.Errorf("%w: container abc health check is starting", sandbox.ErrPoolNotReachable)
}

func (p *hostComingUpProvider) RepairPool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, string, func(context.Context) error, sandbox.HostStopped) error {
	p.repairs++
	return nil
}

type stubPoolProvider struct{}

func (stubPoolProvider) ReconcilePool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, func(context.Context) error) error {
	return nil
}

func (stubPoolProvider) RepairPool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, string, func(context.Context) error, sandbox.HostStopped) error {
	return nil
}

func (stubPoolProvider) RemovePool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool) error {
	return nil
}

func (stubPoolProvider) ListSOCKSAudit(context.Context, *model.Pool, sandbox.SOCKSAuditFilter) ([]sandbox.SOCKSAuditEvent, error) {
	return nil, nil
}

func (stubPoolProvider) ListDNSAudit(context.Context, *model.Pool, sandbox.DNSAuditFilter) ([]sandbox.DNSAuditQuery, error) {
	return nil, nil
}

func (stubPoolProvider) ListHTTPAudit(context.Context, *model.Pool, sandbox.HTTPAuditQuery) ([]sandbox.HTTPAuditExchange, error) {
	return nil, nil
}

func (stubPoolProvider) OpenPprof(context.Context, *model.Pool, string, string, int) (*sandbox.PoolProfile, error) {
	return nil, sandbox.ErrNotFound
}

func (stubPoolProvider) OpenHTTPAuditArtifact(context.Context, *model.Pool, string, auditid.ExchangeID, string) (*sandbox.HTTPAuditArtifact, error) {
	return nil, sandbox.ErrNotFound
}

func (stubPoolProvider) GetHTTPAudit(context.Context, *model.Pool, string, auditid.ExchangeID) (*sandbox.HTTPAuditExchangeDetail, error) {
	return nil, sandbox.ErrNotFound
}

func (stubPoolProvider) ClearCache(context.Context, *model.Pool) ([]string, error) {
	return nil, nil
}

func (stubPoolProvider) OpenSnapshotBuildLogs(context.Context, *model.Pool, string, sandbox.SnapshotBuildLogOptions) (io.ReadCloser, error) {
	return nil, sandbox.ErrNotFound
}

func (stubPoolProvider) DialSnapshotBuildExec(context.Context, *model.Pool, string, sandbox.ConsoleOptions) (net.Conn, error) {
	return nil, sandbox.ErrNotFound
}

func (stubPoolProvider) PoolSnapshots(context.Context, *model.Pool) (*poolapimodel.PoolSnapshots, error) {
	return nil, sandbox.ErrPoolAgentUnsupported
}

func (stubPoolProvider) PoolProcesses(context.Context, *model.Pool) (*poolapimodel.PoolProcesses, error) {
	return nil, sandbox.ErrPoolAgentUnsupported
}

func (stubPoolProvider) OpenConsole(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.ConsoleOptions) (sandbox.Stream, error) {
	return nil, errors.New("no console in unit tests")
}

func (stubPoolProvider) OpenLogs(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	return nil, errors.New("no host log in unit tests")
}

func (stubPoolProvider) BuildGuestImage(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error) {
	return nil, sandbox.ErrGuestImageBuildUnsupported
}

func (stubPoolProvider) ResolveDriverKey(context.Context, *model.SandboxProviderInstance, *model.Pool, string, string) (string, error) {
	return "", sandbox.ErrDriverKeyRefused
}

func (stubPoolProvider) Initialize(context.Context, *model.SandboxProviderInstance) error { return nil }
func (stubPoolProvider) Close() error                                                     { return nil }
func (stubPoolProvider) Definition() sandbox.ProviderDefinition {
	return sandbox.ProviderDefinition{Name: "Stub"}
}
func (stubPoolProvider) Check(context.Context) error { return nil }

func (stubPoolProvider) Status() sandbox.ProviderStatus {
	return sandbox.ProviderStatus{Available: true}
}
func (stubPoolProvider) Reconcile(context.Context) error                  { return nil }
func (stubPoolProvider) RemoveProject(context.Context, string) error      { return nil }
func (stubPoolProvider) List(context.Context) ([]*sandbox.Sandbox, error) { return nil, nil }

func (stubPoolProvider) Create(context.Context, sandbox.SandboxRef, []byte, sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	return nil, nil, nil
}

func (stubPoolProvider) Update(context.Context, sandbox.SandboxRef, []byte, sandbox.UpdateOptions) (*sandbox.Sandbox, []byte, error) {
	return nil, nil, nil
}

func (stubPoolProvider) Start(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}

func (stubPoolProvider) Stop(context.Context, sandbox.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}

func (stubPoolProvider) PowerDown(_ context.Context, _ sandbox.SandboxRef, state []byte, _ sandbox.PowerDownReason) (sandbox.Wake, []byte, error) {
	return sandbox.Wake{}, state, nil
}

func (stubPoolProvider) Suspend(_ context.Context, _ sandbox.SandboxRef, state []byte) ([]byte, error) {
	return state, nil
}

func (stubPoolProvider) Restart(context.Context, sandbox.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}

func (stubPoolProvider) Archive(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}

func (stubPoolProvider) Remove(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}

func (stubPoolProvider) Get(context.Context, sandbox.SandboxRef, []byte) (*sandbox.Sandbox, error) {
	return nil, nil
}

func (stubPoolProvider) EnsureRunning(context.Context, sandbox.SandboxRef, []byte) error {
	return nil
}

func (stubPoolProvider) AcquireHTTPClient(context.Context, sandbox.SandboxRef, []byte, []string, sandbox.Use, execcaller.Caller) (*transport.HTTPClientLease, error) {
	return nil, nil
}

func (stubPoolProvider) ExportTree(context.Context, sandbox.SandboxRef, sandbox.Delivery, []byte) (io.ReadCloser, error) {
	return nil, nil
}

func (stubPoolProvider) ImportTree(_ context.Context, _ sandbox.SandboxRef, poolID string, _ platform.Platform, _ io.Reader) (string, error) {
	return poolID, nil
}

type startingPoolProvider struct {
	stubPoolProvider
	observe func(context.Context, sandbox.PoolManager, *model.Pool, func(context.Context) error) error
}

func (p startingPoolProvider) ReconcilePool(ctx context.Context, manager sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, pool *model.Pool, begin func(context.Context) error) error {
	return p.observe(ctx, manager, pool, begin)
}

func TestReplacementClosesPlacementBeforePreload(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "startup", Name: "startup"}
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
	pool.SetState(model.PoolStateActive)
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	sb := &model.Sandbox{ProjectID: pool.ProjectID, PoolID: pool.ID, Platform: platform.Pool()}
	manager.RegisterProvider("startup", startingPoolProvider{observe: func(ctx context.Context, _ sandbox.PoolManager, _ *model.Pool, begin func(context.Context) error) error {
		if _, err := appStore.SchedulablePoolForSandbox(ctx, sb); err != nil {
			t.Fatalf("live pool initially unavailable: %v", err)
		}
		if err := begin(ctx); err != nil {
			return err
		}
		// An old ready heartbeat can arrive while the image load is in flight.
		if _, _, err := appStore.UpdatePoolStatus(ctx, pool.ID, platform.Pool(), platform.OCI, store.AgentDeclarations{}, true, true, nil, false, 0, 0, 0, nil); err != nil {
			return err
		}
		if _, err := appStore.SchedulablePoolForSandbox(ctx, sb); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("preloading pool admitted work: %v", err)
		}
		return nil
	}})
	r := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := r.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := appStore.SchedulablePoolForSandbox(ctx, sb); err != nil {
		t.Fatalf("completed startup still gated: %v", err)
	}
}

func TestStartupReconcileDoesNotRenewPreviousOfflineFailure(t *testing.T) {
	ctx := context.Background()
	st, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(st)
	manager.RegisterProvider("stub", stubPoolProvider{})
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := st.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", Ready: true, Schedulable: true,
		RegisteredAt: &old, LastSeenAt: &old, StatusReportedAt: &old, ReconciledAt: &old,
		PoolManifest:      model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent}}
	pool.RecordFailure(model.PoolStateOffline, "pool agent has not reported", "")
	if err := st.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginPoolHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	rec := NewPoolReconciler(st, manager, NewControlPlane(st, manager, nil), nil)
	if _, err := rec.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetPoolByID(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ErrorMessage != nil || updated.Health(time.Now()) != model.PoolHealthUnknown {
		t.Fatalf("startup renewed the old offline failure: %+v", updated)
	}
	if updated.ReconciledAt == nil || updated.ReconciledAt.Before(*updated.HealthCheckStartedAt) {
		t.Fatal("runtime result lacks a current observation timestamp")
	}
	// An actual provider failure on this run must still end the wait promptly.
	manager.RegisterProvider("stub", failingPoolProvider{stubPoolProvider{}})
	if _, err := rec.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err == nil {
		t.Fatal("expected runtime failure")
	}
	updated, err = st.GetPoolByID(ctx, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ErrorMessage == nil || updated.ReconciledAt == nil || updated.ReconciledAt.Before(*updated.HealthCheckStartedAt) {
		t.Fatal("current runtime failure was not timestamped")
	}
}

// A pool reconcile that loses its generation guard to newer intent settles
// cleanly: the newer intent's mark re-runs the pool, and returning the
// superseded error instead makes the engine record it as a failure and back
// the newer run off (reconcile DESIGN.md, "Completion, failure, re-marks").
func TestSupersededPoolReconcileSettlesCleanly(t *testing.T) {
	ctx := context.Background()
	appStore, db := newPoolReconcilerTestStore(t)
	runtime := &supersedingPoolProvider{db: db}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
	}
	pool.DesiredState = model.DesiredStatePresent
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	result, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID))
	if !runtime.superseded {
		t.Fatal("the runtime call never wrote newer intent; this test proves nothing")
	}
	if err != nil {
		t.Fatalf("reconcile error = %v, want nil: a superseded reconcile is not a failure", err)
	}
	if !result.RequeueAt.IsZero() {
		t.Fatalf("requeue at %v, want none: the newer intent's mark re-runs the pool", result.RequeueAt)
	}
}

// supersedingPoolProvider converges, but while it does a spec change lands on
// the pool — the newer intent a slow EnsurePool/RepairPool races with.
type supersedingPoolProvider struct {
	stubPoolProvider
	db         *gorm.DB
	superseded bool
}

func (p *supersedingPoolProvider) ReconcilePool(ctx context.Context, _ sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, pool *model.Pool, _ func(context.Context) error) error {
	if err := p.db.WithContext(ctx).Model(&model.Pool{}).Where("id = ?", pool.ID).
		Update("generation", gorm.Expr("generation + 1")).Error; err != nil {
		return err
	}
	p.superseded = true
	return nil
}

// Newer intent most often lands while the provider is busy in EnsurePool, and
// surfaces through begin's guarded write. On a pool with assigned sandboxes a
// failed ReconcilePool is repaired, and repairing for intent that no longer
// stands would replace a live host to no purpose.
func TestPoolSupersededInsideReconcilePoolIsNotRepaired(t *testing.T) {
	ctx := context.Background()
	appStore, db := newPoolReconcilerTestStore(t)
	runtime := &supersededAtBeginProvider{db: db}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)

	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	registeredAt := time.Now().UTC()
	pool := &model.Pool{
		ID:           "pool-1",
		ProjectID:    "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true,
		Schedulable:  true,
		RegisteredAt: &registeredAt,
		LastSeenAt:   &registeredAt,
	}
	pool.DesiredState = model.DesiredStatePresent
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := appStore.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady},
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	result, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID))
	if !runtime.superseded {
		t.Fatal("begin never lost to newer intent; this test proves nothing")
	}
	if err != nil {
		t.Fatalf("reconcile error = %v, want nil: a superseded reconcile is not a failure", err)
	}
	if !result.RequeueAt.IsZero() {
		t.Fatalf("requeue at %v, want none: the newer intent's mark re-runs the pool", result.RequeueAt)
	}
	if runtime.repairs != 0 {
		t.Fatalf("repairs = %d, want none: the intent that failed no longer stands", runtime.repairs)
	}
}

// supersededAtBeginProvider writes newer intent while EnsurePool is busy, then
// calls begin as a replacement would, and returns its error as providers do.
type supersededAtBeginProvider struct {
	stubPoolProvider
	db         *gorm.DB
	superseded bool
	repairs    int
}

func (p *supersededAtBeginProvider) ReconcilePool(ctx context.Context, _ sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, pool *model.Pool, begin func(context.Context) error) error {
	if err := p.db.WithContext(ctx).Model(&model.Pool{}).Where("id = ?", pool.ID).
		Update("generation", gorm.Expr("generation + 1")).Error; err != nil {
		return err
	}
	err := begin(ctx)
	p.superseded = errors.Is(err, reconcile.ErrSuperseded)
	return err
}

func (p *supersededAtBeginProvider) RepairPool(context.Context, sandbox.PoolManager, *model.Project, *model.SandboxProviderInstance, *model.Pool, string, func(context.Context) error, sandbox.HostStopped) error {
	p.repairs++
	return nil
}

func (stubPoolProvider) PullSource(context.Context, sandbox.SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error) {
	panic("unexpected source pull")
}

func (stubPoolProvider) RefreshSource(context.Context, sandbox.SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	panic("unexpected source refresh")
}

// credentialPoolProvider converges a pool whose host it gives a credential of
// its own, as the vm provider places a provisioning key.
type credentialPoolProvider struct {
	stubPoolProvider
	credential *model.PoolHostCredential
}

func (p *credentialPoolProvider) ReconcilePool(_ context.Context, _ sandbox.PoolManager, _ *model.Project, _ *model.SandboxProviderInstance, pool *model.Pool, _ func(context.Context) error) error {
	pool.RuntimeState = []byte(`{"instance":"machine-1"}`)
	pool.HostCredential = p.credential
	return nil
}

// What a provider writes of a pool's host — its runtime state and the
// credential the host holds — is what a successful reconcile persists, and a
// provider that takes the credential back clears it.
func TestReconcilePersistsTheHostCredential(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	runtime := &credentialPoolProvider{credential: &model.PoolHostCredential{Key: model.PoolHostKeyIssued, Scope: "org", KeyID: "key-1", ExpiresAt: &expires, MachineToken: true}}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", runtime)
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	pool := &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID}}
	pool.DesiredState = model.DesiredStatePresent
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), nil)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, err := appStore.GetPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HostCredential == nil || *got.HostCredential.ExpiresAt != expires || got.HostCredential.KeyID != "key-1" || !got.HostCredential.MachineToken {
		t.Fatalf("host credential = %+v, want the provider's", got.HostCredential)
	}

	runtime.credential = nil
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got, _ = appStore.GetPool(ctx, pool.ProjectID, pool.ID); got.HostCredential != nil {
		t.Fatalf("host credential = %+v, want it cleared", got.HostCredential)
	}
}

func (stubPoolProvider) CheckCreateCompatibility(context.Context, sandbox.SandboxRef) error {
	return nil
}

// A pool back from `offline` is made `active` by its reconcile, after the
// report that earned it, so no report sees it turn able to take its
// sandboxes' due wakes: the reconcile hands the sandbox service the pool as it
// found it and as it leaves it, in the transaction that writes it (ADR
// 26-11-15-829 §2).
func TestReconcileHandsOnAPoolItBringsBackForDueWakes(t *testing.T) {
	ctx := context.Background()
	appStore, _ := newPoolReconcilerTestStore(t)
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("stub", stubPoolProvider{})
	provider := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "stub", Name: "stub"}
	if err := appStore.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	reportedAt := time.Now().UTC()
	pool := &model.Pool{
		ID: "pool-1", ProjectID: "project-1",
		PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: provider.ID},
		Ready:        true, Schedulable: true,
		RegisteredAt: &reportedAt, LastSeenAt: &reportedAt, StatusReportedAt: &reportedAt,
	}
	pool.DesiredState = model.DesiredStatePresent
	pool.RecordFailure(model.PoolStateOffline, "pool agent has not reported", "")
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	recorded := &recordedDelivery{}
	reconciler := NewPoolReconciler(appStore, manager, NewControlPlane(appStore, manager, nil), recorded)
	if _, err := reconciler.Reconcile(ctx, PoolDirtyID(pool.ProjectID, pool.ID)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	want := "project-1/pool-1 offline,ready=true -> active,ready=true"
	if len(recorded.wakes) != 1 || recorded.wakes[0] != want {
		t.Fatalf("handed %v, want %q", recorded.wakes, want)
	}
}
