package poolruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A pool-agent client carries a single-use transport lease, so the retry needs
// a fresh one each time round. Acquiring it once outside the loop left every
// attempt after the first with no transport, dialing the literal `https://pool`
// and failing to resolve it -- a sync that could only ever land on its first
// try, reporting a DNS error whenever it did not.
func TestSyncKnownPoolsAcquiresAClientPerAttempt(t *testing.T) {
	// Fails every attempt, so the sync runs its whole backoff.
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)

	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.baseURL = failing.URL
	runtimeProvider.client = failing.Client()
	runtimeProvider.staticToken = true

	restore := poolSyncRetryBackoff
	poolSyncRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { poolSyncRetryBackoff = restore })

	manager := &fakePoolManager{pool: reportedPool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	before := runtimeProvider.acquireCalls.Load()
	made, err := provider.syncKnownPools(context.Background(), manager,
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"},
		activePool("pool-1"))
	if err == nil {
		t.Fatal("sync reported success against an agent that refused every request")
	}

	attempts := len(poolSyncRetryBackoff) + 1
	if got := runtimeProvider.acquireCalls.Load() - before; got != int64(attempts) {
		t.Fatalf("AcquirePoolAgentClient calls = %d, want %d: every attempt needs its own lease", got, attempts)
	}
	if made != attempts {
		t.Fatalf("sync reported %d attempts, want %d: the log says how many it made", made, attempts)
	}
}

// Pool-sync runs inside the pool's own reconcile, so an agent it cannot reach
// must come back as that failure. Falling back to scheduling the pool's
// reconcile, as the sandbox paths do, marks the in-flight resource dirty: the
// engine rejects that, and the rejection replaces the real cause in the log on
// every reconcile of a pool whose agent is gone.
func TestSyncKnownPoolsDoesNotScheduleItsOwnPool(t *testing.T) {
	unreachable := errors.New("pool agent unreachable")
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.acquireErrs = []error{unreachable, unreachable, unreachable}

	restore := poolSyncRetryBackoff
	poolSyncRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { poolSyncRetryBackoff = restore })

	manager := &fakePoolManager{pool: reportedPool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, err := provider.syncKnownPools(context.Background(), manager,
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"},
		activePool("pool-1"))
	if !errors.Is(err, unreachable) {
		t.Fatalf("sync error = %v, want the agent's own failure", err)
	}
	if manager.scheduledReconciles != 0 {
		t.Fatalf("sync scheduled %d reconciles of the pool it runs inside", manager.scheduledReconciles)
	}
}

// What a reconcile's pool-sync logs, given the agent leases its attempts get
// (nil for one that is handed a client).
func poolSyncLog(t *testing.T, acquireErrs []error, unreachable error) string {
	t.Helper()
	// An agent that takes every pool-sync.
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(agent.Close)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.baseURL, runtimeProvider.client, runtimeProvider.staticToken = agent.URL, agent.Client(), true
	runtimeProvider.acquireErrs = acquireErrs
	runtimeProvider.unreachable = unreachable

	restore := poolSyncRetryBackoff
	poolSyncRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { poolSyncRetryBackoff = restore })

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	pool := reportedPool("pool-1")
	manager := &fakePoolManager{pool: pool, schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	if err := provider.ReconcilePool(context.Background(), manager, &model.Project{ID: "project-1"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}, pool,
		func(context.Context) error { return nil }); err != nil {
		t.Fatalf("reconcile pool: %v", err)
	}
	return logged.String()
}

// A pool-sync's retries can be the longest part of a pass, so a sync that
// retried says how long it took and how many attempts it made, whether it then
// landed or failed; one that lands at once is a routine re-check, and says
// nothing at info.
func TestReconcilePoolLogsTheTimeASyncSpentRetrying(t *testing.T) {
	refused := errors.New("connection refused")

	if logged := poolSyncLog(t, []error{refused}, nil); !strings.Contains(logged,
		`level=INFO msg="synced the pool's agent after retrying" pool=pool-1 duration=`) || !strings.Contains(logged, "attempts=2") {
		t.Errorf("a sync that landed on its second attempt did not log its duration and attempts; log:\n%s", logged)
	}

	attempts := fmt.Sprintf("attempts=%d", len(poolSyncRetryBackoff)+1)
	if logged := poolSyncLog(t, nil, refused); !strings.Contains(logged,
		`level=WARN msg="pool-sync failed" pool=pool-1 duration=`) || !strings.Contains(logged, attempts) {
		t.Errorf("a sync that failed did not log its duration and %s; log:\n%s", attempts, logged)
	}

	if logged := poolSyncLog(t, nil, nil); strings.Contains(logged, "pool-sync") || strings.Contains(logged, "synced the pool's agent") {
		t.Errorf("a sync that landed at once was logged; log:\n%s", logged)
	}
}

