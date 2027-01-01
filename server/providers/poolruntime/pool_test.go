package poolruntime

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pool-agent/createprotocol"

	"github.com/discobox-ai/discobox/pkg/imagecache"
	sandboxruntime "github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// fakePoolManager implements sandbox.PoolManager over a single in-memory pool.
type fakePoolManager struct {
	pool                    *model.Pool
	schedulable             bool
	enrolledKeys            []string
	agentTokenClaims        []poolagentauth.TokenClaims
	sandboxAgentTokenClaims []poolagentauth.TokenClaims
	scheduledReconciles     int
	scheduledPoolID         string
	scheduledRepairs        []string
	// schedulableOnCheck makes the pool schedulable from that call to
	// SchedulablePoolForSandbox on. It does not depend on a reconcile, so a
	// create that schedules none fails the test's assertion instead of hanging.
	schedulableOnCheck int
	schedulableChecks  int
	// issuerKey is what AgentIssuerKey answers: the server's key a
	// control-plane channel's TLS presents.
	issuerKey ed25519.PrivateKey

	mu       sync.Mutex
	progress []poolProgressReport
}

func (m *fakePoolManager) GetPool(context.Context, string, string) (*model.Pool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pool == nil {
		return nil, apperrors.ErrNotFound
	}
	// A copy, because a caller reading fields off it races the test goroutine
	// that is standing in for a driver reporting progress.
	snapshot := *m.pool
	return &snapshot, nil
}

func (m *fakePoolManager) ListPoolsForProviderInstance(context.Context, string, string) ([]model.Pool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pool == nil {
		return nil, nil
	}
	return []model.Pool{*m.pool}, nil
}

func (m *fakePoolManager) ListPools(context.Context, string) ([]model.Pool, error) {
	if m.pool == nil {
		return nil, nil
	}
	return []model.Pool{*m.pool}, nil
}

func (m *fakePoolManager) SchedulablePoolForSandbox(context.Context, *model.Sandbox) (*model.Pool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.schedulableChecks++
	if m.schedulableOnCheck > 0 && m.schedulableChecks >= m.schedulableOnCheck {
		m.schedulable = true
	}
	if m.pool == nil || !m.schedulable {
		return nil, apperrors.ErrNotFound
	}
	snapshot := *m.pool
	return &snapshot, nil
}

func (m *fakePoolManager) GetProject(context.Context, string) (*model.Project, error) {
	return &model.Project{ID: "project-1"}, nil
}

func (m *fakePoolManager) GetSandboxProviderInstance(context.Context, string, string) (*model.SandboxProviderInstance, error) {
	return &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}, nil
}

func (m *fakePoolManager) CountSandboxesForPool(context.Context, string, string) (int64, error) {
	return 0, nil
}

func (m *fakePoolManager) RecordPoolHost(context.Context, string, model.RawJSON, *model.PoolHostCredential, *model.PoolMachineSize) error {
	return nil
}

func (m *fakePoolManager) EnrollPool(_ context.Context, _ string, publicKey string) error {
	m.enrolledKeys = append(m.enrolledKeys, publicKey)
	return nil
}

func (m *fakePoolManager) PoolBox(context.Context, imagecache.Platform) (sandbox.PoolBox, error) {
	return sandbox.PoolBox{}, nil
}

func (m *fakePoolManager) AgentIssuerKey(context.Context) (ed25519.PrivateKey, error) {
	return m.issuerKey, nil
}

func (m *fakePoolManager) EnsureAgentTrustKey(context.Context) (string, error) {
	return "control-plane-public-key", nil
}

func (m *fakePoolManager) CreateAgentToken(_ context.Context, claims poolagentauth.TokenClaims) (string, error) {
	m.agentTokenClaims = append(m.agentTokenClaims, claims)
	return "pool-token", nil
}

func (m *fakePoolManager) CreateSandboxAgentToken(_ context.Context, claims poolagentauth.TokenClaims) (string, error) {
	m.sandboxAgentTokenClaims = append(m.sandboxAgentTokenClaims, claims)
	return "sandbox-agent-token", nil
}

func (m *fakePoolManager) SchedulePoolReconciliation(_ context.Context, _, poolID string) error {
	m.scheduledReconciles++
	m.scheduledPoolID = poolID
	return nil
}

func (m *fakePoolManager) ReportPoolProvisionProgress(_ context.Context, poolID string, progress sandbox.PoolProvisionProgress) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.progress = append(m.progress, poolProgressReport{poolID: poolID, progress: progress})
	return nil
}

// poolProgressReport is one call to ReportPoolProvisionProgress, kept so a test
// can assert on what a driver said it was doing.
type poolProgressReport struct {
	poolID   string
	progress sandbox.PoolProvisionProgress
}

func (m *fakePoolManager) SchedulePoolRepair(_ context.Context, poolID, _ string) error {
	m.scheduledRepairs = append(m.scheduledRepairs, poolID)
	return nil
}

func activePool(id string) *model.Pool {
	return &model.Pool{
		ID:        id,
		ProjectID: "project-1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState: model.DesiredStatePresent,
			State:        model.PoolStateActive,
		},
		Ready:        true,
		Schedulable:  true,
		PoolManifest: model.PoolManifest{Name: id},
	}
}

