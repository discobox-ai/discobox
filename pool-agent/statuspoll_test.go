package poolagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// statusPollTestRuntime wraps MemorySandboxRuntime (which already implements
// every other sandboxruntime.Runtime method) and routes SandboxDialer to a
// per-sandbox fake HTTP server, or an error for a sandbox configured to be
// unreachable.
type statusPollTestRuntime struct {
	*sandboxruntime.MemorySandboxRuntime
	servers       map[string]*httptest.Server
	failSandboxID string
	// failWith is failSandboxID's dial error, where a refused connection
	// is not what the test is about.
	failWith error
}

func (r *statusPollTestRuntime) SandboxDialer(_ context.Context, sandboxID string, _ int) (*sandboxruntime.Dialer, error) {
	if sandboxID == r.failSandboxID {
		if r.failWith != nil {
			return nil, r.failWith
		}
		return nil, fmt.Errorf("simulated unreachable sandbox %s: %w", sandboxID, syscall.ECONNREFUSED)
	}
	srv, ok := r.servers[sandboxID]
	if !ok {
		return nil, fmt.Errorf("no test server for sandbox %s", sandboxID)
	}
	address := srv.Listener.Addr().String()
	return &sandboxruntime.Dialer{DialContext: func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", address)
	}}, nil
}

type fakeSandboxAgentStatusClient struct {
	mu       sync.Mutex
	reported []SandboxAgentStatusEntry
	mints    int
	// inventories is every inventory report made, in order; wanted is what
	// the next one is answered with, and inventoryErr fails it instead.
	inventories  [][]SandboxInventoryEntry
	wanted       []string
	inventoryErr error
}

func (c *fakeSandboxAgentStatusClient) ReportSandboxInventories(_ context.Context, req SandboxInventoryReportRequest) (*SandboxInventoryReportResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inventories = append(c.inventories, append([]SandboxInventoryEntry(nil), req.Sandboxes...))
	if c.inventoryErr != nil {
		return nil, c.inventoryErr
	}
	wanted := c.wanted
	c.wanted = nil
	return &SandboxInventoryReportResponse{Wanted: wanted}, nil
}

func (c *fakeSandboxAgentStatusClient) MintSandboxAgentStatusTokens(_ context.Context, req MintSandboxAgentStatusTokensRequest) (*MintSandboxAgentStatusTokensResponse, error) {
	c.mu.Lock()
	c.mints++
	c.mu.Unlock()
	resp := &MintSandboxAgentStatusTokensResponse{}
	for _, id := range req.SandboxIDs {
		resp.Tokens = append(resp.Tokens, SandboxAgentStatusToken{
			SandboxID: id, Token: "token-" + id, ExpiresAt: time.Now().Add(15 * time.Minute),
		})
	}
	return resp, nil
}

func (c *fakeSandboxAgentStatusClient) ReportSandboxAgentStatus(_ context.Context, req SandboxAgentStatusReportRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reported = append(c.reported, req.Sandboxes...)
	return nil
}

func statusPollTestIdentity(t *testing.T) *Identity {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &Identity{PrivateKey: priv}
}

func statusOKHandler(observedAt string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sources":[],"sessions":[],"observedAt":"` + observedAt + `"}`))
	}
}

// TestSandboxAgentStatusPollerIsolatesPerSandboxErrors confirms one
// unreachable sandbox does not block or fail the tick for the others, and
// that only the sandboxes successfully polled are pushed.
func TestSandboxAgentStatusPollerIsolatesPerSandboxErrors(t *testing.T) {
	good1 := httptest.NewServer(statusOKHandler("2026-01-01T00:00:00Z"))
	defer good1.Close()
	good2 := httptest.NewServer(statusOKHandler("2026-01-01T00:00:01Z"))
	defer good2.Close()

	runtime := &statusPollTestRuntime{
		MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
		servers: map[string]*httptest.Server{
			"sandbox-good-1": good1,
			"sandbox-good-2": good2,
		},
		failSandboxID: "sandbox-bad",
	}
	ctx := context.Background()
	for _, id := range []string{"sandbox-good-1", "sandbox-bad", "sandbox-good-2"} {
		if _, err := runtime.CreateSandbox(ctx, &workerapimodel.PoolSandboxCreateRequest{SandboxId: id}, false); err != nil {
			t.Fatalf("seed sandbox %s: %v", id, err)
		}
	}

	client := &fakeSandboxAgentStatusClient{}
	poller := &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ControlPlaneURL: "http://control-plane.invalid", ProjectID: "project-1", PoolID: "pool-1"},
		identity:  statusPollTestIdentity(t),
		runtime:   runtime,
		client:    client,
		tokens:    map[string]cachedSandboxAgentToken{},
	}

	poller.tick(ctx)

	client.mu.Lock()
	reported := append([]SandboxAgentStatusEntry(nil), client.reported...)
	client.mu.Unlock()

	if len(reported) != 2 {
		t.Fatalf("reported %d entries, want 2 (the bad sandbox must be skipped, not fail the batch): %+v", len(reported), reported)
	}
	seen := map[string]bool{}
	for _, entry := range reported {
		seen[entry.SandboxID] = true
	}
	if !seen["sandbox-good-1"] || !seen["sandbox-good-2"] {
		t.Fatalf("reported sandboxes = %v, want sandbox-good-1 and sandbox-good-2", seen)
	}
	if seen["sandbox-bad"] {
		t.Fatal("sandbox-bad was reported, want it skipped")
	}
}

