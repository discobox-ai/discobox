package proxy

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
)

// fillBound reserves sandbox-1's room until a small request no longer fits, and
// leaves the room the rows of refused requests need. The refusal it ends on is
// counted, and its notice written.
func fillBound(t *testing.T, server *Server) {
	t.Helper()
	server.audit.ConfigureBound(256 << 10)
	for range 1000 {
		if _, ok := server.audit.AdmitHTTP(audit.HTTPEvent{ClientID: "sandbox-1", Method: http.MethodGet, URL: "http://h/"}, 1); !ok {
			return
		}
	}
	t.Fatal("the bound was never reached")
}

// waitForTrail waits until the server's queued rows are in the database and
// counted.
func waitForTrail(t *testing.T, server *Server) {
	t.Helper()
	last := server.audit.Bound("").Bytes
	for still := 0; still < 5; {
		time.Sleep(10 * time.Millisecond)
		now := server.audit.Bound("").Bytes
		if now == last && now.Total() > 0 {
			still++
		} else {
			still = 0
		}
		last = now
		if t.Context().Err() != nil {
			t.Fatal("the trail never settled")
		}
	}
}

// readAnswer is a response whose body has been read.
type readAnswer struct {
	StatusCode int
	Header     http.Header
}

func fetch(t *testing.T, client *http.Client, req *http.Request) (readAnswer, string) {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %.80s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return readAnswer{StatusCode: resp.StatusCode, Header: resp.Header}, string(body)
}

func newRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

type boundFixture struct {
	server *Server
	client *http.Client
	origin string
	dsn    string
	// hits counts what reached the origin, the pool host and the gate.
	hits atomic.Int32
}

// newBoundFixture is a proxy with every place a request can be answered from:
// an origin, the cache, a pool host, and the gate.
func newBoundFixture(t *testing.T) *boundFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := &boundFixture{}
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		switch r.URL.Path {
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "no")
		case "/cut":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "short")
		default:
			_, _ = io.WriteString(w, "ok")
		}
	})
	t.Cleanup(origin.Close)
	f.origin = origin.URL
	resolver := &countingGate{hits: &f.hits}
	resolver.host = "127.0.0.1"
	resolver.value = gatewayReal
	f.server, f.client = startSecretProxy(ctx, t, gatewaySentinel, resolver, func(cfg *Config) {
		f.dsn = cfg.DatabaseDSN
		cfg.Recording.MaxHeaderBytes = audit.DefaultHeaderBytes
		cfg.Secrets.GateHost = testGateHost
		cfg.PoolHosts = []PoolHostConfig{{Host: testAssetsHost, Upstream: origin.URL, ReadOnly: true}}
		cfg.Cache = CacheConfig{Enabled: true, Dir: t.TempDir(), MaxSizeBytes: 1 << 20, Patterns: []string{"/cached"}}
	})
	return f
}

type countingGate struct {
	stubResolver
	noGatewayHeaders
	hits *atomic.Int32
}

func (r *countingGate) Gate(context.Context, secrets.GateRequest) (secrets.GateAdmission, error) {
	r.hits.Add(1)
	return secrets.GateAdmission{}, errors.New("control plane reset the connection")
}