func newTestRuntimeProvider(t *testing.T, projectID, poolID string) *testRuntimeProvider {
	t.Helper()
	runtime := sandboxruntime.NewMemorySandboxRuntime()
	controlPlaneKey, poolToken := newPoolAgentTestAuth(t, projectID, poolID, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	router, _ := poolagentserver.NewRouter(poolagentserver.Config{
		Identity:              poolagentserver.Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               runtime,
		ControlPlanePublicKey: controlPlaneKey,
	})
	agent := httptest.NewServer(router)
	t.Cleanup(agent.Close)
	return &testRuntimeProvider{baseURL: agent.URL, client: agent.Client(), token: poolToken, runtime: runtime}
}

type testRuntimeProvider struct {
	baseURL string
	client  *http.Client
	token   string
	runtime *sandboxruntime.MemorySandboxRuntime
	// createsRuntime makes EnsurePool mint, standing in for a provider that
	// actually creates a container. Left false, it stands in for a drift check
	// that finds a healthy runtime and needs no credentials.
	createsRuntime bool
	// staticToken returns a lease without a token provider, so the agent
	// client attaches its own claims-minting provider (asserted by tests).
	staticToken bool
	acquireErrs []error // Fixed before the first acquire, indexed by attempt.
	// unreachable fails every acquire once acquireErrs is spent, standing in
	// for a pool host that never comes back.
	unreachable  error
	acquireCalls atomic.Int64
	consoleCalls int
	logCalls     int
}

func (p *testRuntimeProvider) Close() error { return nil }

func (p *testRuntimeProvider) Check(context.Context) error { return nil }

func (p *testRuntimeProvider) EnsurePool(ctx context.Context, _ *model.Project, _ *model.SandboxProviderInstance, _ *model.Pool, maker PoolMaker, begin func(context.Context) error) error {
	if !p.createsRuntime {
		return nil
	}
	if err := begin(ctx); err != nil {
		return err
	}
	if _, err := maker.Bootstrap(ctx); err != nil {
		return err
	}
	return maker.Enroll(ctx, "box-key")
}

func (p *testRuntimeProvider) RepairPool(context.Context, *model.Project, *model.SandboxProviderInstance, *model.Pool, PoolMaker, string, func(context.Context) error, sandbox.HostStopped) error {
	return nil
}

func (p *testRuntimeProvider) RemovePool(context.Context, *model.Project, *model.SandboxProviderInstance, *model.Pool) error {
	return nil
}

func (p *testRuntimeProvider) OpenConsole(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.ConsoleOptions) (sandbox.Stream, error) {
	p.consoleCalls++
	return nil, errors.New("no console in unit tests")
}

func (p *testRuntimeProvider) BuildGuestImage(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.GuestImageBuildOptions) (*sandbox.GuestImageBuild, error) {
	return nil, sandbox.ErrGuestImageBuildUnsupported
}

func (p *testRuntimeProvider) ResolveDriverKey(context.Context, *model.SandboxProviderInstance, *model.Pool, string, string) (string, error) {
	return "", sandbox.ErrDriverKeyRefused
}

func (p *testRuntimeProvider) OpenLogs(context.Context, *model.SandboxProviderInstance, *model.Pool, sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	p.logCalls++
	return nil, errors.New("no host log in unit tests")
}

func (p *testRuntimeProvider) AcquirePoolAgentClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	attempt := p.acquireCalls.Add(1) - 1
	if attempt < int64(len(p.acquireErrs)) && p.acquireErrs[attempt] != nil {
		return nil, p.acquireErrs[attempt]
	}
	if p.unreachable != nil {
		return nil, p.unreachable
	}
	if p.staticToken {
		return transport.NewHTTPClientLeaseWithBaseURLAndAuth(p.client, p.baseURL, p.token, nil), nil
	}
	return transport.NewHTTPClientLeaseWithBaseURLAndAuthProvider(p.client, p.baseURL, func(context.Context) (string, error) {
		return p.token, nil
	}, nil), nil
}

// expirePoolWaitAtAttempt holds the pool wait's clock still until the runtime
// provider has been asked for the pool agent the given number of times, then
// moves the clock to the wait's deadline. The number of attempts that fit in
// the wait then does not depend on how fast the machine runs the test.
func expirePoolWaitAtAttempt(t *testing.T, runtimeProvider *testRuntimeProvider, attempts int64) {
	t.Helper()
	oldNow, oldInterval := poolWaitNow, poolCapacityPollInterval
	base := time.Now()
	poolWaitNow = func() time.Time {
		if runtimeProvider.acquireCalls.Load() < attempts {
			return base
		}
		return base.Add(poolCapacityWaitTimeout)
	}
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolWaitNow, poolCapacityPollInterval = oldNow, oldInterval })
}

// AcquirePoolAgentChannelClient is refused: no test builds this runtime's
// provider with a carrier hub, so nothing dials it a channel.
func (p *testRuntimeProvider) AcquirePoolAgentChannelClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	return nil, errors.New("the test runtime is reached over no control-plane channel")
}

func TestPoolProviderCreateCallsPoolAgentRuntime(t *testing.T) {
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	runtimeSandbox, state, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{
		PoolID: "pool-1",
		Env:    map[string]string{"HELLO": "world"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if runtimeSandbox == nil || runtimeSandbox.SandboxID != "sandbox-1" || runtimeSandbox.Status != sandbox.StatusRunning || runtimeSandbox.Metadata["pool_id"] != "pool-1" {
		t.Fatalf("runtime sandbox = %#v", runtimeSandbox)
	}
	if len(state) == 0 {
		t.Fatal("expected provider state")
	}
	created, err := runtimeProvider.runtime.GetSandbox(context.Background(), "sandbox-1")
	if err != nil {
		t.Fatalf("pool runtime get sandbox: %v", err)
	}
	if created.Env["HELLO"] != "world" {
		t.Fatalf("created sandbox = %#v", created)
	}
}

func TestPoolProviderCreateWaitsForSchedulablePool(t *testing.T) {
	oldTimeout := poolCapacityWaitTimeout
	oldInterval := poolCapacityPollInterval
	oldCeiling := poolAgentWaitCeiling
	// The test counts polls, not time. An hour is longer than go test lets the
	// package run, so the wait never expires on a slow machine.
	poolCapacityWaitTimeout = time.Hour
	poolAgentWaitCeiling = time.Hour
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout = oldTimeout
		poolCapacityPollInterval = oldInterval
		poolAgentWaitCeiling = oldCeiling
	})

	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	pool := activePool("pool-1")
	pool.Ready = false
	pool.Schedulable = false
	pool.ObservedGeneration = pool.Generation - 1 // a retry is pending
	manager := &fakePoolManager{pool: pool, schedulableOnCheck: 4}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	runtimeSandbox, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if manager.scheduledReconciles == 0 {
		t.Fatal("expected pool reconcile to be scheduled for missing capacity")
	}
	if manager.schedulableChecks != 4 {
		t.Fatalf("schedulable checks = %d, want 4: one before the wait and three polls", manager.schedulableChecks)
	}
	if runtimeSandbox == nil || runtimeSandbox.Metadata["pool_id"] != "pool-1" {
		t.Fatalf("runtime sandbox = %#v, want pool-1", runtimeSandbox)
	}
}

