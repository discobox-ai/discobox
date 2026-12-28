package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/autostop"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/discobox/sandbox-agent/ports"
	"github.com/discobox-ai/discobox/sandbox-agent/resources"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

func TestHealthDoesNotRequireAuth(t *testing.T) {
	publicKey, _ := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil))

	if resp.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, body = %s", resp.Code, resp.Body.String())
	}
	// A test binary runs from no agent layer, so it names none.
	var health agentlayer.Health
	if err := json.Unmarshal(resp.Body.Bytes(), &health); err != nil || !health.OK || health.Layer != "" {
		t.Fatalf("GET /healthz = %s (%v), want ok and no layer", resp.Body.String(), err)
	}
}

func TestListHarnessHooksRequiresExecReadScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/harness-hooks", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("GET harness hooks status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if body := resp.Body.String(); body != `{"hooks":[]}` {
		t.Fatalf("body = %q", body)
	}
}

func TestListHarnessHooksRejectsWriteOnlyScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/harness-hooks", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("GET harness hooks status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

func TestGetSandboxAgentStatusRequiresStatusReadScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/status", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeStatusRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("GET status status = %d, body = %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Sources    []any  `json:"sources"`
		Sessions   []any  `json:"sessions"`
		Ports      []any  `json:"ports"`
		ObservedAt string `json:"observedAt"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v, body = %s", err, resp.Body.String())
	}
	if body.Sources == nil || len(body.Sources) != 0 {
		t.Fatalf("sources = %v, want an empty array (no sources configured)", body.Sources)
	}
	if body.Ports == nil || len(body.Ports) != 0 {
		t.Fatalf("ports = %v, want an empty array (nothing listening)", body.Ports)
	}
	if body.ObservedAt == "" {
		t.Fatal("observedAt is empty")
	}
}

// emptyResources reads a sandbox with no processes and no cgroup, for status
// tests that are about something else.
func emptyResources(t *testing.T) resources.Sampler {
	t.Helper()
	return resources.Procfs{ProcRoot: t.TempDir(), CgroupRoot: t.TempDir()}
}

// TestGetSandboxAgentStatusReportsWatchedPorts covers the one status component
// read from a snapshot rather than computed per request (ADR 0046).
func TestGetSandboxAgentStatusReportsWatchedPorts(t *testing.T) {
	procRoot := filepath.Join(t.TempDir(), "proc")
	if err := os.MkdirAll(filepath.Join(procRoot, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	table := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1435 00000000:0000 0A 00000000:00000000 00:00000000 00000000  4242        0 51001 1 0000 100 0 0 10 0\n"
	if err := os.WriteFile(filepath.Join(procRoot, "net", "tcp"), []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	watcher := ports.New(ports.Config{
		UID:     4242,
		Scanner: ports.Procfs{Root: procRoot},
		Probe: func(context.Context, netip.AddrPort) ports.ProbeResult {
			return ports.ProbeResult{Protocol: ports.ProtocolHTTP}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.Run(ctx)

	agent := &handler{ports: watcher, resourceSampler: emptyResources(t)}
	deadline := time.Now().Add(2 * time.Second)
	for {
		status, err := agent.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
		if err != nil {
			t.Fatalf("get status: %v", err)
		}
		if len(status.Ports) == 1 && status.Ports[0].Protocol == "http" {
			if status.Ports[0].Port != 5173 {
				t.Fatalf("port = %d, want 5173", status.Ports[0].Port)
			}
			if got := status.Ports[0].Addresses; len(got) != 1 || got[0] != "127.0.0.1" {
				t.Fatalf("addresses = %v, want [127.0.0.1]", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never reported the watched port: %+v", status.Ports)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestGetSandboxAgentStatusReportsAutostopWhileItRuns covers the idle stop's
// view in the status payload (ADR 0108 §5): present while the policy is in
// force, absent while it is not — a configure-mode sandbox never runs it and
// must not claim a stop time it will never reach.
func TestGetSandboxAgentStatusReportsAutostopWhileItRuns(t *testing.T) {
	policyConfig := testAutostopConfig(t)
	policyConfig.Interval = time.Hour
	policyConfig.PowerOff = func(context.Context) error {
		t.Error("powered off during a status test")
		return nil
	}
	policy := autostop.New(policyConfig)

	agent := &handler{
		ports:           ports.New(ports.Config{Scanner: ports.Procfs{Root: t.TempDir()}}),
		autostop:        policy,
		resourceSampler: emptyResources(t),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	status, err := agent.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
	if err != nil {
		t.Fatalf("get status: %v", err)
	}
	if status.Autostop.Set {
		t.Fatalf("autostop reported before the policy runs: %+v", status.Autostop.Value)
	}

	go policy.Run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for {
		status, err := agent.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
		if err != nil {
			t.Fatalf("get status: %v", err)
		}
		if got, ok := status.Autostop.Get(); ok {
			if got.IdleTimeoutSeconds != int64(autostop.DefaultIdleTimeout/time.Second) {
				t.Fatalf("idle timeout = %ds, want the default", got.IdleTimeoutSeconds)
			}
			if got.LastActivity != "sandbox agent start" {
				t.Fatalf("last activity = %q, want the agent's start", got.LastActivity)
			}
			if !got.StopsAt.Equal(got.LastActivityAt.Add(autostop.DefaultIdleTimeout)) {
				t.Fatalf("stops at = %v, want last activity %v plus the timeout", got.StopsAt, got.LastActivityAt)
			}
			if got.LeaseUntil.Set {
				t.Fatalf("lease until = %v with no lease held", got.LeaseUntil.Value)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("status never reported autostop while the policy ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestGetSandboxAgentStatusRejectsBroaderScopeAlone confirms the status route
// is gated on its own scope rather than piggybacking on exec:read — a token
// scoped only for execs must not be able to read status.
func TestGetSandboxAgentStatusRejectsBroaderScopeAlone(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/status", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead, ScopeTerminalRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("GET status status = %d, want forbidden; body = %s", resp.Code, resp.Body.String())
	}
}

// TestGetSandboxAgentStatusStatusReadScopeCannotReadExecs confirms the scope
// ceiling holds the other direction too: a status:read-only token must not
// unlock exec routes.
func TestGetSandboxAgentStatusStatusReadScopeCannotReadExecs(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeStatusRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("GET execs status = %d, want forbidden; body = %s", resp.Code, resp.Body.String())
	}
}

func TestListSandboxExecsRequiresExecReadScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("GET sandbox execs status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if body := resp.Body.String(); body != `{"execs":[]}` {
		t.Fatalf("body = %q", body)
	}
}

func TestListSandboxExecsRejectsTerminalReadScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeTerminalRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("GET sandbox execs status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

func TestAttachSandboxExecRequiresExecWriteScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	readResp := httptest.NewRecorder()
	readReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/exec-1/attach", nil)
	readReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(readResp, readReq)
	if readResp.Code != http.StatusForbidden {
		t.Fatalf("GET sandbox exec attach with read scope status = %d, body = %s", readResp.Code, readResp.Body.String())
	}

	writeResp := httptest.NewRecorder()
	writeReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/exec-1/attach", nil)
	writeReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
	router.ServeHTTP(writeResp, writeReq)
	if writeResp.Code == http.StatusForbidden {
		t.Fatalf("GET sandbox exec attach with write scope status = %d, body = %s", writeResp.Code, writeResp.Body.String())
	}
}

func TestCreateAgentTerminalRequiresWriteScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	runner := &sandboxAgentFakeRunner{}
	router, err := NewRouter(testConfigWithRunner(t, publicKey, runner))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusCreated {
		t.Fatalf("POST harness terminals status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if len(runner.starts) != 1 {
		t.Fatalf("starts = %#v", runner.starts)
	}
	// The exec's command is the login shell it actually runs as (real job
	// control); what got typed into it is reported separately as
	// startupCommand: on Linux the runner, which reads the harness command from
	// its environment.
	typed, command := `"startupCommand":["codex"]`, `"startupCommand":["codex"]`
	if runtime.GOOS == "linux" {
		typed, command = `"startupCommand":["discobox-primary-run"]`, `"DISCOBOX_HARNESS_COMMAND":"'codex'"`
	}
	if body := resp.Body.String(); !strings.Contains(body, `"status":"starting"`) || !strings.Contains(body, typed) || !strings.Contains(body, command) {
		t.Fatalf("body = %q", body)
	}
}

func TestTokenRouteIdentityMustMatch(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/other-sandbox/execs", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("GET harness terminals status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

// openAgentStore opens a store under a temporary directory and closes it when
// the test ends. Closing is what lets the cleanup run: sqlite keeps the file
// open, and Windows will not remove a file another handle still holds, so a
// store left open fails t.TempDir's RemoveAll after the test itself passed.
func openAgentStore(t *testing.T) *agentstore.Store {
	t.Helper()
	st, err := agentstore.Open(context.Background(), filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return st
}

func TestAgentTerminalEventsAndResources(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	st := openAgentStore(t)
	runner := &sandboxAgentFakeRunner{}
	cfg := testConfigWithRunner(t, publicKey, runner)
	cfg.Store = st
	cfg.ExecAuditRecorder = nil
	cfg.Resources.RetentionCount = 2
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	createResp := httptest.NewRecorder()
	createReq := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs", strings.NewReader(`{}`))
	createReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
	createReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(createResp, createReq)
	if createResp.Code != http.StatusCreated {
		t.Fatalf("POST terminal status = %d, body = %s", createResp.Code, createResp.Body.String())
	}
	var created struct {
		Exec struct {
			ID string `json:"id"`
		} `json:"exec"`
	}
	if err := json.Unmarshal(createResp.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}

	eventsResp := httptest.NewRecorder()
	eventsReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+created.Exec.ID+"/events?limit=10", nil)
	eventsReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(eventsResp, eventsReq)
	if eventsResp.Code != http.StatusOK {
		t.Fatalf("GET events status = %d, body = %s", eventsResp.Code, eventsResp.Body.String())
	}
	if body := eventsResp.Body.String(); !strings.Contains(body, `"type":"exec.created"`) || !strings.Contains(body, `"events"`) {
		t.Fatalf("events body = %s", body)
	}

	resourceResp := httptest.NewRecorder()
	resourceReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+created.Exec.ID+"/resources", nil)
	resourceReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resourceResp, resourceReq)
	if resourceResp.Code != http.StatusOK {
		t.Fatalf("GET resources status = %d, body = %s", resourceResp.Code, resourceResp.Body.String())
	}
	if body := resourceResp.Body.String(); !strings.Contains(body, `"terminalId":"`+created.Exec.ID+`"`) || !strings.Contains(body, `"data":`) {
		t.Fatalf("resource body = %s", body)
	}

	historyResp := httptest.NewRecorder()
	historyReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+created.Exec.ID+"/resources/history?limit=1", nil)
	historyReq.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(historyResp, historyReq)
	if historyResp.Code != http.StatusOK {
		t.Fatalf("GET resource history status = %d, body = %s", historyResp.Code, historyResp.Body.String())
	}
	if body := historyResp.Body.String(); !strings.Contains(body, `"snapshots":[`) || !strings.Contains(body, `"terminalId":"`+created.Exec.ID+`"`) {
		t.Fatalf("history body = %s", body)
	}
}

func TestAgentTerminalResourceStreamReplaysHistory(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	st := openAgentStore(t)
	runner := &sandboxAgentFakeRunner{}
	cfg := testConfigWithRunner(t, publicKey, runner)
	cfg.Store = st
	cfg.ExecAuditRecorder = nil
	cfg.Resources.SampleInterval = time.Hour
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: cfg.WorkingRoot,
		RuntimeDir:  cfg.RuntimeDir,
		Units:       runner,
		Audit:       st,
		Env:         map[string]string{"PATH": "/usr/bin"},
	})
	if err != nil {
		t.Fatalf("new exec manager: %v", err)
	}
	created, err := terminal.NewService(terminal.ServiceConfig{
		Execs:       execManager,
		Harness:     cfg.Harness,
		WorkingRoot: cfg.WorkingRoot,
		RuntimeDir:  cfg.RuntimeDir,
		Units:       runner,
		Installer:   cfg.Installer,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	term, err := created.Create(context.Background(), testCaller, terminal.CreateRequest{})
	if err != nil {
		t.Fatalf("create terminal directly: %v", err)
	}
	if _, err := st.RecordResourceSample(context.Background(), agentstore.ResourceSample{
		TerminalID: term.ID,
		SampledAt:  time.Now().UTC(),
		Source:     "test",
		Data:       []byte(`{"from":"history"}`),
	}, 10); err != nil {
		t.Fatalf("record resource sample: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/execs/"+term.ID+"/resources/stream", nil)
	req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecRead))
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET stream status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if body := resp.Body.String(); !strings.Contains(body, "event: resource") || !strings.Contains(body, `"from":"history"`) {
		t.Fatalf("stream body = %s", body)
	}
}

func testAutostopConfig(t *testing.T) autostop.Config {
	t.Helper()
	dir := t.TempDir()
	return autostop.Config{
		LeaseDir:           filepath.Join(dir, "keepalive"),
		SleepDir:           filepath.Join(dir, "sleep"),
		WakeDir:            filepath.Join(dir, "wake"),
		ControlPlaneMarker: filepath.Join(dir, "control-plane-power"),
		HandoverMarker:     filepath.Join(dir, "wakes-handed-over"),
	}
}

func testConfig(t *testing.T, publicKey string) Config {
	t.Helper()
	runtimeDir := t.TempDir()
	return Config{
		Autostop: testAutostopConfig(t),
		Identity: Identity{
			ProjectID: "project-1",
			SandboxID: "sandbox-1",
			PoolID:    "worker-1",
		},
		ControlPlanePublicKey: publicKey,
		ListenAddress:         ":0",
		WorkingRoot:           "/workspace",
		RuntimeDir:            runtimeDir,
		DatabasePath:          filepath.Join(runtimeDir, "harness.db"),
		Harness: config.Harness{
			ID:      "codex",
			Command: []string{"codex"},
		},
		ExecUnitManager:   &sandboxAgentFakeRunner{},
		Installer:         sandboxAgentNoopInstaller{},
		ExecAuditRecorder: sandboxAgentNoopAudit{},
	}
}

func testConfigWithRunner(t *testing.T, publicKey string, runner execs.UnitManager) Config {
	t.Helper()
	cfg := testConfig(t, publicKey)
	cfg.ExecUnitManager = runner
	return cfg
}

func sandboxAgentTestSigner(t *testing.T) (string, func(projectID, sandboxID, workerID string, scopes ...string) string) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	secretKey, err := paseto.NewV4AsymmetricSecretKeyFromEd25519(privateKey)
	if err != nil {
		t.Fatalf("load secret key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(publicKey), func(projectID, sandboxID, workerID string, scopes ...string) string {
		now := time.Now()
		token := paseto.NewToken()
		token.SetAudience(SandboxAgentAudience)
		token.SetIssuedAt(now)
		token.SetNotBefore(now.Add(-time.Minute))
		token.SetExpiration(now.Add(time.Hour))
		token.SetString("project_id", projectID)
		token.SetString("sandbox_id", sandboxID)
		if workerID != "" {
			token.SetString("pool_id", workerID)
		}
		if err := token.Set("scopes", scopes); err != nil {
			t.Fatalf("set scopes: %v", err)
		}
		return token.V4Sign(secretKey, nil)
	}
}

type sandboxAgentFakeRunner struct {
	starts []execs.StartRequest
	// envs is each start's environment, as its shim reads it.
	envs  []map[string]string
	stops []string
}

func (r *sandboxAgentFakeRunner) Start(_ context.Context, req execs.StartRequest) (execs.StartResult, error) {
	r.starts = append(r.starts, req)
	r.envs = append(r.envs, execstest.StartEnv(req))
	return execs.StartResult{Unit: req.Unit, PID: 1234}, nil
}

func (r *sandboxAgentFakeRunner) Stop(_ context.Context, unit string) error {
	r.stops = append(r.stops, unit)
	return nil
}

// Status reports an absent unit the way systemd does: no error, unloaded. An
// error here would mean "could not ask", which no longer demotes an exec to
// lost, so spelling absence as an error would make this fake answer something
// production never answers.
func (r *sandboxAgentFakeRunner) Status(_ context.Context, unit string) (execs.UnitStatus, error) {
	return execs.UnitStatus{Unit: unit, Loaded: false, Status: execs.StatusExited}, nil
}

func (r *sandboxAgentFakeRunner) List(context.Context) ([]execs.UnitStatus, error) {
	return nil, nil
}

// Watch reports no unit changes: these tests drive the manager directly rather
// than through the watcher.
func (r *sandboxAgentFakeRunner) Keep(context.Context, execs.KeepRequest) error       { return nil }
func (r *sandboxAgentFakeRunner) Adopt(context.Context, execs.AdoptRequest) error     { return nil }
func (r *sandboxAgentFakeRunner) Release(context.Context, string) error               { return nil }
func (r *sandboxAgentFakeRunner) Contain(context.Context, execs.ContainRequest) error { return nil }

func (r *sandboxAgentFakeRunner) Watch(ctx context.Context) (<-chan string, error) {
	ch := make(chan string)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

type sandboxAgentNoopAudit struct{}

type sandboxAgentNoopInstaller struct{}

func (sandboxAgentNoopInstaller) EnsureInstalled(context.Context, config.Harness, string, map[string]string) error {
	return nil
}

func (sandboxAgentNoopInstaller) RestoreSecretFiles(context.Context, config.Harness, map[string]string) ([]string, error) {
	return nil, nil
}

func (sandboxAgentNoopAudit) RecordExecEvent(context.Context, string, execcaller.Caller, string, string, map[string]any) error {
	return nil
}

func (sandboxAgentNoopAudit) ObserveExec(context.Context, execs.Exec) error {
	return nil
}

func (sandboxAgentNoopAudit) SaveExecRecord(context.Context, execs.Exec) error {
	return nil
}

func (sandboxAgentNoopAudit) LoadExecRecords(context.Context) ([]execs.Exec, error) {
	return nil, nil
}

func (sandboxAgentNoopAudit) LoadExecRecord(context.Context, string) (execs.Exec, bool, error) {
	return execs.Exec{}, false, nil
}

func (sandboxAgentNoopAudit) DeleteExecRecord(context.Context, string) error {
	return nil
}

func (sandboxAgentNoopAudit) DeleteExecEventsBefore(context.Context, time.Time) error {
	return nil
}

// /exec-events does not contain /execs, so it needs its own scope entry; without
// one it would be served to a token with no exec scope at all.
func TestListExecEventsRequiresExecReadScope(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	for _, tc := range []struct {
		scope string
		want  int
	}{
		{ScopeExecRead, http.StatusOK},
		{ScopeExecWrite, http.StatusForbidden},
		{ScopeTerminalRead, http.StatusForbidden},
	} {
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/exec-events", nil)
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", tc.scope))
		router.ServeHTTP(resp, req)
		if resp.Code != tc.want {
			t.Fatalf("GET exec-events with %s: status = %d, want %d; body = %s", tc.scope, resp.Code, tc.want, resp.Body.String())
		}
	}
}

// stubSampler answers every sample with the same usage.
type stubSampler struct{ usage resources.Usage }

func (s stubSampler) Sample(context.Context) resources.Usage { return s.usage }

func (stubSampler) Collect(context.Context, execs.Exec) (agentstore.ResourceSample, error) {
	return agentstore.ResourceSample{}, nil
}

// TestGetSandboxAgentStatusOmitsAnEmptyResourceSample covers what a failed
// read means to the pool: a sample that counted no processes is left out of
// the status rather than reported as zeroes, so the pool keeps differencing
// against the last real sample instead of against a counter reset to zero.
func TestGetSandboxAgentStatusOmitsAnEmptyResourceSample(t *testing.T) {
	ctx := context.Background()
	empty := &handler{
		ports:           ports.New(ports.Config{Scanner: ports.Procfs{Root: t.TempDir()}}),
		resourceSampler: stubSampler{usage: resources.Usage{ObservedAt: time.Now().UTC(), Source: "proc"}},
	}
	status, err := empty.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
	if err != nil {
		t.Fatalf("get status: %v", err)
	}
	if status.Resources.Set {
		t.Fatalf("resources = %+v, want none for a sample with no processes", status.Resources.Value)
	}

	sampled := &handler{
		ports: ports.New(ports.Config{Scanner: ports.Procfs{Root: t.TempDir()}}),
		resourceSampler: stubSampler{usage: resources.Usage{
			ObservedAt: time.Now().UTC(), Source: "proc", ProcessCount: 3,
			CPU: resources.CPUUsage{UsageUsec: 42},
		}},
	}
	status, err = sampled.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
	if err != nil {
		t.Fatalf("get status: %v", err)
	}
	if got, ok := status.Resources.Get(); !ok || got.CPU.UsageUsec != 42 {
		t.Fatalf("resources = %+v (set %v), want the sample", got, ok)
	}
}

func TestEveryExecPathReceivesSecretEnvironment(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	runner := &sandboxAgentFakeRunner{}
	cfg := testConfigWithRunner(t, publicKey, runner)
	secrets := map[string]string{"GH_TOKEN": "sentinel-first", "FILE_TOKEN": "sentinel-file"}
	cfg.SecretEnv = func() map[string]string { return secrets }
	cfg.Harness.FileSecrets = []string{"FILE_TOKEN"}
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"shell":true}`, `{"command":["echo","ok"]}`, `{}`} {
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/execs", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", ScopeExecWrite))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusCreated {
			t.Fatalf("%s: status %d: %s", body, resp.Code, resp.Body.String())
		}
		env := runner.envs[len(runner.envs)-1]
		if env["GH_TOKEN"] != secrets["GH_TOKEN"] {
			t.Fatalf("%s: secret not injected", body)
		}
		if _, ok := env["FILE_TOKEN"]; ok {
			t.Fatalf("%s: file credential exported", body)
		}
		secrets["GH_TOKEN"] = "sentinel-next"
	}
	if secrets["FILE_TOKEN"] != "sentinel-file" {
		t.Fatal("file sentinel removed from source")
	}
}