// A sandbox past its bound has every request refused with a 507 before anything
// is sent, wherever the request would have been answered from.
func TestRequestsPastTheAuditLimitAreAnswered507AndNotSent(t *testing.T) {
	f := newBoundFixture(t)
	if resp, body := fetch(t, f.client, newRequest(t, http.MethodGet, f.origin+"/cached", "")); resp.StatusCode != http.StatusOK {
		t.Fatalf("filling the cache = %d %q", resp.StatusCode, body)
	}
	waitForTrail(t, f.server)
	f.hits.Store(0)
	fillBound(t, f.server)

	for _, target := range []string{
		f.origin + "/", f.origin + "/cached", "http://" + testAssetsHost + "/bundle", "http://" + testGateHost + "/projects",
	} {
		resp, body := fetch(t, f.client, newRequest(t, http.MethodGet, target, ""))
		if resp.StatusCode != http.StatusInsufficientStorage || resp.Header.Get("X-Should-Retry") != "false" ||
			!strings.Contains(body, "this sandbox has reached its audit limit") {
			t.Fatalf("GET %s = %d %v %q, want a 507 not to be retried", target, resp.StatusCode, resp.Header, body)
		}
	}
	if hits := f.hits.Load(); hits != 0 {
		t.Fatalf("%d refused requests were sent", hits)
	}
	rows := waitForAuditRows(t, f.dsn, true, 5)
	var refused, notices int
	for _, row := range rows {
		switch {
		case row.Status == http.StatusInsufficientStorage && row.BlockedReason == auditLimitReason && !row.Admitted && !row.CacheHit:
			refused++
		case row.Status == 0 && strings.HasPrefix(row.BlockedReason, audit.AuditLimitReason):
			notices++
		default:
			t.Fatalf("row %+v", row)
		}
	}
	if refused != 4 || notices != 1 {
		t.Fatalf("%d refused rows and %d notices, want 4 and 1", refused, notices)
	}
	if status := f.server.audit.Bound("sandbox-1"); status.RefusedRequests != 5 {
		t.Fatalf("status %+v, want the 4 requests and fillBound's one", status)
	}

	// Room returned, the next request is sent.
	f.server.audit.ConfigureBound(DefaultMaxClientBytes)
	if resp, _ := fetch(t, f.client, newRequest(t, http.MethodGet, f.origin+"/", "")); resp.StatusCode != http.StatusOK {
		t.Fatalf("with room again = %d, want 200", resp.StatusCode)
	}
}

// git reads no body of a failed RPC, so its refusal takes git's own form, and is
// recorded with the status it carries.
func TestAuditLimitReachesGit(t *testing.T) {
	f := newBoundFixture(t)
	fillBound(t, f.server)
	req := newRequest(t, http.MethodPost, f.origin+"/repo.git/git-upload-pack", "0000")
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Accept", "application/x-git-upload-pack-result")
	resp, body := fetch(t, f.client, req)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "audit limit") ||
		resp.Header.Get("Content-Type") != "application/x-git-upload-pack-result" {
		t.Fatalf("git RPC = %d %q %q, want git's form", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if f.hits.Load() != 0 {
		t.Fatal("the refused RPC was sent")
	}
}

// Every way an exchange can end gives back the room its rows did not take. The
// bound here holds a few reservations and all of these rows, so room that one
// ending kept would soon refuse a request.
func TestEveryEndingGivesItsRoomBack(t *testing.T) {
	for name, request := range map[string]struct {
		method, path string
		status       int
	}{
		"answered":            {http.MethodGet, "/", http.StatusOK},
		"head":                {http.MethodHead, "/", http.StatusOK},
		"no content":          {http.MethodGet, "/empty", http.StatusNoContent},
		"rejected credential": {http.MethodPost, "/unauthorized", http.StatusUnauthorized},
		"cut short":           {http.MethodGet, "/cut", http.StatusOK},
		"cached":              {http.MethodGet, "/cached", http.StatusOK},
		"failed dial":         {http.MethodGet, "http://127.0.0.1:1/", http.StatusBadGateway},
		"gate failed":         {http.MethodGet, "http://" + testGateHost + "/", http.StatusBadGateway},
		"pool host":           {http.MethodGet, "http://" + testAssetsHost + "/", http.StatusOK},
		"pool host refused":   {http.MethodPost, "http://" + testAssetsHost + "/", http.StatusMethodNotAllowed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoundFixture(t)
			f.server.audit.ConfigureBound(256 << 10)
			target := request.path
			if strings.HasPrefix(target, "/") {
				target = f.origin + target
			}
			for i := range 15 {
				req := newRequest(t, request.method, target, "")
				req.Header.Set("Authorization", "Bearer "+gatewaySentinel)
				if resp, body := fetch(t, f.client, req); resp.StatusCode != request.status {
					t.Fatalf("request %d = %d %q, want %d", i, resp.StatusCode, body, request.status)
				}
			}
			if status := f.server.audit.Bound("sandbox-1"); status.RefusedRequests != 0 {
				t.Fatalf("status %+v", status)
			}
		})
	}
}