func TestPoolProviderCreateSurfacesSettledPoolFailure(t *testing.T) {
	oldTimeout := poolCapacityWaitTimeout
	oldInterval := poolCapacityPollInterval
	poolCapacityWaitTimeout = 50 * time.Millisecond
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout = oldTimeout
		poolCapacityPollInterval = oldInterval
	})

	message := "No such image: discobox-pool-agent:latest"
	pool := activePool("pool-1")
	pool.Ready = false
	pool.Schedulable = false
	pool.ErrorMessage = &message
	manager := &fakePoolManager{pool: pool, schedulable: false}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("create error = %v, want ErrNoSandboxCapacity", err)
	}
	if !strings.Contains(err.Error(), message) {
		t.Fatalf("create error = %v, want the pool's recorded cause", err)
	}
}

func TestPoolProviderCreateWithExistingStateReusesPool(t *testing.T) {
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: false}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Image: "pool-runtime", Metadata: map[string]string{"pool_id": "pool-1"}})
	runtimeSandbox, nextState, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, sandbox.CreateOptions{PoolID: "pool-1"})
	if err != nil {
		t.Fatalf("idempotent create: %v", err)
	}
	if runtimeSandbox == nil || runtimeSandbox.Metadata["pool_id"] != "pool-1" {
		t.Fatalf("runtime sandbox = %#v, want pool-1 metadata", runtimeSandbox)
	}
	if gotPoolID, err := poolIDFromRuntimeState(nextState); err != nil || gotPoolID != "pool-1" {
		t.Fatalf("next state pool ID = %q, %v; want pool-1", gotPoolID, err)
	}
}

func TestPoolProviderCreateRejectsStateFromOtherPool(t *testing.T) {
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-2"}})
	_, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, sandbox.CreateOptions{PoolID: "pool-1"})
	if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("create error = %v, want ErrNoSandboxCapacity", err)
	}
}

// A pool is enrolled by the box its runtime makes, and only then: the
// reconcile drift-checks every healthy pool, and enrolling on each would
// replace the identity of a box that is still running with it.
func TestPoolProviderEnrollsOnlyWhenRuntimeIsCreated(t *testing.T) {
	project := &model.Project{ID: "project-1"}
	providerInstance := &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}
	pool := activePool("pool-1")
	registeredAt := time.Now().UTC()
	pool.RegisteredAt = &registeredAt

	t.Run("drift check over a healthy runtime", func(t *testing.T) {
		manager := &fakePoolManager{pool: pool}
		provider := New(&testRuntimeProvider{}, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
		if err := provider.ReconcilePool(context.Background(), manager, project, providerInstance, pool, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("reconcile pool: %v", err)
		}
		if len(manager.enrolledKeys) != 0 {
			t.Fatalf("enrolled %v, want nothing when no runtime is created", manager.enrolledKeys)
		}
	})

	t.Run("runtime creation", func(t *testing.T) {
		manager := &fakePoolManager{pool: pool}
		provider := New(&testRuntimeProvider{createsRuntime: true}, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
		if err := provider.ReconcilePool(context.Background(), manager, project, providerInstance, pool, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("reconcile pool: %v", err)
		}
		if !slices.Equal(manager.enrolledKeys, []string{"box-key"}) {
			t.Fatalf("enrolled %v, want the created box's key once", manager.enrolledKeys)
		}
	})
}

// A sandbox the provider has not created yet has no state to name its pool,
// and is reached at the pool the control plane placed it in: a client delivers
// its source there while it is still being made (ADR 26-10-10-545 §3). With no
// pool named either, there is nowhere to reach it.
func TestPoolProviderReachesANewSandboxAtThePoolItWasPlacedIn(t *testing.T) {
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.staticToken = true
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: activePool("pool-1")}, nil, nil, nil)

	lease, err := provider.AcquireHTTPClient(context.Background(),
		sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1", PoolID: "pool-1"}, nil, []string{poolagentauth.ScopeSandboxWrite}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
	if err != nil {
		t.Fatalf("acquire a client for a sandbox with no provider state: %v", err)
	}
	lease.Release()

	_, err = provider.AcquireHTTPClient(context.Background(),
		sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, []string{poolagentauth.ScopeSandboxWrite}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
	if !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("a sandbox with no state and no pool = %v, want ErrNotFound", err)
	}
}