// reconcileOnAgent reconciles pool on a provider whose host is up and whose
// agent is agent (nil: a closed server, which refuses every connection),
// every client onto it failing with acquireErr when that is set (the
// driver's own service), and with short bounds.
func reconcileOnAgent(t *testing.T, pool *model.Pool, agent *httptest.Server, acquireErr error) error {
	t.Helper()
	if agent == nil {
		agent = httptest.NewServer(http.NotFoundHandler())
		agent.Close()
	}
	runtimeProvider := newTestRuntimeProvider(t, "project-1", pool.ID)
	runtimeProvider.baseURL, runtimeProvider.client, runtimeProvider.staticToken = agent.URL, agent.Client(), true
	if acquireErr != nil {
		runtimeProvider.acquireErrs = []error{acquireErr, acquireErr, acquireErr, acquireErr}
	}

	restoreBackoff, restoreSync, restoreProbe := poolSyncRetryBackoff, poolSyncAttemptTimeout, poolAgentProbeTimeout
	poolSyncRetryBackoff, poolSyncAttemptTimeout, poolAgentProbeTimeout = []time.Duration{time.Millisecond}, 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		poolSyncRetryBackoff, poolSyncAttemptTimeout, poolAgentProbeTimeout = restoreBackoff, restoreSync, restoreProbe
	})

	manager := &fakePoolManager{pool: pool, schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := provider.ReconcilePool(ctx, manager, &model.Project{ID: "project-1"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}, pool,
		func(context.Context) error { return nil })
	if ctx.Err() != nil {
		t.Fatal("the pass was held past every bound")
	}
	return err
}

// offlinePool is a registered pool whose agent last reported an hour ago.
func offlinePool(id string) *model.Pool {
	registered, lastReport := time.Now().Add(-24*time.Hour), time.Now().Add(-time.Hour)
	pool := activePool(id)
	pool.RegisteredAt, pool.LastSeenAt, pool.StatusReportedAt = &registered, &lastReport, &lastReport
	return pool
}

// hungAgent takes every connection and answers none until the test ends,
// as a stopped or hung agent process does; with health, it answers its
// health route and hangs only the rest, as a live agent whose sync is slow.
func hungAgent(t *testing.T, health bool) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if health && r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		<-release
	}))
	t.Cleanup(func() { close(release); agent.Close() })
	return agent
}

// A host its provider brought up whose offline agent does not answer the
// server's own dial either — refused, or taken and never answered — is a
// host that does not answer, which the pool reconciler repairs past its
// bound (ADR 26-12-01-798 §2); the probe is bounded, so neither holds the
// pass.
func TestReconcilePoolMarksAnOfflineAgentThatDoesNotAnswerTheServer(t *testing.T) {
	// A provider's HTTPS edge in front of an agent that is gone answers for
	// it, with a 502.
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream connect error", http.StatusBadGateway)
	}))
	t.Cleanup(edge.Close)
	for name, agent := range map[string]*httptest.Server{"refused": nil, "hung": hungAgent(t, false), "edge": edge} {
		err := reconcileOnAgent(t, offlinePool("pool-1"), agent, nil)
		if !errors.Is(err, sandbox.ErrPoolNotReachable) || !errors.Is(err, sandbox.ErrPoolHostUnresponsive) {
			t.Errorf("%s: reconcile of an offline pool whose agent does not answer = %v, want ErrPoolNotReachable and ErrPoolHostUnresponsive", name, err)
		}
	}
}

// Nothing but the agent's own silence is marked: a client onto it the driver
// cannot give (its lookup, its URL), an agent that answers its health route
// however slow its sync, and an agent still reporting, whose failed sync is
// only logged, as before. A sync that never answers is bounded too.
func TestReconcilePoolDoesNotMarkWhatIsNotTheAgentsSilence(t *testing.T) {
	service := fmt.Errorf("pool pool-1's machine cannot be looked up: dial tcp: connection refused: %w", sandbox.ErrPoolNotReachable)
	if err := reconcileOnAgent(t, offlinePool("pool-1"), nil, service); err != nil {
		t.Errorf("reconcile whose client the driver could not give = %v, want nil", err)
	}
	if err := reconcileOnAgent(t, offlinePool("pool-2"), hungAgent(t, true), nil); err != nil {
		t.Errorf("reconcile of an offline pool whose agent answers its health route but not the sync = %v, want nil", err)
	}
	reporting := offlinePool("pool-3")
	now := time.Now()
	reporting.LastSeenAt, reporting.StatusReportedAt = &now, &now
	if err := reconcileOnAgent(t, reporting, hungAgent(t, false), nil); err != nil {
		t.Errorf("reconcile of a reporting pool whose sync never answers = %v, want nil", err)
	}
}