// The proxy answers these itself after it admitted the request: the origin's
// certificate is not trusted, or the credential was refused and no longer
// resolves for the retry.
func TestAnswersAfterAdmissionGiveTheirRoomBack(t *testing.T) {
	trust := newTrustFixture(t, "")
	trust.server.audit.ConfigureHeaderLimit(audit.DefaultHeaderBytes)
	trust.server.audit.ConfigureBound(256 << 10)
	for i := range 15 {
		resp, body := fetch(t, trust.clients["sandbox-1"], newRequest(t, http.MethodGet, trust.origin.URL, ""))
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("untrusted request %d = %d %q, want 502", i, resp.StatusCode, body)
		}
	}

	resolver := &downResolver{}
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		resolver.down.Store(true)
		w.WriteHeader(http.StatusUnauthorized)
	})
	t.Cleanup(origin.Close)
	server, client := startSecretProxy(t.Context(), t, gatewaySentinel, resolver, func(cfg *Config) {
		cfg.Recording.MaxHeaderBytes = audit.DefaultHeaderBytes
		cfg.Secrets.ResolveRetrySeconds = 1
	})
	server.audit.ConfigureBound(128 << 10) // each request reserves two rows of 24 KiB
	for i := range 4 {
		resolver.down.Store(false)
		req := newRequest(t, http.MethodPost, origin.URL, "body")
		req.Header.Set("Authorization", "Bearer "+gatewaySentinel)
		resp, body := fetch(t, client, req)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("unresolved retry %d = %d %q, want 503", i, resp.StatusCode, body)
		}
	}
}

// downResolver resolves a credential unless down is set.
type downResolver struct {
	stubResolver
	noGatewayHeaders
	down atomic.Bool
}

func (r *downResolver) Resolve(context.Context, secrets.ResolveRequest) (secrets.ResolveResult, error) {
	if r.down.Load() {
		return secrets.ResolveResult{}, errors.New("control plane reset the connection")
	}
	return secrets.ResolveResult{Value: gatewayReal, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// A passthrough CONNECT reserves its open and close rows before it dials, and is
// refused with a 507 when they do not fit.
func TestPassthroughPastTheAuditLimitIsRefusedBeforeTheDial(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})
	f.server.audit.ConfigureBound(1 << 20)
	client := f.passthroughClient(t, "sandbox-1")
	client.Transport.(*http.Transport).DisableKeepAlives = true // one tunnel for each request
	for range 5 {
		resp, err := getURL(t, client, f.origin.URL)
		if err != nil {
			t.Fatalf("GET through passthrough: %v", err)
		}
		_ = resp.Body.Close()
	}
	for _, row := range waitForTunnelRows(t, f.dsn, 10) {
		if !row.Admitted {
			t.Fatalf("tunnel row %+v is not counted as admitted", row)
		}
	}

	waitForTrail(t, f.server)
	fillBound(t, f.server)
	if resp, err := getURL(t, client, f.origin.URL); err == nil || !strings.Contains(err.Error(), "Insufficient Storage") {
		if err == nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("CONNECT past the limit = %v, want a 507", err)
	}
	blocked := waitForAuditRows(t, f.dsn, true, 2)
	if row := blocked[len(blocked)-1]; row.Status != http.StatusInsufficientStorage || row.BlockedReason != auditLimitReason || row.Tunnel.ID != "" {
		t.Fatalf("blocked row %+v", row)
	}
	if rows := readTunnelRows(t, f.dsn); len(rows) != 10 {
		t.Fatalf("%d tunnel rows, want the 10 from before", len(rows))
	}
}

func TestSOCKSPastTheAuditLimitIsRefused(t *testing.T) {
	ctx, server := identityTestServer(t)
	server.audit.ConfigureBound(1)
	client, _ := serveSOCKS(ctx, server, "192.0.2.1:1", sandbox1)
	if reply := socksConnectReply(t, client, "192.0.2.9"); reply != 2 {
		t.Fatalf("SOCKS reply = %d, want 2, not allowed", reply)
	}
}

