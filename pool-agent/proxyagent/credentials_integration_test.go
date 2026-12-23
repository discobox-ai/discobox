package proxyagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy"
	"github.com/discobox-ai/discobox/proxy/gateway"
)

// These drive the parts the unit tests cannot reach: a real proxy swapping a
// sentinel out of real traffic and holding it to its secret's routes, and a
// real mTLS listener deciding who the caller is from a certificate.

// startRoutedProxy runs the pool proxy over the resolver this package builds,
// with sentinel registered for sb-1 under routes, as SecretsFile would.
func startRoutedProxy(ctx context.Context, t *testing.T, controlPlaneURL, sentinel string, lists [][]secretroute.Route, configure func(*proxy.Config)) (*proxy.Server, proxy.ClientMaterial) {
	t.Helper()
	root := withTestRoot(t)
	if err := WriteResolveContext(root, testProjectID, testPoolID, controlPlaneURL, "tok"); err != nil {
		t.Fatalf("write resolve context: %v", err)
	}
	bundle, err := PrepareBundle(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatalf("prepare bundle: %v", err)
	}
	material, err := proxy.EnsureClientCertificate(bundle, "sb-1", PoolProxyURL, "", time.Hour, time.Minute)
	if err != nil {
		t.Fatalf("issue client certificate: %v", err)
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{sentinel}, Grants: map[string][]secretroute.Grant{sentinel: oneGrant(lists)}}}); err != nil {
		t.Fatalf("register sentinel: %v", err)
	}
	cfg := proxy.DefaultConfig()
	cfg.AllowLoopbackDestinations = true
	cfg.ListenAddress = "127.0.0.1:0"
	cfg.CertDir = bundle.Dir
	cfg.DatabaseDSN = filepath.Join(root.Dir(), testProjectID+"-audit.db")
	cfg.Recording.Enabled = false
	if configure != nil {
		configure(&cfg)
		for client, routes := range cfg.Gateways.Clients {
			if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, client, SandboxPolicy{Gateways: new(routes)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	resolver := newSecretResolver(root, testProjectID, testPoolID)
	server, err := proxy.NewServer(ctx, cfg, bundle, resolver)
	if err != nil {
		t.Fatalf("create proxy: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	policy := newPolicyPublisher(server, cfg, func(err error) { t.Errorf("apply proxy config: %v", err) })
	if err := policy.loadFile(root.ProxySecretsFile(testProjectID, testPoolID), resolver); err != nil {
		t.Fatalf("load policy file: %v", err)
	}
	go func() { _ = server.ListenAndServe() }()
	return server, material
}

// A sentinel is swapped on a request its secret's routes allow, and a request
// they refuse is answered by the proxy, never sent, and resolves nothing
// (ADR 26-10-02-924, ADR 26-10-27-880).
func TestASentinelIsHeldToItsRoutesOnRealTraffic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "ghp_SENTINELSENTINELSENTINELSENTINEL1"
	const realValue = "ghp_REALREALREALREALREALREALREALREAL12"

	var sawAuthorization []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
		}
		sawAuthorization = append(sawAuthorization, r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "ok")
	}))
	defer origin.Close()
	originHost := mustHostname(t, origin.URL)

	var resolves int
	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
		}
		var body resolveRequestBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		resolves++
		if body.Sentinel != sentinel || body.SandboxID != "sb-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		expiry := time.Now().Add(time.Hour)
		_ = json.NewEncoder(w).Encode(resolveResponseBody{Status: "approved", Value: realValue, ExpiresAt: &expiry})
	}))
	defer controlPlane.Close()

	server, material := startRoutedProxy(ctx, t, controlPlane.URL, sentinel, [][]secretroute.Route{{
		{Hosts: []string{originHost}, Paths: []string{"/repos"}},
	}}, nil)
	client := proxyClient(t, server, material)
	get := func(path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+sentinel)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxied request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if status := get("/repos"); status != http.StatusOK {
		t.Fatalf("allowed request = %d, want the upstream's 200", status)
	}
	// A servlet container drops a segment's ";" parameters before routing,
	// so each of these is /admin/users to it (#1537).
	for _, path := range []string{"/admin/users", "/admin;x/users", "/repos/..;/admin/users", "/repos/..%3B/admin/users"} {
		if status := get(path); status != http.StatusForbidden {
			t.Fatalf("blocked route at %s = %d, want the proxy's 403", path, status)
		}
	}
	if len(sawAuthorization) != 1 || sawAuthorization[0] != "/repos Bearer "+realValue {
		t.Fatalf("upstream saw %q, want only the allowed request, with the real credential", sawAuthorization)
	}
	if resolves != 1 {
		t.Fatalf("resolved %d times, want once: a refused request resolves nothing", resolves)
	}
}

// A fully qualified spelling of a host (`localhost.`) is the host: a route
// block on it holds, rather than the request falling through to an open `*`
// and carrying the real credential (#1538).
func TestATrailingDotHostIsHeldToTheHostsBlock(t *testing.T) {
	// The allowed request names the host undotted: whether `localhost.`
	// resolves at all is the machine's resolver's, not the proxy's.
	holdSpellingsToABlock(t, "localhost", []string{"localhost", "localhost.", "LOCALHOST."}, "localhost")
}