func TestPoolProviderAcquireHTTPClientReconcilesPoolAndRetries(t *testing.T) {
	oldTimeout := poolCapacityWaitTimeout
	oldInterval := poolCapacityPollInterval
	poolCapacityWaitTimeout = 50 * time.Millisecond
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout = oldTimeout
		poolCapacityPollInterval = oldInterval
	})

	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.staticToken = true
	runtimeProvider.acquireErrs = []error{sandbox.ErrNotFound}
	manager := &fakePoolManager{pool: activePool("pool-1")}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	lease, err := provider.AcquireHTTPClient(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, []string{poolagentauth.ScopeSandboxRead}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
	if err != nil {
		t.Fatalf("acquire HTTP client: %v", err)
	}
	defer lease.Release()
	if manager.scheduledReconciles != 1 {
		t.Fatalf("scheduled pool reconciles = %d, want 1", manager.scheduledReconciles)
	}
	if runtimeProvider.acquireCalls.Load() != 2 {
		t.Fatalf("AcquirePoolAgentClient calls = %d, want 2", runtimeProvider.acquireCalls.Load())
	}
	if _, err := lease.AuthorizationToken(context.Background()); err != nil {
		t.Fatalf("lease authorization token: %v", err)
	}
	if len(manager.agentTokenClaims) != 1 {
		t.Fatalf("agent token claims count = %d, want 1", len(manager.agentTokenClaims))
	}
	if claims := manager.agentTokenClaims[0]; claims.ProjectID != "project-1" || claims.PoolID != "pool-1" || claims.SandboxID != "sandbox-1" || !reflect.DeepEqual(claims.Scopes, []string{poolagentauth.ScopeSandboxRead}) || claims.Use != string(sandbox.UseRead) {
		t.Fatalf("agent token claims = %#v", claims)
	}
	// The worktree's Git route is served by the sandbox agent (ADR 0126 §4),
	// so a sandbox:read lease carries a sandbox-agent token of the same scope
	// for the pool to forward.
	if token, err := lease.ForwardAuthorizationToken(context.Background()); err != nil || token != "sandbox-agent-token" {
		t.Fatalf("lease forwarded token = %q, %v; want the sandbox-agent token", token, err)
	}
	if claims := manager.sandboxAgentTokenClaims; len(claims) != 1 || !reflect.DeepEqual(claims[0].Scopes, []string{poolagentauth.ScopeSandboxRead}) {
		t.Fatalf("sandbox-agent token claims = %#v, want one for sandbox:read", claims)
	}
}

// A pool still reads ready while its container is being replaced, so a create
// is placed on a host that is not there yet. The create must wait for it to
// come back rather than settle the sandbox as failed. The pool reconcile it
// schedules is drift, which leaves the generations agreeing throughout, so
// this cannot be waiting on convergence.
func TestPoolProviderCreateWaitsForAPoolHostThatIsComingBack(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Second
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	notRunning := errors.New(`pool "pool-1" container is created`)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.acquireErrs = []error{notRunning, notRunning, notRunning}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{
		PoolID: "pool-1",
	})
	if err != nil {
		t.Fatalf("create on a pool host that came back: %v", err)
	}
	if runtimeProvider.acquireCalls.Load() != 4 {
		t.Fatalf("AcquirePoolAgentClient calls = %d, want 4", runtimeProvider.acquireCalls.Load())
	}
	if manager.scheduledReconciles != 1 {
		t.Fatalf("scheduled pool reconciles = %d, want 1", manager.scheduledReconciles)
	}
}

// A host that never comes back fails with the driver's account of why, not
// with the wait running out.
func TestPoolProviderReportsWhyAPoolHostNeverCameBack(t *testing.T) {
	notRunning := errors.New(`pool "pool-1" container is exited`)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = notRunning
	expirePoolWaitAtAttempt(t, runtimeProvider, 2)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	if !errors.Is(err, notRunning) {
		t.Fatalf("create error = %v, want %v", err, notRunning)
	}
	if runtimeProvider.acquireCalls.Load() < 2 {
		t.Fatalf("AcquirePoolAgentClient calls = %d, want the wait to keep trying", runtimeProvider.acquireCalls.Load())
	}
}

// A pool whose reconcile has settled into failure is not coming back on its
// own, so the wait ends at once with the pool's recorded cause.
func TestPoolProviderStopsWaitingForASettledPoolFailure(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	pool := activePool("pool-1")
	message := "pull pool agent image: no such image"
	pool.ErrorMessage = &message
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = errors.New(`pool "pool-1" container is exited`)
	manager := &fakePoolManager{pool: pool, schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, _, err := provider.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	var failure *sandbox.PoolFailure
	if !errors.As(err, &failure) || failure.Message != message {
		t.Fatalf("create error = %v, want the pool's settled failure %q", err, message)
	}
}

// A pool that reconciles cleanly still stamps progress, so a host that never
// answers would renew the stall clock forever. The ceiling ends it.
func TestPoolProviderCreateGivesUpOnAHostAtTheCeiling(t *testing.T) {
	oldTimeout, oldInterval, oldStall, oldCeiling := poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout, poolAgentWaitCeiling
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	poolProvisionStallTimeout = time.Minute
	poolAgentWaitCeiling = 50 * time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout, poolAgentWaitCeiling = oldTimeout, oldInterval, oldStall, oldCeiling
	})

	noPort := errors.New(`pool "pool-1" does not expose a harness URL`)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = noPort
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	// Routine reconciles, stamping progress throughout.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			stamp := time.Now().UTC()
			manager.mu.Lock()
			manager.pool.ProvisionProgressAt = &stamp
			manager.mu.Unlock()
		}
	}()
	defer func() { close(stop); <-done }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := provider.Create(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	if !errors.Is(err, noPort) {
		t.Fatalf("create error = %v, want %v at the ceiling", err, noPort)
	}
}