// A method and URL longer than a row keeps whole are refused with a 414 and not
// sent, with the bound off as well, and as a CONNECT.
func TestLongRequestLineIsAnswered414AndNotSent(t *testing.T) {
	f := newBoundFixture(t)
	f.server.audit.ConfigureBound(0)
	fits := f.origin + "/" + strings.Repeat("u", audit.RequestLineBytes-len(f.origin)-len("/")-len(http.MethodGet))
	if resp, body := fetch(t, f.client, newRequest(t, http.MethodGet, fits, "")); resp.StatusCode != http.StatusOK {
		t.Fatalf("a request line of the limit = %d %q, want 200", resp.StatusCode, body)
	}
	f.hits.Store(0)
	resp, body := fetch(t, f.client, newRequest(t, http.MethodGet, fits+"u", ""))
	if resp.StatusCode != http.StatusRequestURITooLong || !strings.Contains(body, "16 KiB") {
		t.Fatalf("one byte more = %d %q, want a 414", resp.StatusCode, body)
	}
	if f.hits.Load() != 0 {
		t.Fatal("the refused request was sent")
	}
	blocked := waitForAuditRows(t, f.dsn, true, 1)
	if row := blocked[0]; row.Status != http.StatusRequestURITooLong || !row.RequestLineTruncated || len(row.Method)+len(row.URL) != audit.RequestLineBytes {
		t.Fatalf("row %d, truncated %v, %d bytes", row.Status, row.RequestLineTruncated, len(row.Method)+len(row.URL))
	}

	ctx, server := identityTestServer(t)
	conn, _ := serveHTTP(ctx, server, "192.0.2.1:1", sandbox1)
	host := strings.Repeat("h", audit.RequestLineBytes) + ":443"
	if status := requestStatus(t, conn, http.MethodConnect, host, host); status != http.StatusRequestURITooLong {
		t.Fatalf("a long CONNECT = %d, want 414", status)
	}
}

// The URL a gateway forwards to is recorded whole as well, so it is held to the
// same limit.
func TestLongForwardedURLIsAnswered414(t *testing.T) {
	resolver := &gatewayResolver{env: map[string]string{"DISCOBOX_GATEWAY_KEY": gatewayKey}}
	f := newGatewayFixture(t, resolver, func(cfg *Config) {
		route := cfg.Gateways.Clients["sandbox-1"][0]
		target, err := url.Parse(route.Target)
		if err != nil {
			t.Fatal(err)
		}
		target.Path = "/" + strings.Repeat("t", 4<<10)
		route.Target = target.String()
		cfg.Gateways.Clients["sandbox-1"][0] = gateway.Normalize(route)
	})
	status, body := f.send(t, "/v1/"+strings.Repeat("p", 14<<10))
	if status != http.StatusRequestURITooLong || !strings.Contains(body, "16 KiB") {
		t.Fatalf("status = %d %q, want 414", status, body)
	}
	if seen, provided := f.requests(); len(seen) != 0 || provided != 0 {
		t.Fatalf("gateway saw %d and provider %d requests, want none", len(seen), provided)
	}
}

// The setting left out is the default while rows expire, and no bound when they
// never do. A bound set by hand always applies, and zero turns it off.
func TestRecordingClientBound(t *testing.T) {
	size := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		name string
		cfg  RecordingConfig
		want int64
	}{
		{"default", RecordingConfig{Retention: time.Hour}, DefaultMaxClientBytes},
		{"rows never expire", RecordingConfig{}, 0},
		{"set", RecordingConfig{Retention: time.Hour, MaxClientBytes: size(5)}, 5},
		{"set though rows never expire", RecordingConfig{MaxClientBytes: size(5)}, 5},
		{"off", RecordingConfig{Retention: time.Hour, MaxClientBytes: size(0)}, 0},
	} {
		if got := tc.cfg.clientBound(); got != tc.want {
			t.Errorf("%s: bound = %d, want %d", tc.name, got, tc.want)
		}
	}
	cfg := Config{ListenAddress: "127.0.0.1:0", CertDir: "certs", DatabaseDSN: "audit.db", Recording: RecordingConfig{Enabled: true, QueueSize: 1, MaxClientBytes: size(-1)}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "max client bytes") {
		t.Fatalf("Validate() of a negative bound = %v", err)
	}
}

// A control API that does not answer 200 is an error, never a standing of zero.
func TestStandingReportsAFailedRead(t *testing.T) {
	served := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(served.Close)
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if standing, err := NewControlClient(served.URL, key, "project-1", "pool-1", nil).Standing(t.Context(), "sandbox-1"); err == nil {
		t.Fatalf("Standing() = %+v and no error", standing)
	}
}
