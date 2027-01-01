package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

func TestSandboxAgentProxyRewritesToSandboxAgentAndForwardsDownstreamToken(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/execs" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sandbox-token" {
			t.Fatalf("upstream authorization = %q", got)
		}
		if got := r.Header.Get(sandboxAgentAuthorizationHeader); got != "" {
			t.Fatalf("internal auth header leaked upstream: %q", got)
		}
		_, _ = w.Write([]byte(`{"execs":[]}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeExecRead))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

func TestSandboxHarnessHookProxyRequiresExecReadScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/harness-hooks" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"hooks":[]}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/harness-hooks", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeExecRead))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

// A terminal's screen, input, and wait are forwarded (ADR 0137): screen and
// wait on exec:read, a wait being a POST only for its body, input on exec:write.
func TestSandboxTerminalProxyScopes(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	for _, tc := range []struct {
		method, suffix, scope string
		want                  int
	}{
		{http.MethodGet, "screen", ScopeExecRead, http.StatusOK},
		{http.MethodPost, "wait", ScopeExecRead, http.StatusOK},
		{http.MethodPost, "input", ScopeExecRead, http.StatusForbidden},
		{http.MethodPost, "input", ScopeExecWrite, http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(context.Background(), tc.method, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs/exec-1/"+tc.suffix, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, tc.scope))
		req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != tc.want {
			t.Errorf("%s %s with %s = %d, want %d; body = %s", tc.method, tc.suffix, tc.scope, resp.Code, tc.want, resp.Body.String())
		}
	}
}

func TestSandboxExecProxyRequiresExecScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/execs" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"execs":[]}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeExecRead))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

func TestSandboxExecProxyRejectsTerminalScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	baseURL, err := url.Parse("http://sandbox.local")
	if err != nil {
		t.Fatal(err)
	}
	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeTerminalRead))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

// An exec against an archived sandbox must fail, and must fail with something
// the caller can act on. Before ADR 0022 §5 the auto-start latch swallowed every
// error and proxied anyway, which for an archived sandbox meant a 500 from the
// proxy about a missing IP address — true, and useless. The upstream here fails
// the test if it is reached at all: the request must not survive the latch.
// A transcript read is the request here because it is a read that still goes
// through the latch (ADR 26-10-12-711 §1); the lists do not.
func TestSandboxExecProxyRejectsArchivedSandbox(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Errorf("request reached the sandbox agent for an archived sandbox")
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	runtime := sandboxruntime.NewMemorySandboxRuntime()
	if err := runtime.ArchiveSandbox(context.Background(), sandboxID); err != nil {
		t.Fatalf("archive: %v", err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               proxyTestRuntime{MemorySandboxRuntime: runtime, baseURL: baseURL},
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs/exec-1/logs", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeExecRead))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusConflict {
		t.Fatalf("proxy status = %d, want 409; body = %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "unarchive") {
		t.Fatalf("response does not tell the caller what to do: %s", resp.Body.String())
	}
}

// proxyTestRuntime reaches every sandbox at baseURL's address, whichever port
// is asked for, and records the ports it was asked for in dialed when set.
type proxyTestRuntime struct {
	*sandboxruntime.MemorySandboxRuntime
	baseURL *url.URL
	dialed  chan<- int
}

// Model the sandbox behind the test upstream so auto-start sees it running.
func newProxyTestRuntime(t *testing.T, baseURL *url.URL) proxyTestRuntime {
	t.Helper()
	runtime := sandboxruntime.NewMemorySandboxRuntime()
	if _, err := runtime.CreateSandbox(t.Context(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	return proxyTestRuntime{MemorySandboxRuntime: runtime, baseURL: baseURL}
}

func (r proxyTestRuntime) SandboxDialer(_ context.Context, _ string, port int) (*sandboxruntime.Dialer, error) {
	if r.dialed != nil {
		r.dialed <- port
	}
	return dialAddress(r.baseURL.Host), nil
}

func dialAddress(address string) *sandboxruntime.Dialer {
	return &sandboxruntime.Dialer{DialContext: func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", address)
	}}
}

// testPoolTokenSigner signs control-plane tokens marked as an action, which is
// what most routes under test are reached by.
func testPoolTokenSigner(t *testing.T) (string, func(projectID, poolID, sandboxID string, scopes ...string) string) {
	t.Helper()
	return testPoolTokenSignerFor(t, UseAction)
}

// testPoolTokenSignerFor signs control-plane tokens marked with use, or with
// no mark when use is empty.
func testPoolTokenSignerFor(t *testing.T, use string) (string, func(projectID, poolID, sandboxID string, scopes ...string) string) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	secretKey, err := paseto.NewV4AsymmetricSecretKeyFromEd25519(privateKey)
	if err != nil {
		t.Fatalf("load secret key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(publicKey), func(projectID, poolID, sandboxID string, scopes ...string) string {
		now := time.Now()
		token := paseto.NewToken()
		token.SetAudience(PoolAgentAudience)
		token.SetIssuedAt(now)
		token.SetNotBefore(now.Add(-time.Minute))
		token.SetExpiration(now.Add(time.Hour))
		token.SetString("project_id", projectID)
		token.SetString("pool_id", poolID)
		token.SetString("sandbox_id", sandboxID)
		if err := token.Set("scopes", scopes); err != nil {
			t.Fatalf("set scopes: %v", err)
		}
		if use != "" {
			token.SetString("use", use)
		}
		return token.V4Sign(secretKey, nil)
	}
}

func TestSandboxTCPTunnelProxyRequiresTCPConnectScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/tcp/attach" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	// exec:read/exec:write are not tcp:connect: the tunnel route must reject them.
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/tcp/attach?host=127.0.0.1&port=80", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeExecRead, ScopeExecWrite))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
}

func TestSandboxTCPTunnelProxyForwardsWithTCPConnectScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	var gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/tcp/attach" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusBadGateway) // stand-in: no real listener behind this test's dial target
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/tcp/attach?host=127.0.0.1&port=80", nil)
	req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, ScopeTCPConnect))
	req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadGateway {
		t.Fatalf("proxy status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if gotQuery != "host=127.0.0.1&port=80" {
		t.Fatalf("upstream query = %q, want host/port forwarded", gotQuery)
	}
}

// The UDP tunnel is its own route with its own scope: tcp:connect does not
// reach it (ADR 0109 §4).
func TestSandboxUDPTunnelProxyRequiresUDPConnectScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	attach := func(scope string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/udp/attach?host=127.0.0.1&port=53", nil)
		req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, scope))
		req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}

	if resp := attach(ScopeTCPConnect); resp.Code != http.StatusForbidden {
		t.Fatalf("udp/attach with tcp:connect status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if gotPath != "" {
		t.Fatalf("a refused request reached the sandbox-agent at %q", gotPath)
	}

	if resp := attach(ScopeUDPConnect); resp.Code != http.StatusBadGateway {
		t.Fatalf("udp/attach with udp:connect status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if gotPath != "/api/projects/project-1/sandboxes/sandbox-1/udp/attach" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotQuery != "host=127.0.0.1&port=53" {
		t.Fatalf("upstream query = %q, want host/port forwarded", gotQuery)
	}
}

func TestSandboxUnixTunnelProxyRequiresUnixConnectScope(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	attach := func(scope string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/unix/attach?path=%2Ftmp%2Fservice.sock", nil)
		req.Header.Set("Authorization", "Bearer "+sign(projectID, poolID, sandboxID, scope))
		req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}

	if resp := attach(ScopeTCPConnect); resp.Code != http.StatusForbidden {
		t.Fatalf("unix/attach with tcp:connect status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if gotPath != "" {
		t.Fatalf("a refused request reached the sandbox-agent at %q", gotPath)
	}

	if resp := attach(ScopeUnixConnect); resp.Code != http.StatusBadGateway {
		t.Fatalf("unix/attach with unix:connect status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if gotPath != "/api/projects/project-1/sandboxes/sandbox-1/unix/attach" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotQuery != "path=%2Ftmp%2Fservice.sock" {
		t.Fatalf("upstream query = %q, want socket path forwarded", gotQuery)
	}
}

// The port proxy reaches the sandbox only through the dial its runtime
// supplies (ADR 0126 §5): the port asked for is the runtime's to resolve, the
// sandbox is told it is localhost on that port, and an upgrade carries on over
// the same connection.
func TestSandboxHTTPProxyReachesThePortThroughTheRuntimeDialer(t *testing.T) {
	projectID := "project-1"
	poolID := "pool-1"
	sandboxID := "sandbox-1"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			t.Errorf("upstream path = %q, want /ws", r.URL.Path)
		}
		if r.Host != "localhost:5173" {
			t.Errorf("upstream Host = %q, want localhost:5173", r.Host)
		}
		if r.Header.Get("Upgrade") != "echo" {
			t.Errorf("upstream Upgrade = %q, want echo", r.Header.Get("Upgrade"))
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			t.Errorf("read upgraded stream: %v", err)
			return
		}
		_, _ = rw.WriteString(line)
		_ = rw.Flush()
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	dialed := make(chan int, 1)
	runtime := newProxyTestRuntime(t, baseURL)
	runtime.dialed = dialed
	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: projectID, PoolID: poolID},
		Runtime:               runtime,
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	pool := httptest.NewServer(router)
	t.Cleanup(pool.Close)

	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", pool.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial pool: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	request := "GET /api/project/project-1/pool/pool-1/sandboxes/sandbox-1/http/5173/ws HTTP/1.1\r\n" +
		"Host: pool\r\n" +
		"Authorization: Bearer " + sign(projectID, poolID, sandboxID, ScopeSandboxHTTP) + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: echo\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("proxy status = %d, want 101; body = %s", resp.StatusCode, body)
	}
	if port := <-dialed; port != 5173 {
		t.Fatalf("runtime asked to dial port %d, want 5173", port)
	}
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatalf("write upgraded stream: %v", err)
	}
	echoed, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read upgraded stream: %v", err)
	}
	if echoed != "hello\n" {
		t.Fatalf("echoed = %q, want hello", echoed)
	}
}

// A sandbox the proxy cannot reach is a failure worth a line and a 502, in
// the API's error shape a client can decode, saying so: not a bare status,
// and not the dial's error, an address only the log needs.
func TestSandboxProxyReportsAnUnreachableSandbox(t *testing.T) {
	logged := captureProxyLog(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	address := upstream.Listener.Addr().String()
	upstream.Close()

	recorder := httptest.NewRecorder()
	serveSandboxProxy(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/sandbox", nil), dialAddress(address), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/"), "", sandboxAgentUnreachable)

	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadGateway)
	}
	if !strings.Contains(logged.String(), "http: proxy error") {
		t.Fatalf("log = %q, want the proxy error reported", logged.String())
	}
	assertUnreachableAnswer(t, recorder, address)
}

// A box's own port is no API: a dial there that fails is answered in plain
// text naming the port, which a browser or git shows as it is, and never the
// sandbox agent's JSON or its "may be restarting", which is not the commonest
// cause there (nothing listening on that port).
func TestSandboxPortProxyAnswersAnUnreachablePortInPlainText(t *testing.T) {
	captureProxyLog(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream.Close()

	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               newProxyTestRuntime(t, baseURL),
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/http/5173/", nil)
	req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", ScopeSandboxHTTP))
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %q, want %d", resp.Code, resp.Body.String(), http.StatusBadGateway)
	}
	if got := resp.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("Content-Type = %q, want plain text", got)
	}
	if body := resp.Body.String(); !strings.Contains(body, "port 5173") || strings.Contains(body, "restarting") || strings.Contains(body, baseURL.Host) {
		t.Fatalf("body = %q, want the port named, without the agent's message or the address", body)
	}
}

// A sandbox whose guest is recorded lost is answered with the repair it needs,
// in the API's error shape on the sandbox-agent routes (#2610).
func TestSandboxAgentProxyAnswersTheRepairALostGuestNeeds(t *testing.T) {
	// An action or a read starts the sandbox first, and the start is what is
	// refused; anything else reaches the dial.
	for _, use := range []string{"", UseAction, UseRead} {
		t.Run("use "+use, func(t *testing.T) {
			publicKey, sign := testPoolTokenSignerFor(t, use)
			router, err := NewRouter(Config{
				Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
				Runtime:               &lostGuestRuntime{newProxyTestRuntime(t, &url.URL{Scheme: "http", Host: "127.0.0.1:1"})},
				ControlPlanePublicKey: publicKey,
			})
			if err != nil {
				t.Fatalf("new router: %v", err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs", nil)
			req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", ScopeExecRead))
			req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer agent-token")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			var body struct {
				Error string `json:"error"`
			}
			if resp.Code != http.StatusConflict || json.Unmarshal(resp.Body.Bytes(), &body) != nil || !strings.Contains(body.Error, "admin box repair sandbox-1") {
				t.Fatalf("status = %d, body = %q, want a 409 naming the repair in the API's error shape", resp.Code, resp.Body.String())
			}
		})
	}
}

// git prints a refused request's body only where it is plain text, and the
// worktree route carries the sandbox-agent authorization header like the
// sandbox-agent API does.
func TestWorktreeGitAnswersTheRepairALostGuestNeedsInPlainText(t *testing.T) {
	for _, use := range []string{"", UseAction} {
		t.Run("use "+use, func(t *testing.T) {
			publicKey, sign := testPoolTokenSignerFor(t, use)
			router, err := NewRouter(Config{
				Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
				Runtime:               &lostGuestRuntime{newProxyTestRuntime(t, &url.URL{Scheme: "http", Host: "127.0.0.1:1"})},
				ControlPlanePublicKey: publicKey,
			})
			if err != nil {
				t.Fatalf("new router: %v", err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/git-repositories/primary/info/refs?service=git-upload-pack", nil)
			req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", ScopeSandboxRead))
			req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer agent-token")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			if resp.Code < http.StatusBadRequest || !strings.HasPrefix(resp.Header().Get("Content-Type"), "text/plain") || !strings.Contains(resp.Body.String(), "admin box repair sandbox-1") {
				t.Fatalf("status = %d, content type = %q, body = %q, want a plain-text refusal naming the repair", resp.Code, resp.Header().Get("Content-Type"), resp.Body.String())
			}
		})
	}
}

// lostGuestRuntime refuses every start and dial as a sandbox whose guest is
// recorded lost is refused.
type lostGuestRuntime struct{ sandboxruntime.Runtime }

func (r *lostGuestRuntime) SandboxDialer(_ context.Context, sandboxID string, _ int) (*sandboxruntime.Dialer, error) {
	return nil, &sandboxruntime.GuestRepairError{SandboxID: sandboxID}
}

func (r *lostGuestRuntime) EnsureSandboxRunning(_ context.Context, sandboxID string) error {
	return &sandboxruntime.GuestRepairError{SandboxID: sandboxID}
}

// assertUnreachableAnswer checks a 502 is the API's error shape, says the
// discobox could not be reached, and does not carry address.
func assertUnreachableAnswer(t *testing.T, recorder *httptest.ResponseRecorder, address string) {
	t.Helper()
	if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q, want the API's JSON error", got)
	}
	var answer struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatalf("body %q is not the API's error shape: %v", recorder.Body.String(), err)
	}
	if !strings.Contains(answer.Error, "could not be reached") || strings.Contains(answer.Error, address) {
		t.Fatalf("error = %q, want it to say the discobox could not be reached, without %s", answer.Error, address)
	}
}

// What a sandbox serves is never told the token that authorized the hop to
// the pool: code in the sandbox could replay it at the pool's URL. The sandbox
// agent is told its own token alone.
func TestSandboxProxyDoesNotForwardThePoolToken(t *testing.T) {
	seen := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
	}))
	t.Cleanup(upstream.Close)
	for _, downstream := range []string{"", "Bearer sandbox-agent-token"} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/sandbox", nil)
		request.Header.Set("Authorization", "Bearer pool-agent-token")
		request.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-agent-token")
		serveSandboxProxy(httptest.NewRecorder(), request, dialAddress(upstream.Listener.Addr().String()), sandboxruntime.HTTPURL(8080, "/"), downstream, sandboxAgentUnreachable)
		if got := <-seen; got != downstream {
			t.Errorf("downstream %q: the sandbox was told Authorization %q", downstream, got)
		}
	}
}

// The control plane cancels its request whenever its own client leaves. That
// is not a failure, so nothing is logged for it.
func TestSandboxProxyIgnoresAClientThatWentAway(t *testing.T) {
	logged := captureProxyLog(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the proxy reached the sandbox for a request whose client had gone")
	}))
	t.Cleanup(upstream.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/sandbox", nil)
	serveSandboxProxy(httptest.NewRecorder(), request, dialAddress(upstream.Listener.Addr().String()), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/"), "", sandboxAgentUnreachable)

	if logged.Len() != 0 {
		t.Fatalf("log = %q, want nothing for a client that went away", logged.String())
	}
}

// captureProxyLog redirects the standard logger, which is where the proxy
// reports a failure, for the length of a test.
func captureProxyLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

// Nothing reads a harness's files out of a box (ADR 26-12-18-506 §1): the
// pool no longer forwards the routes an older agent captured on, whatever
// the token's scope.
func TestRetiredHarnessCaptureRoutesAreNotForwarded(t *testing.T) {
	for _, tc := range []struct{ method, suffix string }{
		{http.MethodGet, "/harness-config-changes"},
		{http.MethodPost, "/harness-config-capture"},
		{http.MethodPost, "/harness-config-ack"},
		{http.MethodPost, "/harness-config-reconsider"},
		{http.MethodPost, "/harness-config-changes/discard"},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			baseURL, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			publicKey, sign := testPoolTokenSigner(t)
			router, err := NewRouter(Config{
				Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
				Runtime:               newProxyTestRuntime(t, baseURL),
				ControlPlanePublicKey: publicKey,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, scope := range []string{ScopeExecWrite, "harness-config:read", "harness-config:capture", "harness-config:write"} {
				req := httptest.NewRequestWithContext(context.Background(), tc.method, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1"+tc.suffix, nil)
				req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", scope))
				req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
				resp := httptest.NewRecorder()
				router.ServeHTTP(resp, req)
				if resp.Code < 400 {
					t.Fatalf("scope %s: status %d: %s", scope, resp.Code, resp.Body.String())
				}
			}
			if calls != 0 {
				t.Fatalf("upstream calls = %d, want none", calls)
			}
		})
	}
}

// An input that types text is a send, and the pool records its time as the
// sandbox's last send as it relays it, whole; keys alone are not.
func TestSandboxInputRecordsASendThatTypesText(t *testing.T) {
	var relayed []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		relayed = append(relayed, string(body))
		if strings.Contains(string(body), "closed input") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"the exec's input is closed"}`))
			return
		}
		_, _ = w.Write([]byte(`{"resumeAfter":"1"}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	runtime := newProxyTestRuntime(t, baseURL)
	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity:              Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               runtime,
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	input := func(body string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1/execs/exec-1/input", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", ScopeExecWrite))
		req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp.Code
	}

	input(`{"input":[{"key":"Enter"}]}`)
	if at, err := runtime.LastSend(t.Context(), "sandbox-1"); err != nil || !at.IsZero() {
		t.Fatalf("last send after a key = %v, %v; want none", at, err)
	}
	before := time.Now().UTC()
	long := `{"input":[{"text":"` + strings.Repeat("x", maxSendBody) + `"},{"key":"Enter"}]}`
	input(long)
	if len(relayed) != 2 || relayed[1] != long {
		t.Fatalf("the agent was relayed %d bytes of a %d-byte input", len(relayed[len(relayed)-1]), len(long))
	}
	if at, _ := runtime.LastSend(t.Context(), "sandbox-1"); !at.IsZero() {
		t.Fatalf("an input too large to read was recorded as a send at %v", at)
	}
	// Text the agent refused typed nothing, so it starts no task.
	if code := input(`{"input":[{"text":"into a closed input"}]}`); code != http.StatusConflict {
		t.Fatalf("refused input status = %d", code)
	}
	if at, _ := runtime.LastSend(t.Context(), "sandbox-1"); !at.IsZero() {
		t.Fatalf("an input the agent refused was recorded as a send at %v", at)
	}
	input(`{"input":[{"text":"fix the flaky test"},{"key":"Enter"}]}`)
	if at, err := runtime.LastSend(t.Context(), "sandbox-1"); err != nil || at.Before(before) {
		t.Fatalf("last send after typed text = %v, %v; want after %v", at, err, before)
	}
}

// An answer the sandbox cuts short is logged with the request it answered,
// sent whole: the cut is the sandbox's side.
func TestSandboxProxyNamesAnAnswerTheSandboxCut(t *testing.T) {
	logged := captureProxyLog(t)
	// The sandbox cuts its answer only once this side has written the whole
	// request, as the transport's own trace reports it.
	wrote := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"exec":`)
		w.(http.Flusher).Flush()
		<-wrote
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)

	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { close(wrote) }})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/execs", strings.NewReader(`{"command":["true"]}`))
	serveSandboxProxy(httptest.NewRecorder(), request, dialAddress(upstream.Listener.Addr().String()), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/api/projects/p/sandboxes/s/execs"), "", sandboxAgentUnreachable)

	line := proxyReadErrorLine(t, logged)
	for _, want := range []string{
		"sandbox proxy: POST /api/projects/p/sandboxes/s/execs: ",
		"unexpected EOF",
		"request body: read whole, 20 bytes; request write: sent",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("log line %q does not say %q", line, want)
		}
	}
}