// Only a create waits for the host. Everything else fails promptly: proxied
// traffic must not hang on a missing host, nor a remove hold a reconcile slot.
func TestPoolProviderOnlyCreateWaitsForAPoolHost(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	notRunning := errors.New(`pool "pool-1" container is created`)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.acquireErrs = []error{notRunning, notRunning, notRunning}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := provider.AcquireHTTPClient(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, []string{poolagentauth.ScopeSandboxRead}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
	if !errors.Is(err, notRunning) {
		t.Fatalf("AcquireHTTPClient error = %v, want %v without waiting", err, notRunning)
	}
	if runtimeProvider.acquireCalls.Load() != 2 {
		t.Fatalf("AcquirePoolAgentClient calls = %d, want 2", runtimeProvider.acquireCalls.Load())
	}
}

// The reconcile wait running out says nothing about the host, so it must not
// replace what the driver said about it. `ErrNoSandboxCapacity` is an answer to
// the attach wait — not in its list of "not yet" refusals — so returning it
// here for a host that is merely still coming up fails the attach that the
// driver's own refusal would have kept waiting.
func TestPoolProviderKeepsTheDriverRefusalWhenTheReconcileWaitRunsOut(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = 20 * time.Millisecond
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	hostDown := fmt.Errorf("pool %q: %w: container abc health check is starting", "pool-1", sandbox.ErrPoolNotReachable)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = hostDown
	// Unconverged intent, so the reconcile this acquire asks for never settles
	// inside its budget: a spec change or repair that is pulling a new
	// pool-agent image is exactly this shape.
	pool := activePool("pool-1")
	pool.Generation, pool.ObservedGeneration = 2, 1
	manager := &fakePoolManager{pool: pool, schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	_, err := provider.AcquireHTTPClient(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, []string{poolagentauth.ScopeSandboxRead}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("AcquireHTTPClient error = %v, want the driver refusal (%v)", err, sandbox.ErrPoolNotReachable)
	}
	if errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("AcquireHTTPClient error = %v, want the driver refusal rather than a capacity answer", err)
	}
}

// A caller that polls this acquire — the attach wait, twice a second for as
// long as it waits — must not ask for a reconcile of the same pool on every
// pass. The marks coalesce in the dirty set; the reconciles they queue do not,
// and each one re-runs the host's drift checks and re-stamps its progress.
func TestPoolProviderMarksAPoolForReconcileOnceWhileItsHostIsDown(t *testing.T) {
	oldInterval := poolReconcileMarkInterval
	poolReconcileMarkInterval = time.Minute
	t.Cleanup(func() { poolReconcileMarkInterval = oldInterval })

	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = fmt.Errorf("pool %q: %w: container abc health check is starting", "pool-1", sandbox.ErrPoolNotReachable)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	for pass := range 3 {
		if _, err := provider.AcquireHTTPClient(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, []string{poolagentauth.ScopeSandboxRead}, sandbox.UseRead, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"}); err == nil {
			t.Fatalf("pass %d: AcquireHTTPClient succeeded against an unreachable host", pass)
		}
	}
	if manager.scheduledReconciles != 1 {
		t.Fatalf("scheduled reconciles = %d, want 1 for three passes over the same unreachable pool", manager.scheduledReconciles)
	}
	// Every pass still looks at the driver — that is what the poll is for.
	if runtimeProvider.acquireCalls.Load() < 3 {
		t.Fatalf("driver acquires = %d, want one per pass at least", runtimeProvider.acquireCalls.Load())
	}
}

func TestPoolFailureUnwrapsToNoCapacity(t *testing.T) {
	err := error(&sandbox.PoolFailure{PoolID: "pool-1", Message: "No such image"})

	if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("errors.Is(%v, ErrNoSandboxCapacity) = false, want true", err)
	}
	if got, want := err.Error(), "pool pool-1 failed: No such image"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

func poolRuntimeState(t *testing.T, runtimeSandbox *sandbox.Sandbox) []byte {
	t.Helper()
	state, err := json.Marshal(runtimeSandbox)
	if err != nil {
		t.Fatalf("marshal pool runtime state: %v", err)
	}
	return state
}

// A cold vz pool fetches a VM image, boots a machine, waits for Docker and
// pulls the pool-agent image — minutes of work that one fixed 30s budget would
// fail with "no sandbox capacity" while all of it was going fine.
// A pool that keeps saying what it is doing keeps being waited on.
func TestSchedulablePoolKeepsWaitingWhileTheDriverReportsProgress(t *testing.T) {
	oldTimeout, oldInterval, oldStall := poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout
	poolCapacityWaitTimeout = 30 * time.Millisecond
	poolCapacityPollInterval = 5 * time.Millisecond
	poolProvisionStallTimeout = 60 * time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout = oldTimeout, oldInterval, oldStall
	})

	pool := activePool("pool-1")
	pool.Ready = false
	pool.Schedulable = false
	manager := &fakePoolManager{pool: pool, schedulable: false}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	// synctest's clock moves only once every goroutine in the test is waiting, so
	// a busy machine cannot let the deadline pass between two progress reports.
	synctest.Test(t, func(t *testing.T) {
		// The driver keeps stamping progress, the way an image pull does, and
		// becomes schedulable well past the plain capacity budget.
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 20 {
				time.Sleep(5 * time.Millisecond)
				stamp := time.Now().UTC()
				manager.mu.Lock()
				manager.pool.ProvisionProgressAt = &stamp
				manager.mu.Unlock()
			}
			manager.mu.Lock()
			manager.pool.Ready, manager.pool.Schedulable = true, true
			manager.schedulable = true
			manager.mu.Unlock()
		}()
		defer func() { <-done }()

		sb := &model.Sandbox{ProjectID: "project-1", PoolID: "pool-1"}
		if _, err := provider.schedulablePool(context.Background(), sb, &poolWaitBudget{}); err != nil {
			t.Fatalf("gave up on a pool that was reporting progress throughout: %v", err)
		}
	})
}