// An IPv4 address written in IPv6's mapped form is the IPv4 address: the
// proxy's dialer connects to it over IPv4, so a route block on the address
// holds for it rather than the request falling through to an open `*` and
// carrying the real credential (#1621). The allowed request is sent mapped,
// to show that spelling reaches the IPv4 origin.
func TestAMappedIPv4HostIsHeldToTheAddressesBlock(t *testing.T) {
	holdSpellingsToABlock(t, "127.0.0.1", []string{"127.0.0.1", "::ffff:127.0.0.1", "::ffff:7f00:1", "0:0:0:0:0:ffff:127.0.0.1"}, "::ffff:127.0.0.1")
}

// holdSpellingsToABlock runs the proxy over an open `*` and a block on
// blocked's /admin/**, and checks that a request to /admin/x under every one
// of spellings is refused by the proxy, while /repos at allowed reaches the
// origin with the real credential.
func holdSpellingsToABlock(t *testing.T, blocked string, spellings []string, allowed string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "ghp_SENTINELSENTINELSENTINELSENTINEL1"
	const realValue = "ghp_REALREALREALREALREALREALREALREAL12"

	var sawAuthorization []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
		}
		sawAuthorization = append(sawAuthorization, r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "ok")
	}))
	defer origin.Close()
	parsed, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := parsed.Port()

	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
		}
		expiry := time.Now().Add(time.Hour)
		_ = json.NewEncoder(w).Encode(resolveResponseBody{Status: "approved", Value: realValue, ExpiresAt: &expiry})
	}))
	defer controlPlane.Close()

	server, material := startRoutedProxy(ctx, t, controlPlane.URL, sentinel, [][]secretroute.Route{{
		{Hosts: []string{blocked}, Paths: []string{"/repos"}},
	}}, nil)
	client := proxyClient(t, server, material)
	get := func(host, path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+sentinel)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxied request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	for _, host := range spellings {
		if status := get(host, "/admin/x"); status != http.StatusForbidden {
			t.Errorf("GET %s/admin/x = %d, want the proxy's 403", host, status)
		}
	}
	if status := get(allowed, "/repos"); status != http.StatusOK {
		t.Fatalf("GET %s/repos = %d, want the upstream's 200 under *", allowed, status)
	}
	if len(sawAuthorization) != 1 || sawAuthorization[0] != "/repos Bearer "+realValue {
		t.Fatalf("upstream saw %q, want only the allowed request, with the real credential", sawAuthorization)
	}
}

// TestCredentialsEndpointIdentifiesTheSandboxByItsCertificate serves the real
// mTLS endpoint and proves the two things it exists to guarantee: a caller is
// whoever its certificate says, and it cannot claim to be another sandbox.
func TestCredentialsEndpointIdentifiesTheSandboxByItsCertificate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := withTestRoot(t)

	var sawSandboxIDs []string
	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
		}
		sawSandboxIDs = append(sawSandboxIDs, r.URL.Query().Get("sandboxId"))
		_ = json.NewEncoder(w).Encode(listCredentialsDoc{Credentials: []credentialDoc{{
			Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"},
			SecretID: "sec-1", GrantID: "grant-1",
		}}})
	}))
	defer controlPlane.Close()
	if err := WriteResolveContext(root, testProjectID, testPoolID, controlPlane.URL, "tok"); err != nil {
		t.Fatalf("write resolve context: %v", err)
	}

	bundle, err := PrepareBundle(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatalf("prepare bundle: %v", err)
	}
	material, err := proxy.EnsureClientCertificate(bundle, "sb-1", PoolProxyURL, "", time.Hour, time.Minute)
	if err != nil {
		t.Fatalf("issue client certificate: %v", err)
	}

	listener := listenLocal(t)
	go func() {
		_ = serveCredentialsOn(ctx, testLogger(), listener, bundle, newControlPlaneCredentials(root, testProjectID, testPoolID), root.ProxySecretsFile(testProjectID, testPoolID), nil, nil, nil)
	}()

	client := agentcreds.NewClient("https://"+listener.Addr().String(), agentcreds.WithHTTPClient(mtlsClient(t, bundle, material)))
	credentials, err := client.List(ctx, agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list over mTLS: %v", err)
	}
	if len(credentials) != 1 || credentials[0].EnvVar != "GITHUB_TOKEN" {
		t.Fatalf("credentials = %#v", credentials)
	}
	if len(sawSandboxIDs) != 1 || sawSandboxIDs[0] != "sb-1" {
		t.Fatalf("control plane was asked about %v, want the certificate's sandbox", sawSandboxIDs)
	}
}