// A request body the control plane stops sending while the sandbox is
// already answering makes the transport close its own connection, which cuts
// the answer as "use of closed network connection" with no cancel behind it
// (#2416). The line says that is what happened.
func TestSandboxProxyNamesARequestCutWhileTheSandboxAnswers(t *testing.T) {
	logged := captureProxyLog(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Answering while the request still streams in, as an input stream
		// or a tunnel does.
		_ = http.NewResponseController(w).EnableFullDuplex()
		buf := make([]byte, 5)
		_, _ = io.ReadFull(r.Body, buf)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "streaming ")
		w.(http.Flusher).Flush()
		// Keep answering until the request is gone.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(upstream.Close)

	body, send := io.Pipe()
	answering := &headerSignal{ResponseRecorder: httptest.NewRecorder(), written: make(chan struct{})}
	go func() {
		_, _ = io.WriteString(send, "first")
		// Only once the answer has begun, so the request is cut under it.
		<-answering.written
		send.CloseWithError(errors.New("the control plane's connection broke"))
	}()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/input", body)
	request.ContentLength = -1
	serveSandboxProxy(answering, request, dialAddress(upstream.Listener.Addr().String()), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/api/projects/p/sandboxes/s/execs/e/input"), "", sandboxAgentUnreachable)

	line := proxyReadErrorLine(t, logged)
	for _, want := range []string{
		"sandbox proxy: POST /api/projects/p/sandboxes/s/execs/e/input: ",
		"use of closed network connection",
		"request body: read failed after 5 bytes: the control plane's connection broke",
		"request write: failed: the control plane's connection broke",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("log line %q does not say %q", line, want)
		}
	}
}