// blockingSampler holds a status computation in its resource sample until
// the computation's context ends, counting the computations that reach it.
type blockingSampler struct {
	resources.Sampler
	calls   atomic.Int32
	started chan struct{}
	ended   chan struct{}
	endOnce sync.Once
}

func (s *blockingSampler) Sample(ctx context.Context) resources.Usage {
	if s.calls.Add(1) == 1 {
		close(s.started)
	}
	<-ctx.Done()
	s.endOnce.Do(func() { close(s.ended) })
	return resources.Usage{}
}

// joinSignal is a poll's context that says when the poll first waits on it:
// sharedrun.Group.Do asks a caller's Done only once it counts the caller among
// the run's waiters, so the poll has then joined the computation.
type joinSignal struct {
	context.Context
	once   sync.Once
	joined chan struct{}
}

func (c *joinSignal) Done() <-chan struct{} {
	c.once.Do(func() { close(c.joined) })
	return c.Context.Done()
}

// Overlapping status polls share one computation, which runs until the last
// of them has gone and then stops (#2650). Calling agentStatus directly for
// each poll passes every other status test and brings back the overlapping
// listings that kept a slow box from ever answering in time.
func TestGetSandboxAgentStatusSharesOneComputation(t *testing.T) {
	sampler := &blockingSampler{
		Sampler: emptyResources(t),
		started: make(chan struct{}),
		ended:   make(chan struct{}),
	}
	agent := &handler{
		ports:           ports.New(ports.Config{Scanner: ports.Procfs{Root: t.TempDir()}}),
		resourceSampler: sampler,
	}
	poll := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := agent.GetSandboxAgentStatus(ctx, sandboxapi.GetSandboxAgentStatusParams{})
			done <- err
		}()
		return done
	}
	first, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	second := &joinSignal{Context: secondCtx, joined: make(chan struct{})}

	firstDone := poll(first)
	<-sampler.started
	secondDone := poll(second)
	select {
	case <-second.joined:
	case <-time.After(5 * time.Second):
		t.Fatal("the second poll never waited")
	}
	if n := sampler.calls.Load(); n != 1 {
		t.Fatalf("two overlapping polls ran %d computations, want 1", n)
	}

	cancelFirst()
	if err := <-firstDone; err == nil {
		t.Fatal("the poll that gave up got no error")
	}
	select {
	case <-sampler.ended:
		t.Fatal("the computation stopped while a poll still waited on it")
	case <-time.After(50 * time.Millisecond):
	}

	cancelSecond()
	select {
	case <-sampler.ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the computation kept running after every poll had gone")
	}
	if err := <-secondDone; err == nil {
		t.Fatal("the last poll to give up got no error")
	}
}