// TestSandboxAgentStatusPollReachesTheAgentThroughTheRuntimeDialer confirms
// the poll asks the runtime for a connection to the agent's port rather than
// an address, and that what decides the request is its status:read token
// alone (ADR 0126 §5): the URL names no sandbox address, only localhost.
func TestSandboxAgentStatusPollReachesTheAgentThroughTheRuntimeDialer(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "localhost:3003" {
			t.Errorf("Host = %q, want localhost:3003", r.Host)
		}
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/status" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token-sandbox-1" {
			t.Errorf("Authorization = %q, want the status:read token", got)
		}
		statusOKHandler("2026-01-01T00:00:00Z")(w, r)
	}))
	defer agent.Close()

	poller := &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ProjectID: "project-1", PoolID: "pool-1"},
		runtime: &statusPollTestRuntime{
			MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
			servers:              map[string]*httptest.Server{"sandbox-1": agent},
		},
	}
	entry, err := poller.pollOne(t.Context(), "sandbox-1", "token-sandbox-1")
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if entry.SandboxID != "sandbox-1" {
		t.Fatalf("entry sandbox = %q", entry.SandboxID)
	}
}

// The poll is how the pool converges on the runtime config a sandbox has
// applied: the revision the sandbox reports is handed to the runtime, which
// delivers when it is behind (ADR 0126 §3).
func TestSandboxAgentStatusPollConvergesOnTheAppliedRuntimeConfig(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"observedAt":"2026-01-01T00:00:00Z","runtimeConfigRevision":4}`))
	}))
	defer agent.Close()
	memory := sandboxruntime.NewMemorySandboxRuntime()
	poller := &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ProjectID: "project-1", PoolID: "pool-1"},
		runtime: &statusPollTestRuntime{
			MemorySandboxRuntime: memory,
			servers:              map[string]*httptest.Server{"sandbox-1": agent},
		},
	}
	if _, err := poller.pollOne(t.Context(), "sandbox-1", "token-sandbox-1"); err != nil {
		t.Fatalf("poll: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if applied, ok := memory.AppliedRuntimeConfig("sandbox-1"); ok {
			if applied != 4 {
				t.Fatalf("converged on revision %d, want the reported 4", applied)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll did not converge the sandbox's runtime config")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSandboxAgentStatusPollerCachesTokensAcrossTicks confirms a cached,
// unexpired token is reused rather than re-minted on every tick.
func TestSandboxAgentStatusPollerCachesTokensAcrossTicks(t *testing.T) {
	good := httptest.NewServer(statusOKHandler("2026-01-01T00:00:00Z"))
	defer good.Close()

	runtime := &statusPollTestRuntime{
		MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
		servers:              map[string]*httptest.Server{"sandbox-1": good},
	}
	ctx := context.Background()
	if _, err := runtime.CreateSandbox(ctx, &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}, false); err != nil {
		t.Fatalf("seed sandbox: %v", err)
	}

	client := &fakeSandboxAgentStatusClient{}
	poller := &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ControlPlaneURL: "http://control-plane.invalid", ProjectID: "project-1", PoolID: "pool-1"},
		identity:  statusPollTestIdentity(t),
		runtime:   runtime,
		client:    client,
		tokens:    map[string]cachedSandboxAgentToken{},
	}

	poller.tick(ctx)
	poller.tick(ctx)
	poller.tick(ctx)

	client.mu.Lock()
	mints := client.mints
	reported := len(client.reported)
	client.mu.Unlock()

	if mints != 1 {
		t.Fatalf("mint calls = %d, want 1 (token should be cached across ticks)", mints)
	}
	if reported != 3 {
		t.Fatalf("reported entries across 3 ticks = %d, want 3", reported)
	}
}

// Hold the first mint while the concurrent callers are launched, so they
// contend for the same initially empty cache.
type heldStatusTokenClient struct {
	fakeSandboxAgentStatusClient
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *heldStatusTokenClient) MintSandboxAgentStatusTokens(ctx context.Context, req MintSandboxAgentStatusTokensRequest) (*MintSandboxAgentStatusTokensResponse, error) {
	resp, err := c.fakeSandboxAgentStatusClient.MintSandboxAgentStatusTokens(ctx, req)
	c.once.Do(func() { close(c.started) })
	<-c.release
	return resp, err
}

func TestSandboxAgentStatusPollerSharesConcurrentTokenMint(t *testing.T) {
	client := &heldStatusTokenClient{started: make(chan struct{}), release: make(chan struct{})}
	poller := &sandboxAgentStatusPoller{
		logger:   slog.New(slog.DiscardHandler),
		identity: statusPollTestIdentity(t),
		client:   client,
		tokens:   map[string]cachedSandboxAgentToken{},
	}
	const callers = 32
	results := make(chan map[string]string, callers)
	go func() { results <- poller.ensureTokens(t.Context(), []string{"sandbox-1"}) }()
	<-client.started
	var launched sync.WaitGroup
	launched.Add(callers - 1)
	for range callers - 1 {
		go func() {
			launched.Done()
			results <- poller.ensureTokens(t.Context(), []string{"sandbox-1"})
		}()
	}
	launched.Wait()
	close(client.release)
	for range callers {
		if got := (<-results)["sandbox-1"]; got != "token-sandbox-1" {
			t.Fatalf("token = %q, want token-sandbox-1", got)
		}
	}
	if client.mints != 1 {
		t.Fatalf("mint calls = %d, want 1 for concurrent cache misses", client.mints)
	}
}

// TestSandboxAgentStatusPollerRefreshesExpiringToken confirms a token within
// the refresh margin of expiry is re-minted rather than reused.
func TestSandboxAgentStatusPollerRefreshesExpiringToken(t *testing.T) {
	good := httptest.NewServer(statusOKHandler("2026-01-01T00:00:00Z"))
	defer good.Close()

	runtime := &statusPollTestRuntime{
		MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
		servers:              map[string]*httptest.Server{"sandbox-1": good},
	}
	ctx := context.Background()
	if _, err := runtime.CreateSandbox(ctx, &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}, false); err != nil {
		t.Fatalf("seed sandbox: %v", err)
	}

	client := &fakeSandboxAgentStatusClient{}
	poller := &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ControlPlaneURL: "http://control-plane.invalid", ProjectID: "project-1", PoolID: "pool-1"},
		identity:  statusPollTestIdentity(t),
		runtime:   runtime,
		client:    client,
		tokens: map[string]cachedSandboxAgentToken{
			// Already within the refresh margin of expiry.
			"sandbox-1": {token: "stale-token", expiresAt: time.Now().Add(1 * time.Minute)},
		},
	}

	poller.tick(ctx)

	client.mu.Lock()
	mints := client.mints
	client.mu.Unlock()
	if mints != 1 {
		t.Fatalf("mint calls = %d, want 1 (near-expiry token should be refreshed)", mints)
	}
}

// The counters this agent differences are decoded out of a payload it otherwise
// relays untouched. This pins the one direction that is not covered by the
// relay itself: sandbox-agent's own status JSON must decode into the counters
// the resource reporter reads, and the relayed bytes must survive unchanged.
func TestPollDecodedStatusCarriesResourceCountersAndRelaysVerbatim(t *testing.T) {
	payload := []byte(`{
		"sources": [],
		"sessions": [],
		"ports": [],
		"observedAt": "2026-08-27T12:00:00Z",
		"resources": {
			"observedAt": "2026-08-27T11:59:59Z",
			"source": "cgroup",
			"cpu": {"usageUsec": 8204113000, "userUsec": 6000000000, "systemUsec": 2204113000},
			"memory": {"currentBytes": 6442450944, "virtualBytes": 12884901888, "residentBytes": 5368709120},
			"processCount": 42,
			"processes": [
				{"pid": 100, "command": "node", "cmdline": "node vitest",
				 "startTicks": 5512, "cpuUsec": 3400000, "virtualBytes": 8589934592, "residentBytes": 4294967296}
			]
		}
	}`)

	var decoded struct {
		ObservedAt time.Time                             `json:"observedAt"`
		Resources  *sandboxapi.SandboxAgentResourceUsage `json:"resources"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode sandbox-agent status: %v", err)
	}
	if decoded.Resources == nil {
		t.Fatal("resources did not decode")
	}
	if decoded.Resources.CPU.UsageUsec != 8_204_113_000 {
		t.Errorf("usageUsec = %d", decoded.Resources.CPU.UsageUsec)
	}
	if decoded.Resources.Memory.VirtualBytes != 12_884_901_888 || decoded.Resources.Memory.ResidentBytes != 5_368_709_120 {
		t.Errorf("memory = %+v", decoded.Resources.Memory)
	}
	if len(decoded.Resources.Processes) != 1 || decoded.Resources.Processes[0].StartTicks != 5512 {
		t.Errorf("processes = %+v", decoded.Resources.Processes)
	}

	// The entry the poller builds relays the payload byte for byte; only
	// observedAt and resources are read out of it.
	entry := SandboxAgentStatusEntry{
		SandboxID:  "sbx_a",
		Status:     payload,
		ObservedAt: decoded.ObservedAt,
		Resources:  decoded.Resources,
	}
	relayed, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	// Compacted, because encoding/json compacts a json.RawMessage on the way
	// out — but never re-serialized from a parsed structure, so no field the
	// pool agent does not know about can be dropped or reordered.
	if !bytes.Contains(relayed, []byte(`"processCount":42`)) {
		t.Error("the relayed status lost a field the pool agent does not model")
	}
	if !bytes.Contains(relayed, []byte(`"cmdline":"node vitest"`)) {
		t.Error("the relayed status lost nested content")
	}
	if bytes.Contains(relayed, []byte(`"Resources"`)) {
		t.Error("the decoded counters leaked onto the status channel; they belong to the resource report")
	}
}