// A dial that fails is logged with the request that was never forwarded.
func TestSandboxProxyNamesTheRequestItCouldNotForward(t *testing.T) {
	logged := captureProxyLog(t)
	address := closedAddress(t)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/execs", nil)
	serveSandboxProxy(httptest.NewRecorder(), request, dialAddress(address), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/api/projects/p/sandboxes/s/execs"), "", sandboxAgentUnreachable)

	for _, want := range []string{
		"sandbox proxy: GET /api/projects/p/sandboxes/s/execs: http: proxy error: ",
		"(request body: none; request write: not finished)",
	} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log %q does not say %q", logged.String(), want)
		}
	}
}

// A route is logged as it went to the sandbox, escaped: a newline a caller
// put in it cannot start a line of its own.
func TestSandboxProxyLogsTheRouteEscaped(t *testing.T) {
	logged := captureProxyLog(t)
	address := closedAddress(t)

	target := sandboxruntime.HTTPURL(8080, "/x\nsandbox proxy: forged")
	serveSandboxProxy(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", nil), dialAddress(address), target, "", sandboxAgentUnreachable)

	if got := strings.Count(logged.String(), "\n"); got != 1 {
		t.Fatalf("log = %q, want one line", logged.String())
	}
	if !strings.Contains(logged.String(), "GET /x%0Asandbox%20proxy:%20forged: ") {
		t.Fatalf("log = %q, want the route escaped", logged.String())
	}
}

// A client that finishes sending on an upgraded exchange — stdin's end on an
// attach — still reads all the sandbox says after it: the proxy half-closes
// its connection to the sandbox rather than ending the exchange.
func TestSandboxProxyKeepsAnUpgradeOpenPastTheClientsHalfClose(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		sent, _ := io.ReadAll(buffered)
		_, _ = io.WriteString(conn, "after the end of "+string(sent))
	}))
	t.Cleanup(upstream.Close)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveSandboxProxy(w, r, dialAddress(upstream.Listener.Addr().String()), sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, "/attach"), "", sandboxAgentUnreachable)
	}))
	t.Cleanup(front.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(conn, "GET /attach HTTP/1.1\r\nHost: pool\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	_, _ = io.WriteString(conn, "stdin")
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read after the half-close: %v", err)
	}
	if string(got) != "after the end of stdin" {
		t.Fatalf("read %q after the half-close, want the sandbox's whole answer", got)
	}
}