// poolSyncBodies runs one pool-sync, against an agent that refuses the
// first attempt, of a pool whose agent did or did not declare it takes the
// list's age, and answers the knownPoolsAgeMs each attempt carried, nil for
// a body that did not name the field.
func poolSyncBodies(t *testing.T, declared bool, wait time.Duration) []*int64 {
	t.Helper()
	var mu sync.Mutex
	var ages []*int64
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var age *int64
		if raw, ok := body["knownPoolsAgeMs"]; ok {
			age = new(int64)
			if err := json.Unmarshal(raw, age); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		ages = append(ages, age)
		if len(ages) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(agent.Close)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.baseURL, runtimeProvider.client, runtimeProvider.staticToken = agent.URL, agent.Client(), true

	restore := poolSyncRetryBackoff
	poolSyncRetryBackoff = []time.Duration{wait}
	t.Cleanup(func() { poolSyncRetryBackoff = restore })

	pool := reportedPool("pool-1")
	pool.PoolSyncListAge = declared
	manager := &fakePoolManager{pool: pool, schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	if _, err := provider.syncKnownPools(context.Background(), manager,
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}, pool); err != nil {
		t.Fatalf("sync: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return ages
}

// The pool set goes with its age, taken as each attempt is sent: a retry holds
// the set while a sibling pool's row commits, and the agent spares what was
// made after the read only if it knows how long ago that was.
func TestSyncKnownPoolsSendsTheListsAgeWithEachAttempt(t *testing.T) {
	const wait = 200 * time.Millisecond
	ages := poolSyncBodies(t, true, wait)
	if len(ages) != 2 || ages[0] == nil || ages[1] == nil {
		t.Fatalf("agent saw syncs carrying ages %v, want two", ages)
	}
	if *ages[1]-*ages[0] < wait.Milliseconds() {
		t.Fatalf("list ages %d, %d: the retry, %v later, sent the same set as no older", *ages[0], *ages[1], wait)
	}
}

// The pool API's request bodies are strict, so an agent that has not declared
// it takes the age would refuse every pool-sync that carried one, and never
// reap an orphan pool again. It is sent the bare set, as before.
func TestSyncKnownPoolsSendsNoAgeToAnAgentThatHasNotDeclaredIt(t *testing.T) {
	ages := poolSyncBodies(t, false, time.Millisecond)
	if len(ages) != 2 {
		t.Fatalf("agent saw %d syncs, want 2", len(ages))
	}
	for i, age := range ages {
		if age != nil {
			t.Fatalf("attempt %d carried knownPoolsAgeMs %d to an agent that has not declared it takes one", i+1, *age)
		}
	}
}

// reportedPool is an active pool whose agent has sent a status report, so a
// pool-sync knows what it takes.
func reportedPool(id string) *model.Pool {
	pool := activePool(id)
	reported := time.Now()
	pool.StatusReportedAt = &reported
	return pool
}

// firstReportManager is a pool manager whose pool's agent sends its first
// status report, declaring it takes a list age, only by the reads-th read of
// the pool: before that it has reported nothing, as the agent of a pool its own
// reconcile has just started.
type firstReportManager struct {
	*fakePoolManager
	reads int
}

func (m *firstReportManager) GetPool(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	m.mu.Lock()
	m.reads--
	if m.reads <= 0 {
		reported := time.Now()
		m.pool.StatusReportedAt, m.pool.PoolSyncListAge = &reported, true
	}
	m.mu.Unlock()
	return m.fakePoolManager.GetPool(ctx, projectID, poolID)
}

// A new pool's reconcile loaded its row before EnsurePool started its agent,
// so that row declares nothing. Its first sync is when the set is likeliest to
// miss a sibling made meanwhile, and it must carry the age: it waits for the
// agent's first report, and then reads what the agent declared there.
func TestSyncKnownPoolsWaitsForANewAgentsFirstReport(t *testing.T) {
	var mu sync.Mutex
	var ages []*int64
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		var age *int64
		if raw, ok := body["knownPoolsAgeMs"]; ok {
			age = new(int64)
			_ = json.Unmarshal(raw, age)
		}
		mu.Lock()
		ages = append(ages, age)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(agent.Close)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.baseURL, runtimeProvider.client, runtimeProvider.staticToken = agent.URL, agent.Client(), true

	restore := poolSyncRetryBackoff
	poolSyncRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { poolSyncRetryBackoff = restore })

	// The row as the reconcile loaded it: never reported, declaring nothing.
	loaded := activePool("pool-1")
	manager := &firstReportManager{fakePoolManager: &fakePoolManager{pool: activePool("pool-1"), schedulable: true}, reads: 2}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	attempts, err := provider.syncKnownPools(context.Background(), manager,
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}, loaded)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 || len(ages) != 1 {
		t.Fatalf("sync made %d attempts and reached the agent %d times, want 2 and 1: an agent that has not reported is not synced", attempts, len(ages))
	}
	if ages[0] == nil {
		t.Fatal("the new pool's first sync went out with no age, although its agent declared it takes one")
	}
}