// TestCredentialsEndpointRefusesAnUnknownCertificate proves the listener is
// the authorization boundary: without a certificate the CA signed, there is no
// caller at all.
func TestCredentialsEndpointRefusesAnUnknownCertificate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := withTestRoot(t)

	bundle, err := PrepareBundle(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatalf("prepare bundle: %v", err)
	}
	listener := listenLocal(t)
	go func() {
		_ = serveCredentialsOn(ctx, testLogger(), listener, bundle, newControlPlaneCredentials(root, testProjectID, testPoolID), root.ProxySecretsFile(testProjectID, testPoolID), nil, nil, nil)
	}()

	// A client that trusts the server but presents nothing of its own.
	caPEM, err := os.ReadFile(bundle.MTLSCAPath)
	if err != nil {
		t.Fatalf("read CA: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	anonymous := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:    pool,
		ServerName: ServerName,
		MinVersion: tls.VersionTLS12,
	}}, Timeout: 5 * time.Second}

	client := agentcreds.NewClient("https://"+listener.Addr().String(), agentcreds.WithHTTPClient(anonymous))
	if _, err := client.List(ctx, agentcreds.ListQuery{}); err == nil {
		t.Fatal("an unauthenticated caller listed credentials")
	}
}

func mustHostname(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed.Hostname()
}

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// mtlsClient dials the pool endpoint the way a sandbox's relay does: the
// server's own CA, and this sandbox's client keypair.
func mtlsClient(t *testing.T, bundle *proxy.CertificateBundle, material proxy.ClientMaterial) *http.Client {
	t.Helper()
	caPEM, err := os.ReadFile(bundle.MTLSCAPath)
	if err != nil {
		t.Fatalf("read CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("parse CA")
	}
	cert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client keypair: %v", err)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			TLSClientConfig: &tls.Config{
				RootCAs:      pool,
				Certificates: []tls.Certificate{cert},
				// The endpoint presents the pool proxy's name, which a sandbox
				// resolves through Docker DNS; here the address is loopback, so
				// the name has to be asserted rather than looked up.
				ServerName: ServerName,
				MinVersion: tls.VersionTLS12,
			},
		},
	}
}

// proxyClient routes requests through the running pool proxy over mTLS, the
// way the sandbox's egress bridge does.
func proxyClient(t *testing.T, server *proxy.Server, material proxy.ClientMaterial) *http.Client {
	t.Helper()
	addr := waitForProxyAddr(t, server)
	cert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client keypair: %v", err)
	}
	caPEM, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatalf("read CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("parse CA")
	}
	proxyURL, err := url.Parse("https://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:      pool,
				Certificates: []tls.Certificate{cert},
				ServerName:   "127.0.0.1",
				MinVersion:   tls.VersionTLS12,
			},
		},
	}
}

func waitForProxyAddr(t *testing.T, server *proxy.Server) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addr := server.Addr(); addr != nil {
			return addr.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("proxy never reported a listen address")
	return ""
}

// Actual built-in Claude metadata crosses the publication file, real resolver
// and proxy. The gateway is only a local observation origin: authorization
// still sees the original provider destination before the rewrite.
func TestClaudeManifestPolicyOnRealProxyTraffic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var manifest harness.ImageMetadata
	raw, err := os.ReadFile("../../harness/claude-code/image.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	var routes []secretroute.Route
	for _, s := range manifest.Harness.Secrets {
		if s.Name == "CLAUDE_CODE_OAUTH_TOKEN" {
			for _, r := range s.Routes {
				routes = append(routes, secretroute.Route(r))
			}
		}
	}
	if len(routes) == 0 {
		t.Fatal("Claude has no routes")
	}
	const sentinel = "sk-ant-oat01-SENTINELSENTINELSENTINEL"
	const value = "sk-ant-oat01-TESTVALUEFORINTEGRATION"
	var reached, resolved atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		reached.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+value {
			t.Error("upstream did not receive swapped value")
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer origin.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		resolved.Add(1)
		exp := time.Now().Add(time.Hour)
		_ = json.NewEncoder(w).Encode(resolveResponseBody{Status: "approved", Value: value, ExpiresAt: &exp})
	}))
	defer control.Close()
	server, material := startRoutedProxy(ctx, t, control.URL, sentinel, [][]secretroute.Route{routes}, func(cfg *proxy.Config) {
		cfg.Recording.Enabled = true
		cfg.Recording.BodyDir = t.TempDir()
		cfg.Recording.StreamDir = t.TempDir()
		cfg.Gateways.Clients = map[string][]gateway.Route{"sb-1": {gateway.Normalize(gateway.Route{Name: "test-origin", Match: "http://api.anthropic.com", Target: origin.URL})}}
	})
	client := proxyClient(t, server, material)
	for _, tc := range []struct {
		host   string
		status int
	}{{"api.anthropic.com", 200}, {"not-anthropic.example", 403}} {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+tc.host+"/v1/messages", nil)
		req.Header.Set("Authorization", "Bearer "+sentinel)
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: got %d: %s", tc.host, resp.StatusCode, body)
		}
	}
	if reached.Load() != 1 || resolved.Load() != 1 {
		t.Fatalf("upstream %d resolves %d: denied request escaped", reached.Load(), resolved.Load())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, e := server.ClientHTTPAudit(ctx, "sb-1", proxy.AuditQuery{})
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range rows {
			if row.Blocked && row.Status == 403 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no blocked audit entry")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