// closedAddress is an address nothing listens on.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

// headerSignal is a response recorder that says when the answer's header has
// been written.
type headerSignal struct {
	*httptest.ResponseRecorder
	once    sync.Once
	written chan struct{}
}

func (h *headerSignal) WriteHeader(status int) {
	h.ResponseRecorder.WriteHeader(status)
	h.once.Do(func() { close(h.written) })
}

// proxyReadErrorLine is the line logged for the forwarded answer's failed
// read.
func proxyReadErrorLine(t *testing.T, logged *bytes.Buffer) string {
	t.Helper()
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, "ReverseProxy read error during body copy") {
			return line
		}
	}
	t.Fatalf("no read error logged; log = %q", logged.String())
	return ""
}

// The status poller learns of every edit of a sandbox's name, description and
// tags that is relayed, once the sandbox has answered, and of nothing else.
func TestARelayedMetaEditIsReported(t *testing.T) {
	answered := false
	status := http.StatusOK
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answered = true
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var edited []string
	publicKey, sign := testPoolTokenSigner(t)
	router, err := NewRouter(Config{
		Identity: Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:  newProxyTestRuntime(t, baseURL),
		MetaEdited: func(sandboxID string) {
			if !answered {
				t.Error("the edit was reported before the sandbox answered")
			}
			edited = append(edited, sandboxID)
		},
		ControlPlanePublicKey: publicKey,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	call := func(method, suffix, scope string) {
		t.Helper()
		answered = false
		req := httptest.NewRequestWithContext(t.Context(), method, "/api/project/project-1/pool/pool-1/sandboxes/sandbox-1"+suffix, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+sign("project-1", "pool-1", "sandbox-1", scope))
		req.Header.Set(sandboxAgentAuthorizationHeader, "Bearer sandbox-token")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != status {
			t.Fatalf("%s %s = %d, body = %s", method, suffix, resp.Code, resp.Body.String())
		}
	}
	call(http.MethodGet, "/execs", ScopeExecRead)
	if len(edited) != 0 {
		t.Errorf("a listing was reported as an edit of %v", edited)
	}
	call(http.MethodPatch, "/meta", ScopeExecWrite)
	status = http.StatusBadGateway
	call(http.MethodPatch, "/meta", ScopeExecWrite)
	if want := []string{"sandbox-1", "sandbox-1"}; !slices.Equal(edited, want) {
		t.Errorf("edits reported = %v, want %v", edited, want)
	}
}