// A progress stamp is never cleared, so one left by an earlier provision is
// not movement: only a stamp that moves during the wait renews it.
func TestSchedulablePoolIgnoresProgressFromBeforeTheWait(t *testing.T) {
	oldTimeout, oldInterval, oldStall := poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout
	poolCapacityWaitTimeout = 20 * time.Millisecond
	poolCapacityPollInterval = 5 * time.Millisecond
	poolProvisionStallTimeout = time.Minute
	t.Cleanup(func() {
		poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout = oldTimeout, oldInterval, oldStall
	})

	pool := activePool("pool-1")
	pool.Ready = false
	pool.Schedulable = false
	stamp := time.Now().Add(-time.Hour).UTC()
	pool.ProvisionProgressAt = &stamp
	manager := &fakePoolManager{pool: pool, schedulable: false}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sb := &model.Sandbox{ProjectID: "project-1", PoolID: "pool-1"}
	if _, err := provider.schedulablePool(ctx, sb, &poolWaitBudget{}); !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("schedulablePool error = %v, want ErrNoSandboxCapacity on the plain budget", err)
	}
}

// And a pool that goes quiet still fails, or the wait would never end.
func TestSchedulablePoolGivesUpOnASilentPool(t *testing.T) {
	oldTimeout, oldInterval, oldStall := poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout
	poolCapacityWaitTimeout = 20 * time.Millisecond
	poolCapacityPollInterval = 5 * time.Millisecond
	poolProvisionStallTimeout = 30 * time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout = oldTimeout, oldInterval, oldStall
	})

	pool := activePool("pool-1")
	pool.Ready = false
	pool.Schedulable = false
	// Stamped once and never again: something started, then stopped.
	stamp := time.Now().UTC()
	pool.ProvisionProgressAt = &stamp
	manager := &fakePoolManager{pool: pool, schedulable: false}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	sb := &model.Sandbox{ProjectID: "project-1", PoolID: "pool-1"}
	_, err := provider.schedulablePool(context.Background(), sb, &poolWaitBudget{})
	if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("schedulablePool error = %v, want ErrNoSandboxCapacity", err)
	}
}

// A silent pool that has served before — re-registering after a server
// restart, its agent being handed over — is one coming back, and its create's
// expired wait says so for the caller to retry (#2281). One that never
// registered fails as it did.
func TestSchedulablePoolExpiryOnAPoolThatServedBeforeIsComingBack(t *testing.T) {
	oldTimeout, oldInterval, oldStall := poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout
	poolCapacityWaitTimeout = 20 * time.Millisecond
	poolCapacityPollInterval = 5 * time.Millisecond
	poolProvisionStallTimeout = 30 * time.Millisecond
	t.Cleanup(func() {
		poolCapacityWaitTimeout, poolCapacityPollInterval, poolProvisionStallTimeout = oldTimeout, oldInterval, oldStall
	})

	for name, servedBefore := range map[string]bool{"served before": true, "never registered": false} {
		t.Run(name, func(t *testing.T) {
			pool := activePool("pool-1")
			pool.State = model.PoolStateRegistering
			pool.Ready = false
			pool.Schedulable = false
			if servedBefore {
				registered := time.Now().Add(-time.Hour).UTC()
				pool.RegisteredAt = &registered
			}
			manager := &fakePoolManager{pool: pool, schedulable: false}
			provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

			sb := &model.Sandbox{ProjectID: "project-1", PoolID: "pool-1"}
			_, err := provider.schedulablePool(context.Background(), sb, &poolWaitBudget{})
			if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
				t.Fatalf("schedulablePool error = %v, want ErrNoSandboxCapacity", err)
			}
			var comingBack *sandbox.PoolComingBack
			if got := errors.As(err, &comingBack); got != servedBefore {
				t.Fatalf("schedulablePool error %v is coming back = %v, want %v", err, got, servedBefore)
			}
			if want := "pool pool-1 failed: timed out waiting for the pool agent to become ready"; err.Error() != want {
				t.Fatalf("schedulablePool error = %q, want %q", err, want)
			}
		})
	}
}

func TestSandboxAgentLeaseForwardsSandboxAgentAuthority(t *testing.T) {
	for _, scope := range []string{poolagentauth.ScopeTerminalRead, poolagentauth.ScopeTerminalWrite, poolagentauth.ScopeExecRead, poolagentauth.ScopeExecWrite, poolagentauth.ScopeStatusRead} {
		t.Run(scope, func(t *testing.T) {
			runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
			runtimeProvider.staticToken = true
			manager := &fakePoolManager{pool: activePool("pool-1")}
			provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
			state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})
			lease, err := provider.AcquireHTTPClient(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, state, []string{scope}, sandbox.UseAction, execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			token, err := lease.ForwardAuthorizationToken(context.Background())
			if err != nil || token != "sandbox-agent-token" {
				t.Fatalf("forward authority missing: %v", err)
			}
			if len(manager.sandboxAgentTokenClaims) != 1 {
				t.Fatal("sandbox token was not minted")
			}
			claims := manager.sandboxAgentTokenClaims[0]
			if claims.ProjectID != "project-1" || claims.PoolID != "pool-1" || claims.SandboxID != "sandbox-1" || !reflect.DeepEqual(claims.Scopes, []string{scope}) {
				t.Fatalf("incorrect downstream claims: %#v", claims)
			}
			if want := (execcaller.Caller{Kind: execcaller.KindUser, ID: "user-1", Reason: "exec create"}); claims.Caller != want {
				t.Fatalf("sandbox token names caller %#v, want %#v", claims.Caller, want)
			}
		})
	}
}

// A fault injector surrounds the inner HTTP request as well as ordinary API
// requests, since creates now travel inside the discovery WebSocket.
func newCreateProtocolTestServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/create-protocol") {
			createprotocol.Serve(w, r, handler)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func (m *fakePoolManager) ReportPoolBootstrap(context.Context, string, string, int64, model.BootstrapEvidence) (*model.PoolBootstrap, error) {
	return nil, nil
}

func TestBootstrapProviderGatesOutlastRecoveryCeiling(t *testing.T) {
	oldCeiling, oldInterval := poolAgentWaitCeiling, poolCapacityPollInterval
	poolAgentWaitCeiling = 10 * time.Millisecond
	poolCapacityPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { poolAgentWaitCeiling = oldCeiling; poolCapacityPollInterval = oldInterval })
	now := time.Now()
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			facts := &model.PoolBootstrap{Attempt: "first", Generation: 1, ProgressAt: now}
			facts.Accept(model.BootstrapEvidence{Operation: "apply", Bounded: bounded}, now)
			data, marshalErr := json.Marshal(facts)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			pool := activePool("pool-1")
			pool.Generation = 1
			pool.Bootstrap = data
			manager := &fakePoolManager{pool: pool}
			provider := New(nil, sandbox.ProviderDefinition{}, manager, nil, nil, nil)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			calls := 0
			lease, err := provider.awaitPoolAgentClient(ctx, pool, &poolWaitBudget{allowBootstrap: true}, func(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
				calls++
				if calls < 4 {
					return nil, sandbox.ErrPoolNotReachable
				}
				return transport.NewHTTPClientLease(http.DefaultClient, func() {}), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			lease.Release()
			calls = 0
			if err := provider.waitForPool(ctx, pool.ProjectID, pool.ID, &poolWaitBudget{allowBootstrap: true}, func(context.Context, *model.Pool) (bool, error) { calls++; return calls >= 4, nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBootstrapGatesFollowWorkThenGiveRegistrationFreshRecovery(t *testing.T) {
	oldNow, oldPoll := poolWaitNow, poolCapacityPollInterval
	now := time.Now()
	poolWaitNow = func() time.Time { return now }
	poolCapacityPollInterval = 0
	t.Cleanup(func() { poolWaitNow = oldNow; poolCapacityPollInterval = oldPoll })
	facts := &model.PoolBootstrap{Attempt: "first", Generation: 1, ProgressAt: now}
	pool := activePool("pool-1")
	pool.Generation = 1
	manager := &fakePoolManager{pool: pool}
	save := func() {
		data, marshalErr := json.Marshal(facts)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		manager.pool.Bootstrap = data
	}
	save()
	provider := New(nil, sandbox.ProviderDefinition{}, manager, nil, nil, nil)
	calls := 0
	budget := &poolWaitBudget{allowBootstrap: true}
	err := provider.waitForPool(context.Background(), pool.ProjectID, pool.ID, budget, func(context.Context, *model.Pool) (bool, error) {
		calls++
		switch {
		case calls <= 7:
			facts.Accept(model.BootstrapEvidence{Operation: "transfer", Bytes: int64(calls)}, now)
		case calls == 8:
			facts.Accept(model.BootstrapEvidence{Operation: "apply", Bounded: true}, now)
		case calls == 14:
			facts.Accept(model.BootstrapEvidence{Operation: "apply", Complete: true, Registration: true}, now)
		case calls == 15:
			registered := now
			manager.pool.RegisteredAt = &registered
			manager.pool.Ready = false
		case calls == 17:
			return true, nil
		}
		save()
		now = now.Add(time.Minute)
		return false, nil
	})
	if err != nil {
		t.Fatalf("after %d simulated minutes: %v", calls, err)
	}
	if calls != 17 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestBootstrapAcquireCannotFollowAnotherAttempt(t *testing.T) {
	now := time.Now()
	facts := &model.PoolBootstrap{Attempt: "first", Generation: 1, ProgressAt: now}
	pool := activePool("pool-1")
	pool.Generation = 1
	var marshalErr error
	pool.Bootstrap, marshalErr = json.Marshal(facts)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	manager := &fakePoolManager{pool: pool}
	provider := New(nil, sandbox.ProviderDefinition{}, manager, nil, nil, nil)
	calls := 0
	_, err := provider.awaitPoolAgentClient(context.Background(), pool, &poolWaitBudget{allowBootstrap: true}, func(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
		calls++
		facts.Attempt = "second"
		data, marshalErr := json.Marshal(facts)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		manager.pool.Bootstrap = data
		return nil, sandbox.ErrPoolNotReachable
	})
	if err == nil || !strings.Contains(err.Error(), "attempt changed") || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestInitialIncompatibleAgentUsesRecoveryInsteadOfBootstrapSilence(t *testing.T) {
	oldNow, oldPoll := poolWaitNow, poolCapacityPollInterval
	now := time.Now()
	poolWaitNow = func() time.Time { return now }
	poolCapacityPollInterval = 0
	t.Cleanup(func() { poolWaitNow = oldNow; poolCapacityPollInterval = oldPoll })
	facts := &model.PoolBootstrap{Attempt: "first", Generation: 1, ProgressAt: now}
	pool := activePool("pool-1")
	pool.Generation = 1
	var marshalErr error
	pool.Bootstrap, marshalErr = json.Marshal(facts)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	manager := &fakePoolManager{pool: pool}
	provider := New(nil, sandbox.ProviderDefinition{}, manager, nil, nil, nil)
	calls := 0
	lease, err := provider.awaitPoolAgentClient(context.Background(), pool, &poolWaitBudget{allowBootstrap: true}, func(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
		calls++
		if calls == 5 {
			return transport.NewHTTPClientLease(http.DefaultClient, func() {}), nil
		}
		now = now.Add(time.Minute)
		stamp := now
		manager.pool.ProvisionProgressAt = &stamp
		return nil, sandbox.ErrPoolAgentUnsupported
	})
	if err != nil {
		t.Fatalf("incompatible recovery after %d minutes: %v", calls, err)
	}
	lease.Release()
}

// heldPool is a ready pool whose agent reported it unschedulable, with a low
// disk condition saying why; none when reason is empty.
func heldPool(id, reason string) *model.Pool {
	pool := activePool(id)
	now := time.Now()
	pool.StatusReportedAt = &now
	pool.Schedulable = false
	pool.HealthConditions = []poolhealth.Condition{{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK}}
	if reason != "" {
		pool.HealthConditions = append(pool.HealthConditions, poolhealth.Condition{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: reason, Since: &now})
	}
	return pool
}

// A create on a pool whose agent holds it unschedulable for a reason it gives,
// a nearly full disk, fails at once with that reason (ADR 26-11-26-003 §4):
// no reconcile is kicked, since none frees a disk, and the placement budget is
// not waited out.
func TestPoolProviderCreateFailsAtOnceOnAPoolItsAgentHolds(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	const reason = "the pool's disk is nearly full: 140.0 MiB free of 98.0 GiB, under the 4.9 GiB threshold; it takes no new boxes until space is freed"
	manager := &fakePoolManager{pool: heldPool("pool-1", reason)}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := provider.Create(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	var held *sandbox.PoolUnschedulable
	if !errors.As(err, &held) || held.Reason != reason || held.PoolID != "pool-1" {
		t.Fatalf("create error = %v, want the agent's reason %q", err, reason)
	}
	if !errors.Is(err, sandbox.ErrNoSandboxCapacity) {
		t.Fatalf("create error = %v, want it classed as no capacity", err)
	}
	if manager.scheduledReconciles != 0 {
		t.Fatalf("scheduled pool reconciles = %d, want none", manager.scheduledReconciles)
	}
}

// A pool that is on its way up when the create arrives, and whose agent then
// reports it held, ends the wait with the agent's reason.
func TestPoolProviderCreateStopsWaitingWhenThePoolsAgentHoldsIt(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	const reason = "the pool's disk is nearly full"
	coming := activePool("pool-1")
	coming.Ready, coming.Schedulable = false, false
	manager := &fakePoolManager{pool: coming}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	go func() {
		time.Sleep(20 * time.Millisecond)
		manager.mu.Lock()
		manager.pool = heldPool("pool-1", reason)
		manager.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := provider.Create(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"})
	var held *sandbox.PoolUnschedulable
	if !errors.As(err, &held) || held.Reason != reason {
		t.Fatalf("create error = %v, want the agent's reason %q", err, reason)
	}
}

// A pool its agent holds names no reason when it is not ready: its reason is
// the agent's word on a pool that is up, and a stale one never refuses a create.
func TestHeldUnschedulableNeedsAReadyPoolWithAReason(t *testing.T) {
	stale := heldPool("pool-1", "the pool's disk is nearly full")
	stale.Ready = false
	if err := heldUnschedulable(stale); err != nil {
		t.Fatalf("held on a pool that is not ready = %v, want none", err)
	}
	unsaid := heldPool("pool-1", "")
	if err := heldUnschedulable(unsaid); err != nil {
		t.Fatalf("held on a pool whose agent reports no condition that is not ok = %v, want none", err)
	}
	schedules := heldPool("pool-1", "the pool's disk is nearly full")
	schedules.Schedulable = true
	if err := heldUnschedulable(schedules); err != nil {
		t.Fatalf("held on a schedulable pool = %v, want none", err)
	}
}

// A pool being replaced (registering) is on its way up: its previous agent's
// last report of a full disk, still fresh, does not refuse a create, which
// waits for the new pool as it would for any pool coming up. Replacing a pool
// with a larger disk is how a full one is fixed.
func TestPoolProviderCreateWaitsForAHeldPoolBeingReplaced(t *testing.T) {
	oldTimeout, oldInterval := poolCapacityWaitTimeout, poolCapacityPollInterval
	poolCapacityWaitTimeout = time.Minute
	poolCapacityPollInterval = time.Millisecond
	t.Cleanup(func() { poolCapacityWaitTimeout, poolCapacityPollInterval = oldTimeout, oldInterval })

	replacing := heldPool("pool-1", "the pool's disk is nearly full")
	replacing.SetState(model.PoolStateRegistering)
	if err := heldUnschedulable(replacing); err != nil {
		t.Fatalf("held on a registering pool = %v, want none", err)
	}
	manager := &fakePoolManager{pool: replacing}
	provider := New(newTestRuntimeProvider(t, "project-1", "pool-1"), sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	go func() {
		time.Sleep(20 * time.Millisecond)
		manager.mu.Lock()
		manager.pool = activePool("pool-1")
		manager.schedulable = true
		manager.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := provider.Create(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}, nil, sandbox.CreateOptions{PoolID: "pool-1"}); err != nil {
		t.Fatalf("create on a held pool being replaced = %v, want it to wait for the new pool", err)
	}
}

// A pool held for two conditions at once, a host that cannot write and a
// nearly full disk, is refused with both messages: each condition says its
// own (ADR 26-11-26-003 §3), and placement does not tell them apart.
func TestHeldUnschedulableNamesEveryConditionThatIsNotOK(t *testing.T) {
	pool := heldPool("pool-1", "the pool's disk is nearly full")
	since := time.Now()
	pool.HealthConditions[0] = poolhealth.Condition{Type: poolhealth.TypeHost, Status: poolhealth.StatusFailed, Message: "the pool's host cannot write its disk: read-only file system", Since: &since}
	var held *sandbox.PoolUnschedulable
	if err := heldUnschedulable(pool); !errors.As(err, &held) ||
		held.Reason != "the pool's host cannot write its disk: read-only file system; the pool's disk is nearly full" {
		t.Fatalf("held = %v, want both conditions' messages, the host's first as reported", err)
	}
}
