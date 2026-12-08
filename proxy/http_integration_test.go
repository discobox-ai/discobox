package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/wsrecord"
	"github.com/discobox-ai/discobox/proxy/bridge"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"github.com/discobox-ai/x/gormdb"
)

type stubResolver struct {
	noGatewayHeaders
	value string
	host  string
	// secretID is the secret every value is, as the control plane names it.
	secretID string
	// reports is where this resolver is told what the upstream made of its
	// value, for the tests that assert on it. Nil discards.
	reports *reportLog
	// deny, when set, is the reason every request is refused with; empty
	// allows them all. asked, when set, collects what the authorizer was
	// shown.
	deny  string
	asked *[]secrets.AuthorizeRequest
	// resolved, when set, counts the sentinels this resolver was asked to
	// resolve. A refused request must leave it at zero.
	resolved *atomic.Int64
	// raw is the value of each raw binding's sentinel the stub holds.
	raw map[string]secrets.RawResult
}

func TestMergeResponseBodyErrorRecordsUnexpectedEOF(t *testing.T) {
	if got := mergeResponseBodyError("", io.ErrUnexpectedEOF); got != "unexpected EOF" {
		t.Fatalf("mergeResponseBodyError() = %q, want unexpected EOF", got)
	}
	if got := mergeResponseBodyError("disk full", io.ErrUnexpectedEOF); got != "disk full; response read: unexpected EOF" {
		t.Fatalf("mergeResponseBodyError() with spool error = %q", got)
	}
	if got := mergeResponseBodyError("", io.EOF); got != "" {
		t.Fatalf("mergeResponseBodyError() recorded clean EOF as %q", got)
	}
}

// Report satisfies the resolver contract for the tests that do not care what
// the upstream made of the value; the ones that do use reportLog.
func (r stubResolver) Report(_ context.Context, req secrets.ReportRequest) error {
	if r.reports != nil {
		return r.reports.Report(context.Background(), req)
	}
	return nil
}

// Gate admits nothing: these tests have no gate host.
func (stubResolver) Gate(context.Context, secrets.GateRequest) (secrets.GateAdmission, error) {
	return secrets.GateAdmission{}, &secrets.GateRefusal{Reason: "no gate here"}
}

// ResolveRaw answers the raw value the stub holds for a sentinel, and denies
// any other.
func (r stubResolver) ResolveRaw(_ context.Context, req secrets.RawRequest) (secrets.RawResult, error) {
	if raw, ok := r.raw[req.Sentinel]; ok {
		return raw, nil
	}
	return secrets.RawResult{}, secrets.ErrDenied
}

func (r stubResolver) Authorize(_ context.Context, req secrets.AuthorizeRequest) (secrets.Verdict, error) {
	if r.asked != nil {
		*r.asked = append(*r.asked, req)
	}
	return secrets.Verdict{Allow: r.deny == "", Reason: r.deny}, nil
}

func (r stubResolver) Resolve(_ context.Context, req secrets.ResolveRequest) (secrets.ResolveResult, error) {
	if r.resolved != nil {
		r.resolved.Add(1)
	}
	if r.host != "" && req.Host != r.host {
		return secrets.ResolveResult{}, secrets.ErrDenied
	}
	return secrets.ResolveResult{Value: r.value, SecretID: r.secretID, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// A swapped request's row names the secret it spent (ADR 26-10-01-240), and
// never the credential.
func TestHTTPProxySecretSentinelSwapAndAudit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "sk-ant-oat01-SENTINELVALUE00000000000000000000"
	const realValue = "sk-ant-oat01-REALSECRETVALUE1234567890abcdefgh"

	var sawAuthorization string
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		sawAuthorization = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	originHost := originURL.Hostname()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording: RecordingConfig{
			Enabled:   true,
			QueueSize: 16,
		},
		Secrets: SecretsConfig{
			Clients: []SecretClient{{
				ClientID:  "sandbox-1",
				Sentinels: []string{sentinel},
			}},
		},
	}, prepared.Bundle, stubResolver{value: realValue, host: originHost, secretID: "sec_abc"})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	var closeOnce sync.Once
	closeServer := func() {
		closeOnce.Do(func() {
			if err := server.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for proxy shutdown")
			}
		})
	}
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if sawAuthorization != "Bearer "+realValue {
		t.Fatalf("upstream Authorization = %q, want swapped real value", sawAuthorization)
	}

	closeServer()

	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var exchange audit.HTTPExchange
	if err := pools.Read.Where("client_id = ?", "sandbox-1").First(&exchange).Error; err != nil {
		t.Fatalf("read audit exchange: %v", err)
	}
	if strings.Contains(exchange.RequestHeaders, realValue) {
		t.Fatalf("audit leaked real secret value: %s", exchange.RequestHeaders)
	}
	var headers map[string][]string
	if err := json.Unmarshal([]byte(exchange.RequestHeaders), &headers); err != nil {
		t.Fatalf("unmarshal request headers: %v", err)
	}
	if values := headers["Authorization"]; len(values) != 1 || values[0] != "[REDACTED]" {
		t.Fatalf("Authorization audit values = %#v, want [REDACTED]", values)
	}
	// And the secret it spent, never the sentinel.
	if exchange.SwappedSecretIDs != "sec_abc" {
		t.Fatalf("SwappedSecretIDs = %q, want sec_abc", exchange.SwappedSecretIDs)
	}
}

// A request its credential's routes do not allow is answered by the proxy and
// never sent, with the credential it would have carried going nowhere: not
// upstream, not into what the authorizer is shown, and not into the audit row
// that records the refusal.
//
// It is also never fetched. Authorization runs before resolution, so a
// refusal is a credential that stayed where it was rather than one that was
// retrieved and then withheld.
func TestHTTPProxyRouteRefusesASwappedRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "sk-ant-oat01-SENTINELVALUE00000000000000000000"
	const realValue = "sk-ant-oat01-REALSECRETVALUE1234567890abcdefgh"
	const reason = "this credential has no route to example.com/repos"

	reached := false
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	var asked []secrets.AuthorizeRequest
	var resolved atomic.Int64
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Secrets: SecretsConfig{Clients: []SecretClient{{
			ClientID:  "sandbox-1",
			Sentinels: []string{sentinel},
		}}},
	}, prepared.Bundle, stubResolver{value: realValue, host: originURL.Hostname(), deny: reason, asked: &asked, resolved: &resolved})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	var closeOnce sync.Once
	closeServer := func() {
		closeOnce.Do(func() {
			if err := server.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for proxy shutdown")
			}
		})
	}
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, origin.URL+"/repos/org/repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// A JSON client (gh) shows an error's message field, never a text body.
	var refusal struct {
		Message string `json:"message"`
	}
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Content-Type") != "application/json" ||
		json.Unmarshal(body, &refusal) != nil || refusal.Message != "blocked by proxy: "+reason {
		t.Fatalf("response = %d %s %q, want 403 with a JSON message carrying the refusal's reason", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if reached {
		t.Fatal("a refused request reached the upstream")
	}

	if len(asked) != 1 {
		t.Fatalf("asked about %d requests, want 1", len(asked))
	}
	shown := asked[0]
	if shown.ClientID != "sandbox-1" || shown.Method != http.MethodDelete ||
		len(shown.Sentinels) != 1 || shown.Sentinels[0] != sentinel {
		t.Fatalf("the authorizer was shown %+v, want the sandbox, the method, and the sentinel it carried", shown)
	}
	if got := shown.Header.Get("Authorization"); got != "Bearer "+sentinel {
		t.Fatalf("the authorizer saw Authorization %q, want the sentinel and never the credential", got)
	}
	if got := resolved.Load(); got != 0 {
		t.Fatalf("a refused request resolved %d credentials, want none fetched at all", got)
	}

	closeServer()
	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var exchanges []audit.HTTPExchange
	if err := pools.Read.Where("client_id = ?", "sandbox-1").Find(&exchanges).Error; err != nil {
		t.Fatalf("read audit exchanges: %v", err)
	}
	blocked := 0
	for _, exchange := range exchanges {
		row, err := json.Marshal(exchange)
		if err != nil {
			t.Fatalf("marshal audit row: %v", err)
		}
		if strings.Contains(string(row), realValue) {
			t.Fatalf("audit leaked the real secret value: %s", row)
		}
		if exchange.Blocked {
			blocked++
			if exchange.BlockedReason != "route: "+reason || exchange.Status != http.StatusForbidden {
				t.Fatalf("blocked row = %+v, want the route's reason and a 403", exchange)
			}
		}
	}
	if len(exchanges) != 1 || blocked != 1 {
		t.Fatalf("audit rows = %d (%d blocked), want the refusal recorded once", len(exchanges), blocked)
	}
}

// A request the proxy refuses is its own answer, recorded once as blocked. The
// response path must not record it a second time as an ordinary 403, which
// would read as the upstream having refused it.
func TestHTTPProxyRecordsAHostItRefusesOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reached := false
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Allowlist:                 AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"only.allowed.example.com"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || reached {
		t.Fatalf("status = %d, reached = %v; want the proxy to refuse it", resp.StatusCode, reached)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe() error = %v", err)
	}

	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var exchanges []audit.HTTPExchange
	if err := pools.Read.Where("client_id = ?", "sandbox-1").Find(&exchanges).Error; err != nil {
		t.Fatalf("read audit exchanges: %v", err)
	}
	if len(exchanges) != 1 || !exchanges[0].Blocked || exchanges[0].BlockedReason != "host denied" {
		t.Fatalf("audit rows = %+v, want the refusal recorded once, as blocked", exchanges)
	}
}

// A host not written in ASCII is refused before any policy reads it, in an
// absolute-form request line and in a CONNECT, whatever the allow list holds.
// Policy reads one as Go's transport maps it for a direct dial (`１２７.0.0.1`
// is 127.0.0.1, `ｅxample.com` is example.com), but net/http hands an upstream
// proxy its plain punycode (`xn--xample-hy68a.com`, a name anyone can
// register), so an entry for example.com would admit a request that reaches
// another host. net/http takes the host of an absolute-form request or a
// CONNECT from its request line, not from the ASCII Host header (#2491).
func TestHTTPProxyRefusesAHostNotWrittenInASCII(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reached atomic.Int32
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		_, _ = io.WriteString(w, "origin")
	})
	defer origin.Close()
	originURL, _ := url.Parse(origin.URL)
	port := originURL.Port()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		// One client may fill only half the queue: room for every refusal
		// below, so none is dropped before its row is read.
		Recording: RecordingConfig{Enabled: true, QueueSize: 64},
		Allowlist: AllowlistConfig{Clients: map[string][]string{
			"sandbox-1": {"*", "127.0.0.1", "example.com"},
		}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	send := func(method, line, host string) int {
		t.Helper()
		conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", method, line, host); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
		if err != nil {
			t.Fatalf("%s %s: %v", method, line, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status := send(http.MethodGet, "http://127.0.0.1:"+port+"/x", "127.0.0.1:"+port); status != http.StatusOK {
		t.Fatalf("GET http://127.0.0.1:%s = %d, want 200 from the origin", port, status)
	}
	spellings := []string{"１２７.0.0.1", "127。0。0。1", "127.0.0.１", "ｅxample.com", "ＥＸＡＭＰＬＥ.com", "example。com", "bücher.example.com"}
	for _, host := range spellings {
		if status := send(http.MethodGet, "http://"+host+":"+port+"/x", "127.0.0.1:"+port); status != http.StatusBadRequest {
			t.Errorf("GET http://%s:%s = %d, want 400", host, port, status)
		}
		if status := send(http.MethodConnect, host+":"+port, "127.0.0.1:"+port); status != http.StatusBadRequest {
			t.Errorf("CONNECT %s:%s = %d, want 400", host, port, status)
		}
	}
	if n := reached.Load(); n != 1 {
		t.Fatalf("origin reached %d times, want once, by the ASCII request", n)
	}

	if err := server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe() error = %v", err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var refused int64
	if err := pools.Read.Model(&audit.HTTPExchange{}).Where("client_id = ? AND blocked AND blocked_reason = ?", "sandbox-1", nonASCIIHostReason).Count(&refused).Error; err != nil {
		t.Fatalf("read audit exchanges: %v", err)
	}
	if want := int64(2 * len(spellings)); refused != want {
		t.Fatalf("%d refusals audited as %q, want %d", refused, nonASCIIHostReason, want)
	}
}

func TestHTTPProxyAnswersADeniedHostWithAJSONMessageNamingIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Allowlist:                 AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"only.allowed.example.com"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	defer func() {
		_ = server.Close()
		<-errCh
	}()
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// A JSON client (gh) shows an error's message field, never a text body.
	var refusal struct {
		Message string `json:"message"`
	}
	// The policy judges a host by its name, so the refusal names that, not
	// the port.
	host := req.URL.Hostname()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Content-Type") != "application/json" ||
		json.Unmarshal(body, &refusal) != nil || !strings.HasPrefix(refusal.Message, "blocked by proxy: host denied: ") ||
		!strings.Contains(refusal.Message, host) {
		t.Fatalf("response = %d %s %q, want 403 with a JSON message naming the refused host %s and why", resp.StatusCode, resp.Header.Get("Content-Type"), body, host)
	}
}

func TestHTTPProxySecretSentinelDeniedForOtherHost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "sk-ant-oat01-SENTINELVALUE00000000000000000000"
	const realValue = "sk-ant-oat01-REALSECRETVALUE1234567890abcdefgh"

	var sawAuthorization string
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		sawAuthorization = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Secrets: SecretsConfig{
			Clients: []SecretClient{{ClientID: "sandbox-1", Sentinels: []string{sentinel}}},
		},
	}, prepared.Bundle, stubResolver{value: realValue, host: "only.allowed.example.com"})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(func() { _ = server.Close(); <-errCh })
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if sawAuthorization != "Bearer "+sentinel {
		t.Fatalf("upstream Authorization = %q, want unswapped sentinel (host denied)", sawAuthorization)
	}
}

func TestHTTPProxyCapturesFullBodies(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const requestBody = "request body with full payload"
	const responseBody = "response body with full payload"
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if string(got) != requestBody {
			http.Error(w, "unexpected request body", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, responseBody)
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	bodyDir := filepath.Join(dir, "bodies")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording: RecordingConfig{
			Enabled:   true,
			QueueSize: 16,
			BodyDir:   bodyDir,
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	closeServer := closeProxyServer(t, server, errCh)
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin.URL, strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	gotResponse, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(gotResponse) != responseBody {
		t.Fatalf("response status/body = %d %q", resp.StatusCode, gotResponse)
	}

	exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND method = ?", "sandbox-1", http.MethodPost)
	if exchange.RequestBodyBytes != int64(len(requestBody)) || exchange.ResponseBodyBytes != int64(len(responseBody)) {
		t.Fatalf("body bytes request=%d response=%d", exchange.RequestBodyBytes, exchange.ResponseBodyBytes)
	}
	if exchange.RequestBodyFormat != audit.BodyFormatRaw || exchange.ResponseBodyFormat != audit.BodyFormatRaw {
		t.Fatalf("body formats request=%q response=%q", exchange.RequestBodyFormat, exchange.ResponseBodyFormat)
	}
	assertSpoolFile(t, filepath.Join(bodyDir, filepath.FromSlash(exchange.RequestBodyFile)), requestBody)
	assertSpoolFile(t, filepath.Join(bodyDir, filepath.FromSlash(exchange.ResponseBodyFile)), responseBody)

	for _, tc := range []struct {
		path string
		want string
	}{
		{path: "request-body", want: requestBody},
		{path: "response-body", want: responseBody},
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/audit/http/"+exchange.ID.String()+"/"+tc.path+"?client_id=sandbox-1", nil)
		rec := httptest.NewRecorder()
		server.ControlHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("control %s status = %d body=%q", tc.path, rec.Code, rec.Body.String())
		}
		if rec.Body.String() != tc.want {
			t.Fatalf("control %s body = %q", tc.path, rec.Body.String())
		}
	}

	// The same bodies through ControlClient, the reader the pool agent relays
	// with: a scoped read of the owning sandbox streams them, another sandbox's
	// scope reads them as not found.
	control := httptest.NewServer(server.ControlHandler())
	defer control.Close()
	_, readerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := NewControlClient(control.URL, readerKey, "", "", nil)
	for artifact, want := range map[string]string{AuditArtifactRequestBody: requestBody, AuditArtifactResponseBody: responseBody} {
		opened, err := reader.OpenHTTPArtifact(ctx, "sandbox-1", exchange.ID, artifact)
		if err != nil {
			t.Fatalf("OpenHTTPArtifact(%s) error = %v", artifact, err)
		}
		got, err := io.ReadAll(opened.Body)
		opened.Body.Close()
		if err != nil || string(got) != want || opened.Format != audit.BodyFormatRaw {
			t.Fatalf("OpenHTTPArtifact(%s) = %q format %q, %v; want the recorded body", artifact, got, opened.Format, err)
		}
		if _, err := reader.OpenHTTPArtifact(ctx, "sandbox-2", exchange.ID, artifact); !errors.Is(err, ErrAuditArtifactNotFound) {
			t.Fatalf("OpenHTTPArtifact(%s) scoped to another sandbox = %v, want not found", artifact, err)
		}
	}

	// The other half of the narrowing chain: the middleware pins client_id to
	// the token's sandbox, and this is what that pinning buys — a client_id
	// naming another sandbox does not reach the spooled body, it 404s. Without
	// it, narrowing would be pinning a parameter nothing enforced.
	for _, artifact := range []string{"request-body", "response-body"} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet,
			"/audit/http/"+exchange.ID.String()+"/"+artifact+"?client_id=sandbox-2", nil)
		rec := httptest.NewRecorder()
		server.ControlHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s for another sandbox: status = %d body=%q, want 404", artifact, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), requestBody) || strings.Contains(rec.Body.String(), responseBody) {
			t.Fatalf("%s for another sandbox leaked a spooled body: %q", artifact, rec.Body.String())
		}
	}
}

// TestHTTPProxyRecordsCachedResponseBodyByReference is ADR 26-10-08-698 §1: a
// response the cache stores or serves is recorded as a reference to the cache
// entry rather than spooled beside it, reads back through the control API all
// the same, and reads as reclaimed once the cache has let the entry go.
func TestHTTPProxyRecordsCachedResponseBodyByReference(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const responseBody = "cached response body"
	var originHits int
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		originHits++
		_, _ = io.WriteString(w, responseBody)
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	bodyDir := filepath.Join(dir, "bodies")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Cache: CacheConfig{
			Enabled:      true,
			Dir:          filepath.Join(dir, "cache"),
			MaxSizeBytes: 1024 * 1024,
			Patterns:     []string{"/cached"},
		},
		Recording: RecordingConfig{
			Enabled:   true,
			QueueSize: 16,
			BodyDir:   bodyDir,
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	closeServer := closeProxyServer(t, server, errCh)
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/cached", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Get() error = %v", err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if resp.StatusCode != http.StatusOK || string(got) != responseBody {
			t.Fatalf("response status/body = %d %q", resp.StatusCode, got)
		}
	}
	if originHits != 1 {
		t.Fatalf("originHits = %d, want 1", originHits)
	}

	for _, column := range []string{"cache_stored", "cache_hit"} {
		exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND "+column+" = ?", "sandbox-1", true)
		if exchange.ResponseBodyFormat != audit.BodyFormatCache || exchange.ResponseBodyFile != "" ||
			exchange.ResponseBodyBytes != int64(len(responseBody)) || exchange.ResponseBodyError != "" {
			t.Fatalf("%s row body = format %q file %q bytes %d error %q, want a %d-byte reference to the cache",
				column, exchange.ResponseBodyFormat, exchange.ResponseBodyFile, exchange.ResponseBodyBytes, exchange.ResponseBodyError, len(responseBody))
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/audit/http/"+exchange.ID.String()+"/response-body?client_id=sandbox-1", nil)
		rec := httptest.NewRecorder()
		server.ControlHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != responseBody {
			t.Fatalf("control response-body for the %s row = %d %q, want the cached body", column, rec.Code, rec.Body.String())
		}
	}
	// Neither exchange wrote a copy of its own.
	if entries, err := os.ReadDir(filepath.Join(bodyDir, "bodies", "sandbox-1")); err == nil && len(entries) > 0 {
		t.Fatalf("body spool holds %d files, want none for cached responses", len(entries))
	}

	// The cache bounds itself: once the entry is gone the row still says the
	// body was recorded, and the read answers that it was reclaimed.
	if err := os.RemoveAll(filepath.Join(dir, "cache")); err != nil {
		t.Fatal(err)
	}
	exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND cache_hit = ?", "sandbox-1", true)
	control := httptest.NewServer(server.ControlHandler())
	defer control.Close()
	_, readerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := NewControlClient(control.URL, readerKey, "", "", nil)
	if _, err := reader.OpenHTTPArtifact(ctx, "sandbox-1", exchange.ID, AuditArtifactResponseBody); !errors.Is(err, ErrAuditArtifactReclaimed) {
		t.Fatalf("OpenHTTPArtifact() after eviction = %v, want reclaimed", err)
	}
}

func TestHTTPProxyUpgradeAudit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	originErrCh := make(chan error, 1)
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "missing upgrade", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		buf := make([]byte, 10)
		if _, err := io.ReadFull(rw, buf); err != nil {
			originErrCh <- err
			return
		}
		originErrCh <- nil
		_, _ = rw.WriteString("\x81\x04pong")
		_ = rw.Flush()
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16, StreamDir: filepath.Join(dir, "streams")},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	closeServer := closeProxyServer(t, server, errCh)
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
	reader := bufio.NewReader(conn)
	_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.URL, originURL.Host)
	if err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if _, err := conn.Write([]byte("\x81\x84\x01\x02\x03\x04qkmc")); err != nil {
		t.Fatalf("write upgraded bytes: %v", err)
	}
	got := make([]byte, 6)
	if _, err := io.ReadFull(reader, got); err != nil {
		select {
		case originErr := <-originErrCh:
			t.Fatalf("read upgraded bytes: %v; origin read: %v", err, originErr)
		default:
		}
		t.Fatalf("read upgraded bytes: %v", err)
	}
	if string(got) != "\x81\x04pong" {
		t.Fatalf("upgrade response = %q", got)
	}
	_ = conn.Close()
	exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND upgrade = ?", "sandbox-1", true)
	if exchange.UpgradeType != "websocket" {
		t.Fatalf("UpgradeType = %q", exchange.UpgradeType)
	}
	if exchange.UpgradeC2SBytes < 4 || exchange.UpgradeS2CBytes < 4 {
		t.Fatalf("upgrade bytes c2s=%d s2c=%d", exchange.UpgradeC2SBytes, exchange.UpgradeS2CBytes)
	}
	if exchange.StreamFile == "" || exchange.StreamFormat != wsrecord.Format {
		t.Fatalf("stream metadata file=%q format=%q", exchange.StreamFile, exchange.StreamFormat)
	}
	streamPath := filepath.Join(dir, "streams", filepath.FromSlash(exchange.StreamFile))
	streamBytes, err := os.ReadFile(streamPath)
	if err != nil {
		t.Fatal(err)
	}
	spool := bytes.NewReader(streamBytes)
	if err := wsrecord.ReadHeader(spool); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ping", "pong"} {
		record, err := wsrecord.Read(spool)
		if err != nil || record.Opcode != wsrecord.Text || string(record.Payload) != want {
			t.Fatalf("message=%v err=%v want=%s", record, err, want)
		}
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/audit/http/"+exchange.ID.String()+"/stream?client_id=sandbox-1", nil)
	rec := httptest.NewRecorder()
	server.ControlHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("control stream status = %d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), streamBytes) {
		t.Fatal("control stream response did not match spool file")
	}

	// Same row, another sandbox: a 404 here is scoping, not a missing spool.
	// The fetch above proves the stream is there and readable, so this is the
	// stream half of the narrowing chain — the body routes are pinned the same
	// way in TestHTTPProxyCapturesFullBodies.
	scoped := httptest.NewRequestWithContext(ctx, http.MethodGet, "/audit/http/"+exchange.ID.String()+"/stream?client_id=sandbox-2", nil)
	scopedRec := httptest.NewRecorder()
	server.ControlHandler().ServeHTTP(scopedRec, scoped)
	if scopedRec.Code != http.StatusNotFound {
		t.Fatalf("stream for another sandbox: status = %d body=%q, want 404", scopedRec.Code, scopedRec.Body.String())
	}
	if bytes.Contains(scopedRec.Body.Bytes(), streamBytes) {
		t.Fatalf("stream for another sandbox leaked the spool: %q", scopedRec.Body.String())
	}
}

func TestLocalForwarderHTTPToWorkerProxy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	worker, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording: RecordingConfig{
			Enabled:   true,
			QueueSize: 16,
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	workerErrCh := make(chan error, 1)
	go func() {
		workerErrCh <- worker.ListenAndServe()
	}()
	closeWorker := closeProxyServer(t, worker, workerErrCh)
	t.Cleanup(closeWorker)
	workerAddr := waitForAddr(t, worker)

	clientMaterial := prepared.Clients["sandbox-1"]
	local, err := bridge.New(ctx, bridge.Config{
		ListenAddress: "127.0.0.1:0",
		Pool: bridge.DialConfig{
			URL:            "https://" + workerAddr.String(),
			MTLSCAPath:     clientMaterial.MTLSCAPath,
			ClientCertPath: clientMaterial.ClientCertPath,
			ClientKeyPath:  clientMaterial.ClientKeyPath,
		},
	})
	if err != nil {
		t.Fatalf("bridge.New() error = %v", err)
	}
	localErrCh := make(chan error, 1)
	go func() {
		localErrCh <- local.ListenAndServe()
	}()
	closeLocal := closeLocalForwarder(t, local, localErrCh)
	t.Cleanup(closeLocal)
	localAddr := waitForLocalForwarderAddr(t, local)

	proxyURL, err := url.Parse("http://" + localAddr.String())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Get() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	closeLocal()
	closeWorker()

	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var exchange audit.HTTPExchange
	if err := pools.Read.Where("client_id = ?", "sandbox-1").First(&exchange).Error; err != nil {
		t.Fatalf("read audit exchange: %v", err)
	}
	if exchange.Status != http.StatusOK {
		t.Fatalf("audit status = %d", exchange.Status)
	}
}

// portProbeUserAgent is how the sandbox-agent's port probe names itself
// (`sandbox-agent/ports/probe.go`).
const portProbeUserAgent = "discobox-sandbox-agent (port probe)"

// TestHTTPProxyUpgradeEarlyClientBytes pins the bytes a client sends in the
// same write as its upgrade request.
//
// net/http parses the request with a bufio.Reader, so anything that arrives in
// the same segment is already in that buffer when the handler runs. goproxy
// before v1.9.2 hijacked the connection and threw that reader away, then
// relayed from the raw connection, so those bytes reached nobody: the origin
// waited for a request it would never see and the client for an answer to it.
// goproxy replays them since v1.9.2 (elazarl/goproxy#805); this pins it.
//
// TestHTTPProxyUpgradeAudit exercises the same path but writes after reading
// the 101, so it only fails when the scheduler puts the client's write first.
// That made it a ten-minute CI hang roughly one run in two and it passes every
// time locally. This one sends both in one write, so it fails every time.
func TestHTTPProxyUpgradeEarlyClientBytes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	originErrCh := make(chan error, 1)
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(rw, buf); err != nil {
			originErrCh <- err
			return
		}
		originErrCh <- nil
		_, _ = rw.WriteString("pong")
		_ = rw.Flush()
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)

	conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
	// A deadline rather than the package timeout: the failure this pins is a
	// hang, and a hang that waits for `go test` to give up costs ten minutes
	// and ends in a panic for the whole test binary.
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	// The whole point: one write carrying the request and the first payload.
	request := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.URL, originURL.Host)
	if _, err := conn.Write(append([]byte(request), []byte("ping")...)); err != nil {
		t.Fatalf("write upgrade request and payload: %v", err)
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusSwitchingProtocols)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(reader, got); err != nil {
		select {
		case originErr := <-originErrCh:
			t.Fatalf("read reply: %v; the origin's own read: %v", err, originErr)
		default:
		}
		t.Fatalf("read reply: %v (the origin never saw the payload sent with the request)", err)
	}
	if string(got) != "pong" {
		t.Fatalf("reply = %q, want \"pong\"", got)
	}
}

// ignoringPortProbe answers the sandbox-agent's port probe itself rather than
// passing it to the handler: every port that starts listening on the machine is
// asked `HEAD /` once, and this repository is worked on inside a sandbox, so a
// test that counts or records what reached its upstream would otherwise be
// counting a request the proxy never sent.
func ignoringPortProbe(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == portProbeUserAgent {
			return
		}
		handler(w, r)
	}
}

// newOrigin is an upstream for a test to point the proxy at.
func newOrigin(handler http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(ignoringPortProbe(handler))
}

// newTLSOrigin is the same for an upstream the proxy has to MITM. HTTP/2 is off
// so these tests exercise the HTTP/1.1 leg; grpc_integration_test.go covers h2.
func newTLSOrigin(handler http.HandlerFunc) *httptest.Server {
	origin := httptest.NewUnstartedServer(ignoringPortProbe(handler))
	origin.EnableHTTP2 = false
	origin.StartTLS()
	return origin
}

func waitForAddr(t *testing.T, server *Server) net.Addr {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addr := server.Addr(); addr != nil {
			return addr
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for proxy address")
	return nil
}

func waitForLocalForwarderAddr(t *testing.T, forwarder *bridge.Forwarder) net.Addr {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addr := forwarder.Addr(); addr != nil {
			return addr
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for local forwarder address")
	return nil
}

func waitForHTTPExchange(t *testing.T, dsn, query string, args ...any) audit.HTTPExchange {
	t.Helper()
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	defer func() {
		if err := pools.Close(); err != nil {
			t.Errorf("close audit db: %v", err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var exchange audit.HTTPExchange
		result := pools.Read.Where(query, args...).Limit(1).Find(&exchange)
		if result.Error != nil {
			t.Fatalf("read audit exchange: %v", result.Error)
		}
		if result.RowsAffected > 0 {
			return exchange
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for audit exchange")
	return audit.HTTPExchange{}
}

func closeProxyServer(t *testing.T, server *Server, errCh <-chan error) func() {
	t.Helper()
	var closeOnce sync.Once
	return func() {
		closeOnce.Do(func() {
			if err := server.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for proxy shutdown")
			}
		})
	}
}

func closeLocalForwarder(t *testing.T, forwarder *bridge.Forwarder, errCh <-chan error) func() {
	t.Helper()
	var closeOnce sync.Once
	return func() {
		closeOnce.Do(func() {
			if err := forwarder.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for local forwarder shutdown")
			}
		})
	}
}

func mtlsHTTPClient(t *testing.T, addr string, material ClientMaterial) *http.Client {
	t.Helper()
	clientCert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client certificate: %v", err)
	}
	caBytes, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatalf("read mTLS CA: %v", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caBytes) {
		t.Fatal("failed to parse mTLS CA")
	}
	proxyURL, err := url.Parse("https://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
		},
	}}
}

func assertSpoolFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read spool file %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("spool file %s = %q, want %q", path, got, want)
	}
}

func dialProxyMTLS(ctx context.Context, t *testing.T, addr string, material ClientMaterial) net.Conn {
	t.Helper()
	clientCert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client certificate: %v", err)
	}
	caBytes, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatalf("read mTLS CA: %v", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caBytes) {
		t.Fatal("failed to parse mTLS CA")
	}
	dialer := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	return conn
}

func TestHTTPProxySecretSwapOverMITM(t *testing.T) {
	// The assertion needs the request to reach the handler, which writes the
	// audit row. On Windows the MITM leg fails before that, so no row is
	// written and there is nothing to assert against. The proxy itself only
	// ever runs on Linux.
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "sk-proj-SENTINEL0000000000000000000000000000000000"
	const realValue = "sk-proj-REALVALUE1111111111111111111111111111111111"

	var sawAuth string
	origin := newTLSOrigin(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	originHost := originURL.Hostname()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Secrets: SecretsConfig{
			Clients: []SecretClient{{ClientID: "sandbox-1", Sentinels: []string{sentinel}}},
		},
	}, prepared.Bundle, stubResolver{value: realValue, host: originHost})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	// The self-signed test origin would be rejected by the proxy's verifying
	// upstream transport; trust it so the round-trip completes and the swap is
	// observable at the origin and in the audit trail.
	server.http.proxy.Tr = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test origin is self-signed
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(func() { _ = server.Close(); <-errCh })
	addr := waitForAddr(t, server)

	// Client trusts both the mTLS CA (proxy) and the MITM CA (intercepted origin),
	// and presents the sandbox client certificate.
	material := prepared.Clients["sandbox-1"]
	clientCert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client cert: %v", err)
	}
	pool := x509.NewCertPool()
	for _, p := range []string{material.MTLSCAPath, material.MITMCAPath} {
		pem, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read CA %s: %v", p, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatalf("parse CA %s", p)
		}
	}
	proxyURL, _ := url.Parse("https://" + addr.String())
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"http/1.1"},
		},
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	// The swap runs in the request handler before the upstream send, so it is
	// verified through the audit trail even if the round trip fails. If the
	// request does complete, the origin must have received the swapped real
	// value.
	if resp, doErr := client.Do(req); doErr == nil {
		_ = resp.Body.Close()
		if sawAuth != "Bearer "+realValue {
			t.Fatalf("origin saw %q, want swapped real value", sawAuth)
		}
	}

	// The exchange is recorded once goproxy has finished copying the response
	// body, which can be after the client has read it; wait for the row rather
	// than closing the server on a request still being finished.
	exchange := waitForHTTPExchange(t, filepath.Join(dir, "audit.db"), "method = ?", http.MethodGet)
	if exchange.ClientID != "sandbox-1" {
		t.Fatalf("MITM'd request client_id = %q, want sandbox-1 (identity must reach MITM'd requests)", exchange.ClientID)
	}
	var headers map[string][]string
	if err := json.Unmarshal([]byte(exchange.RequestHeaders), &headers); err != nil {
		t.Fatalf("unmarshal request headers: %v", err)
	}
	if v := headers["Authorization"]; len(v) != 1 || v[0] != "[REDACTED]" {
		t.Fatalf("Authorization audit = %#v, want [REDACTED] (swap engaged)", v)
	}
	if strings.Contains(exchange.RequestHeaders, sentinel) || strings.Contains(exchange.RequestHeaders, realValue) {
		t.Fatalf("audit leaked secret material: %s", exchange.RequestHeaders)
	}
}

// Git sends a credential as `Authorization: Basic base64(user:password)`, so a
// sentinel traveling that way is invisible to a literal scan. The upstream
// must receive the real credential inside the re-encoded blob, and the audit
// must hold neither the real value nor its encoding.
func TestHTTPProxySecretSentinelSwapInBasicAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "ghp_SENTINELVALUE0000000000000000000000"
	const realValue = "ghp_REALSECRETVALUE1234567890abcdefghij"
	basic := func(password string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+password))
	}

	var sawAuthorization string
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		sawAuthorization = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Secrets: SecretsConfig{
			Clients: []SecretClient{{ClientID: "sandbox-1", Sentinels: []string{sentinel}}},
		},
	}, prepared.Bundle, stubResolver{value: realValue, host: originURL.Hostname()})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	var closeOnce sync.Once
	closeServer := func() {
		closeOnce.Do(func() {
			if err := server.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for proxy shutdown")
			}
		})
	}
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	client := mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basic(sentinel))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if sawAuthorization != basic(realValue) {
		t.Fatalf("upstream Authorization = %q, want %q", sawAuthorization, basic(realValue))
	}

	closeServer()

	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var exchange audit.HTTPExchange
	if err := pools.Read.Where("client_id = ?", "sandbox-1").First(&exchange).Error; err != nil {
		t.Fatalf("read audit exchange: %v", err)
	}
	if strings.Contains(exchange.RequestHeaders, realValue) {
		t.Fatalf("audit leaked real secret value: %s", exchange.RequestHeaders)
	}
	if strings.Contains(exchange.RequestHeaders, basic(realValue)) {
		t.Fatalf("audit leaked encoded secret value: %s", exchange.RequestHeaders)
	}
	var headers map[string][]string
	if err := json.Unmarshal([]byte(exchange.RequestHeaders), &headers); err != nil {
		t.Fatalf("unmarshal request headers: %v", err)
	}
	if values := headers["Authorization"]; len(values) != 1 || values[0] != "[REDACTED]" {
		t.Fatalf("Authorization audit values = %#v, want [REDACTED]", values)
	}
}

// A response that cannot carry a body — a 304, a 204, the answer to a HEAD —
// must reach the client with nothing after its headers. Anything written there
// stays on the kept-alive connection and is read as the start of the next
// response, which is how a warm cargo cache broke: every revalidation came back
// 304, and the request after it failed with "Invalid status line".
func TestHTTPProxyBodilessResponsesKeepTheConnectionInSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var cachedNoContentFetches atomic.Int32
	origin := newTLSOrigin(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/not-modified":
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
		case "/no-content":
			w.WriteHeader(http.StatusNoContent)
		case "/not-modified-chunked", "/no-content-chunked":
			// RFC 9112 §6.1 lets a 304 carry the Transfer-Encoding its 200 would
			// have, still with no body; net/http will not write one, so the
			// head goes out by hand. It says nothing of Connection: a close
			// there would close the client's tunnel too (RFC 9112 §9.6),
			// and this test is about the requests after it on that tunnel.
			// The origin connection closes anyway, once the head is out.
			status := "304 Not Modified"
			if r.URL.Path == "/no-content-chunked" {
				status = "204 No Content"
			}
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 " + status + "\r\nTransfer-Encoding: chunked\r\n\r\n")
			_ = rw.Flush()
		case "/head-chunked":
			// The GET this HEAD describes would be chunked; the HEAD says so and
			// carries nothing.
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
			_ = rw.Flush()
		case "/head":
			w.Header().Set("Content-Length", "4")
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, "body")
			}
		case "/cached-no-content":
			cachedNoContentFetches.Add(1)
			_, _ = io.WriteString(w, "done")
		default:
			_, _ = io.WriteString(w, "done")
		}
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	// A 204 the cache stored before it kept only 200s, written as the cache
	// wrote it then: the cache directory outlives an upgrade. A hit always
	// replays 200, so this entry must not be served. Startup deletes it, because
	// it does not record the length of its body, and the request goes to the
	// origin with the connection kept in sync.
	cacheDir := filepath.Join(dir, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleKey := originURL.Host + "/cached-no-content"
	staleSum := sha256.Sum256([]byte(staleKey))
	staleName := filepath.Join(cacheDir, hex.EncodeToString(staleSum[:]))
	if err := os.WriteFile(staleName, []byte(`{"StatusCode":204,"Headers":{},"CachedAt":"2026-01-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed stored 204: %v", err)
	}
	if err := os.WriteFile(staleName+".meta", []byte(staleKey), 0o600); err != nil {
		t.Fatalf("seed stored 204's sidecar: %v", err)
	}
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Cache: CacheConfig{
			Enabled:      true,
			Dir:          cacheDir,
			MaxSizeBytes: 1024 * 1024,
			Patterns:     []string{"/cached-no-content"},
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	server.http.proxy.Tr = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test origin is self-signed
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)

	material := prepared.Clients["sandbox-1"]
	conn := dialProxyMTLS(ctx, t, addr.String(), material)
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", originURL.Host, originURL.Host); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	connectReader := bufio.NewReader(conn)
	connectResp, err := http.ReadResponse(connectReader, nil)
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	_ = connectResp.Body.Close()
	if connectResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", connectResp.StatusCode)
	}

	mitmCA, err := os.ReadFile(material.MITMCAPath)
	if err != nil {
		t.Fatalf("read MITM CA: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(mitmCA) {
		t.Fatal("parse MITM CA")
	}
	tunnel := tls.Client(conn, &tls.Config{
		RootCAs:    roots,
		ServerName: originURL.Hostname(),
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	})
	reader := bufio.NewReader(tunnel)

	exchange := func(method, path, extra string) (int, http.Header, bool) {
		t.Helper()
		if _, err := fmt.Fprintf(tunnel, "%s %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", method, path, originURL.Host, extra); err != nil {
			t.Fatalf("%s %s: write: %v", method, path, err)
		}
		req := &http.Request{Method: method}
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatalf("%s %s: read response: %v (the previous response left bytes on the connection)", method, path, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("%s %s: read body: %v", method, path, err)
		}
		if len(body) > 0 && (method == http.MethodHead || resp.StatusCode == http.StatusNotModified || resp.StatusCode == http.StatusNoContent) {
			t.Fatalf("%s %s: body = %q, want none", method, path, body)
		}
		return resp.StatusCode, resp.Header, resp.Close
	}

	if status, _, _ := exchange(http.MethodGet, "/not-modified", "If-None-Match: \"v1\"\r\n"); status != http.StatusNotModified {
		t.Fatalf("GET /not-modified status = %d, want 304", status)
	}
	if status, _, _ := exchange(http.MethodGet, "/no-content", ""); status != http.StatusNoContent {
		t.Fatalf("GET /no-content status = %d, want 204", status)
	}
	if status, _, _ := exchange(http.MethodGet, "/not-modified-chunked", ""); status != http.StatusNotModified {
		t.Fatalf("GET /not-modified-chunked status = %d, want 304", status)
	}
	if status, _, _ := exchange(http.MethodGet, "/no-content-chunked", ""); status != http.StatusNoContent {
		t.Fatalf("GET /no-content-chunked status = %d, want 204", status)
	}
	if status, _, _ := exchange(http.MethodGet, "/cached-no-content", ""); status != http.StatusOK {
		t.Fatalf("GET /cached-no-content status = %d, want the origin's 200 in place of the stored 204", status)
	}
	if n := cachedNoContentFetches.Load(); n != 1 {
		t.Fatalf("origin fetches of /cached-no-content = %d, want 1: the stored 204 must be a miss", n)
	}
	if _, _, closing := exchange(http.MethodHead, "/head-chunked", ""); closing {
		t.Fatal("HEAD /head-chunked closed the connection; a HEAD's transfer coding describes its GET and must pass through")
	}
	if _, header, _ := exchange(http.MethodHead, "/head", ""); header.Get("Content-Length") != "4" {
		t.Fatalf("HEAD /head Content-Length = %q, want 4 (the length of the GET it describes)", header.Get("Content-Length"))
	}

	// The request that broke: the next one on the same connection.
	if _, err := fmt.Fprintf(tunnel, "GET /after HTTP/1.1\r\nHost: %s\r\n\r\n", originURL.Host); err != nil {
		t.Fatalf("GET /after: write: %v", err)
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("GET /after: read response: %v (a bodiless response before it left bytes on the connection)", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("GET /after: read body: %v", err)
	}
	if string(body) != "done" {
		t.Fatalf("GET /after body = %q, want \"done\"", body)
	}

	// The HEAD relayed no body, whatever length it announced.
	head := waitForHTTPExchange(t, filepath.Join(dir, "audit.db"), "method = ?", http.MethodHead)
	if head.ResponseBytes != 0 {
		t.Fatalf("HEAD audit ResponseBytes = %d, want 0", head.ResponseBytes)
	}
}

// tunnelOrigin records what the origin behind a tunnel saw.
type tunnelOrigin struct {
	mu   sync.Mutex
	seen []tunnelOriginRequest
}

type tunnelOriginRequest struct {
	method string
	host   string
	path   string
	tls    bool
	auth   string
	body   string
}

func (o *tunnelOrigin) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	o.mu.Lock()
	o.seen = append(o.seen, tunnelOriginRequest{
		method: r.Method, host: r.Host, path: r.URL.Path, tls: r.TLS != nil,
		auth: r.Header.Get("Authorization"), body: string(body),
	})
	o.mu.Unlock()
	_, _ = io.WriteString(w, "ok "+r.URL.Path)
}

func (o *tunnelOrigin) requests() []tunnelOriginRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]tunnelOriginRequest(nil), o.seen...)
}

// startTunnelProxy starts a proxy whose upstream transport sends every dial
// to origin, so a CONNECT to any name and port reaches it. It returns the
// proxy's address and the sandbox's client material.
func startTunnelProxy(ctx context.Context, t *testing.T, origin *url.URL, resolver stubResolver, sentinel string) (net.Addr, ClientMaterial) {
	t.Helper()
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	cfg := Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
	}
	if sentinel != "" {
		cfg.Secrets = SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", Sentinels: []string{sentinel}}}}
	}
	server, err := NewServer(ctx, cfg, prepared.Bundle, resolver)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	var dialer net.Dialer
	server.http.proxy.Tr = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, origin.Host)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test origin is self-signed
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	return waitForAddr(t, server), prepared.Clients["sandbox-1"]
}

// openTunnel sends CONNECT authority over mTLS and returns the tunnel once the
// proxy has answered 200.
func openTunnel(ctx context.Context, t *testing.T, addr net.Addr, material ClientMaterial, authority string) net.Conn {
	t.Helper()
	conn := dialProxyMTLS(ctx, t, addr.String(), material)
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: zig/0.15.2 (std.http)\r\n\r\n", authority, authority); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	// The proxy's 200 is a bare status line. Its version echoes the request's
	// and its reason phrase differs by path, so read it a byte at a time up to
	// the blank line, leaving nothing of the tunnel buffered away.
	var head []byte
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		var b [1]byte
		if _, err := io.ReadFull(conn, b[:]); err != nil {
			t.Fatalf("read CONNECT response after %q: %v", head, err)
		}
		head = append(head, b[0])
	}
	if !strings.HasPrefix(string(head), "HTTP/1.1 200 ") {
		t.Fatalf("CONNECT response = %q, want HTTP/1.1 200", head)
	}
	return conn
}

type tunnelExchange struct {
	conn   io.Writer
	reader *bufio.Reader
}

// expectRefusedInTunnel sends raw on a tunnel and wants it refused: a 400
// from the proxy, or the tunnel closed unanswered, which is how goproxy refuses
// a request line it can make no URL of before any handler runs.
func expectRefusedInTunnel(t *testing.T, conn net.Conn, method, raw string) {
	t.Helper()
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write %q: %v", raw, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	switch {
	case err == nil:
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q in a tunnel = %d, want 400 or the tunnel closed", raw, resp.StatusCode)
		}
	case !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF):
		t.Errorf("%q in a tunnel: %v, want 400 or the tunnel closed", raw, err)
	}
}

func (x tunnelExchange) do(t *testing.T, method, raw string) (int, string) {
	t.Helper()
	if _, err := io.WriteString(x.conn, raw); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(x.reader, &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// Zig's HTTP client opens a CONNECT tunnel to :443 and then speaks plaintext
// HTTP inside it. The proxy answers it in plaintext and speaks TLS to the
// origin, for every request on the kept-alive connection, a chunked upload
// included (git smart-HTTP's POST /git-upload-pack).
func TestTunnelUpgradesPlaintextHTTPTo443(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var origin tunnelOrigin
	server := newTLSOrigin(origin.handler)
	defer server.Close()
	originURL, _ := url.Parse(server.URL)
	addr, material := startTunnelProxy(ctx, t, originURL, stubResolver{}, "")

	conn := openTunnel(ctx, t, addr, material, "deps.example.test:443")
	x := tunnelExchange{conn: conn, reader: bufio.NewReader(conn)}

	if status, body := x.do(t, http.MethodGet, "GET /pkg.tar.gz HTTP/1.1\r\nHost: deps.example.test\r\nUser-Agent: zig/0.15.2 (std.http)\r\n\r\n"); status != http.StatusOK || body != "ok /pkg.tar.gz" {
		t.Fatalf("tunneled plaintext GET to :443 = %d %q, want 200 \"ok /pkg.tar.gz\"", status, body)
	}
	if status, body := x.do(t, http.MethodGet, "GET /info/refs HTTP/1.1\r\nHost: deps.example.test:443\r\n\r\n"); status != http.StatusOK || body != "ok /info/refs" {
		t.Fatalf("second GET on the kept-alive tunnel = %d %q, want 200", status, body)
	}
	if status, body := x.do(t, http.MethodPost, "POST /git-upload-pack HTTP/1.1\r\nHost: deps.example.test\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n"); status != http.StatusOK || body != "ok /git-upload-pack" {
		t.Fatalf("chunked POST on the kept-alive tunnel = %d %q, want 200", status, body)
	}
	// A Host naming another port does not move the request off the tunnel's:
	// it still goes to :443, over TLS.
	if status, body := x.do(t, http.MethodGet, "GET /other-port HTTP/1.1\r\nHost: deps.example.test:80\r\n\r\n"); status != http.StatusOK || body != "ok /other-port" {
		t.Fatalf("GET naming Host :80 in a :443 tunnel = %d %q, want 200", status, body)
	}

	seen := origin.requests()
	if len(seen) != 4 {
		t.Fatalf("origin saw %d requests, want 4: %+v", len(seen), seen)
	}
	for _, r := range seen {
		if !r.tls {
			t.Fatalf("origin saw %s %s in plaintext, want TLS", r.method, r.path)
		}
	}
	if seen[2].body != "hello world" {
		t.Fatalf("origin saw POST body %q, want \"hello world\"", seen[2].body)
	}
}

// A plaintext tunnel to any port but 443 is plaintext HTTP end to end.
func TestTunnelKeepsPlaintextHTTPToOtherPorts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var origin tunnelOrigin
	server := newOrigin(origin.handler)
	defer server.Close()
	originURL, _ := url.Parse(server.URL)
	addr, material := startTunnelProxy(ctx, t, originURL, stubResolver{}, "")

	conn := openTunnel(ctx, t, addr, material, "plain.example.test:8080")
	x := tunnelExchange{conn: conn, reader: bufio.NewReader(conn)}
	if status, _ := x.do(t, http.MethodGet, "GET /x HTTP/1.1\r\nHost: plain.example.test:8080\r\n\r\n"); status != http.StatusOK {
		t.Fatalf("tunneled plaintext GET to :8080 = %d, want 200", status)
	}
	if seen := origin.requests(); len(seen) != 1 || seen[0].tls {
		t.Fatalf("origin saw %+v, want one plaintext request", seen)
	}
}

// A request line that names no URL — "PRI *", an HTTP/2 preface the proxy did
// not take for one — is refused, and the proxy goes on serving: it once
// dereferenced the missing URL in a goroutine with no recover, which took the
// whole pool proxy down with it. goproxy now drops such a line itself, closing
// the tunnel unanswered, where it used to hand it on for the proxy to answer
// 400; either is a refusal.
func TestTunnelRefusesARequestWithNoURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var origin tunnelOrigin
	server := newOrigin(origin.handler)
	defer server.Close()
	originURL, _ := url.Parse(server.URL)
	addr, material := startTunnelProxy(ctx, t, originURL, stubResolver{}, "")

	conn := openTunnel(ctx, t, addr, material, "plain.example.test:8080")
	expectRefusedInTunnel(t, conn, "PRI", "PRI * HTTP/2.0\r\n\r\nnot the rest of a preface\r\n\r\n")

	conn = openTunnel(ctx, t, addr, material, "plain.example.test:8080")
	x := tunnelExchange{conn: conn, reader: bufio.NewReader(conn)}
	if status, _ := x.do(t, http.MethodGet, "GET /x HTTP/1.1\r\nHost: plain.example.test:8080\r\n\r\n"); status != http.StatusOK {
		t.Fatalf("GET after the refused request = %d, want 200", status)
	}
	if seen := origin.requests(); len(seen) != 1 || seen[0].path != "/x" {
		t.Fatalf("origin saw %+v, want only GET /x", seen)
	}
}

// The destination of a tunneled request is the CONNECT authority, so that is
// the host policy must judge it by. A Host header naming another host would
// have the proxy swap in a credential bound to that host and send it to the
// tunnel's. The proxy refuses it, whether the tunnel is TLS or plaintext.
func TestTunnelRefusesAHostOtherThanTheConnectAuthority(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	const sentinel = "ghp_SENTINELVALUE0000000000000000000000"
	const realValue = "ghp_REALVALUE11111111111111111111111111"

	for _, tc := range []struct {
		name      string
		authority string
		wrap      func(t *testing.T, conn net.Conn, material ClientMaterial) net.Conn
	}{
		{name: "tls", authority: "attacker.example.test:443", wrap: mitmTunnel("attacker.example.test")},
		{name: "plaintext", authority: "attacker.example.test:443", wrap: func(_ *testing.T, conn net.Conn, _ ClientMaterial) net.Conn { return conn }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var origin tunnelOrigin
			server := newTLSOrigin(origin.handler)
			defer server.Close()
			originURL, _ := url.Parse(server.URL)
			addr, material := startTunnelProxy(ctx, t, originURL, stubResolver{value: realValue, host: "github.example.test"}, sentinel)

			conn := tc.wrap(t, openTunnel(ctx, t, addr, material, tc.authority), material)
			x := tunnelExchange{conn: conn, reader: bufio.NewReader(conn)}
			status, _ := x.do(t, http.MethodGet, "GET /user HTTP/1.1\r\nHost: github.example.test\r\nAuthorization: Bearer "+sentinel+"\r\n\r\n")
			for _, r := range origin.requests() {
				if strings.Contains(r.auth, realValue) {
					t.Fatalf("origin behind %s received the credential bound to github.example.test", tc.authority)
				}
			}
			if status != http.StatusMisdirectedRequest {
				t.Fatalf("tunnel to %s with Host github.example.test = %d, want 421", tc.authority, status)
			}
		})
	}
}

func mitmTunnel(serverName string) func(t *testing.T, conn net.Conn, material ClientMaterial) net.Conn {
	return func(t *testing.T, conn net.Conn, material ClientMaterial) net.Conn {
		t.Helper()
		mitmCA, err := os.ReadFile(material.MITMCAPath)
		if err != nil {
			t.Fatalf("read MITM CA: %v", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(mitmCA) {
			t.Fatal("parse MITM CA")
		}
		return tls.Client(conn, &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	}
}

// A tunneled request names the tunnel's host however its Host spells it: in
// another case, with a trailing dot, with or without the port, or an IPv6
// literal with its brackets and no port, as clients send for the default port.
func TestConnectTunnelMatchesHostsAsPolicyDoes(t *testing.T) {
	for _, tc := range []struct {
		authority, host string
		misdirected     bool
	}{
		{authority: "deps.example.test:443", host: "deps.example.test"},
		{authority: "deps.example.test:443", host: "Deps.Example.Test.:443"},
		{authority: "deps.example.test:8443", host: "deps.example.test:8443"},
		{authority: "[2001:db8::1]:443", host: "[2001:db8::1]"},
		{authority: "[2001:db8::1]:443", host: "[2001:DB8::1]:443"},
		{authority: "deps.example.test:443", host: "github.example.test", misdirected: true},
		{authority: "[2001:db8::1]:443", host: "[2001:db8::2]", misdirected: true},
	} {
		tunnel := &connectTunnel{authority: tc.authority}
		req := &http.Request{Host: tc.host, URL: &url.URL{Scheme: "https", Host: tc.authority, Path: "/"}}
		if got := tunnel.misdirected(req); got != tc.misdirected {
			t.Errorf("tunnel %s, Host %q: misdirected = %v, want %v", tc.authority, tc.host, got, tc.misdirected)
		}
	}
}

// Only a plaintext request for port 443 is upgraded: an absolute-form request
// in a :443 tunnel goes to the tunnel's port unless it names another, and one
// that names another port stays plaintext.
func TestConnectTunnelUpgradesOnlyPort443(t *testing.T) {
	tunnel := &connectTunnel{authority: "deps.example.test:443"}
	for _, tc := range []struct {
		url      string
		upgraded bool
	}{
		{url: "http://deps.example.test:443/pkg", upgraded: true},
		{url: "http://deps.example.test:0443/pkg", upgraded: true},
		{url: "http://deps.example.test/pkg", upgraded: true},
		{url: "http://deps.example.test:80/pkg"},
		{url: "https://deps.example.test:443/pkg"},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		req := &http.Request{URL: u}
		if got := tunnel.upgrade(req); got != tc.upgraded {
			t.Errorf("%s: upgraded = %v, want %v", tc.url, got, tc.upgraded)
		}
	}
}

// A port that is not written as its number is refused before any policy
// reads it: in the CONNECT that opens a tunnel, and in a tunneled request's
// Host or absolute URL. Go dials h:0443 as h:443, so a rule comparing the
// string (a gateway's origin, a trust pin, the tunnel's TLS upgrade) would
// read another port and be stepped around, with the credential swapped in.
// goproxy itself closes the tunnel on a Host whose port does not parse
// (":+443"), since it builds the request's URL from it; that refuses it too.
func TestProxyRefusesAPortNotWrittenAsItsNumber(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	const sentinel = "ghp_SENTINELVALUE0000000000000000000000"
	const realValue = "ghp_REALVALUE11111111111111111111111111"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var origin tunnelOrigin
	server := newTLSOrigin(origin.handler)
	defer server.Close()
	originURL, _ := url.Parse(server.URL)
	addr, material := startTunnelProxy(ctx, t, originURL, stubResolver{value: realValue, host: "github.example.test"}, sentinel)

	for _, authority := range []string{"github.example.test:0443", "github.example.test:00443", "github.example.test:+443", "github.example.test:"} {
		conn := dialProxyMTLS(ctx, t, addr.String(), material)
		if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		_ = conn.Close()
		if err != nil {
			t.Fatalf("CONNECT %s: %v", authority, err)
		}
		_ = resp.Body.Close()
		// net/http answers a CONNECT line whose URL does not parse (`:+443`)
		// itself, before the handler: refused either way.
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("CONNECT %s = %d, want 400", authority, resp.StatusCode)
		}
	}

	for _, raw := range []string{
		"GET /user HTTP/1.1\r\nHost: github.example.test:0443\r\nAuthorization: Bearer " + sentinel + "\r\n\r\n",
		"GET /user HTTP/1.1\r\nHost: github.example.test:\r\nAuthorization: Bearer " + sentinel + "\r\n\r\n",
		"GET http://github.example.test:0443/user HTTP/1.1\r\nHost: github.example.test\r\nAuthorization: Bearer " + sentinel + "\r\n\r\n",
	} {
		conn := openTunnel(ctx, t, addr, material, "github.example.test:443")
		x := tunnelExchange{conn: conn, reader: bufio.NewReader(conn)}
		if status, _ := x.do(t, http.MethodGet, raw); status != http.StatusBadRequest {
			t.Errorf("%q in a tunnel to :443 = %d, want 400", raw, status)
		}
	}
	// A Host port goproxy cannot parse never reaches the handler: goproxy
	// closes the tunnel on it, and no row is written.
	expectRefusedInTunnel(t, openTunnel(ctx, t, addr, material, "github.example.test:443"), http.MethodGet,
		"GET /user HTTP/1.1\r\nHost: github.example.test:+443\r\nAuthorization: Bearer "+sentinel+"\r\n\r\n")
	// Over HTTP/2 the authority is the :authority pseudo-header, which goproxy
	// makes the request's URL host and Host before the same handler.
	tunnel := openTunnel(ctx, t, addr, material, "github.example.test:443")
	mitmCA, err := os.ReadFile(material.MITMCAPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(mitmCA) {
		t.Fatal("parse MITM CA")
	}
	tlsConn := tls.Client(tunnel, &tls.Config{RootCAs: roots, ServerName: "github.example.test", MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if proto := tlsConn.ConnectionState().NegotiatedProtocol; proto != "h2" {
		t.Fatalf("negotiated %q, want h2", proto)
	}
	var h2Only http.Protocols
	h2Only.SetHTTP2(true)
	h2 := &http.Transport{
		Protocols: &h2Only,
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return tlsConn, nil
		},
	}
	defer h2.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.example.test:0443/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	resp, err := h2.RoundTrip(req)
	if err != nil {
		t.Fatalf("h2 request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf(":authority github.example.test:0443 over h2 = %d, want 400", resp.StatusCode)
	}

	if seen := origin.requests(); len(seen) != 0 {
		t.Fatalf("origin saw %+v, want nothing", seen)
	}
}

// noGatewayHeaders completes a test resolver for the tests that configure no
// gateway: it answers that the environment sets nothing.
type noGatewayHeaders struct{}

func (noGatewayHeaders) ResolveGatewayHeaders(context.Context, GatewayHeadersRequest) (map[string]string, error) {
	return nil, nil
}

func (stubResolver) BodyPlaces(context.Context, secrets.PlacesRequest) []string   { return nil }
func (stubResolver) InspectsMessages(context.Context, secrets.PlacesRequest) bool { return false }

// Close must not close the audit recorder while a MITM'd request is still
// being served: the exchange is recorded when goproxy finishes the response
// body, on a goroutine of its own, and it has to land.
func TestCloseWaitsForInFlightMITMExchange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("goproxy's MITM leg fails before the handler runs on Windows")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	release := make(chan struct{})
	origin := newTLSOrigin(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "rest")
	})
	defer origin.Close()

	dir := t.TempDir()
	dsn := filepath.Join(dir, "audit.db")
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dsn,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	server.http.proxy.Tr = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test origin is self-signed
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	material := prepared.Clients["sandbox-1"]
	clientCert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client cert: %v", err)
	}
	pool := x509.NewCertPool()
	for _, p := range []string{material.MTLSCAPath, material.MITMCAPath} {
		pem, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read CA %s: %v", p, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatalf("parse CA %s", p)
		}
	}
	proxyURL, _ := url.Parse("https://" + addr.String())
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"http/1.1"},
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/in-flight", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	// The MITM'd request is now mid-body: the client has the first bytes and
	// the origin holds the rest.
	first := make([]byte, len("first"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read first bytes: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()
	// Let the response finish while Close is waiting on it. Close may instead
	// cut it short: when goproxy is still writing to the client as Close
	// closes the connection, the write fails and the exchange ends there.
	// Either way its row has to land.
	time.Sleep(500 * time.Millisecond)
	close(release)
	if err := <-closed; err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	<-errCh

	// Give a late record the time to be counted as dropped, so the failure
	// says what happened to it.
	deadline := time.Now().Add(2 * time.Second)
	for server.audit.Drops("").Dropped == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if dropped := server.audit.Drops("").Dropped; dropped != 0 {
		t.Errorf("audit dropped %d event(s) after Close, want 0", dropped)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	defer pools.Close()
	var count int64
	if err := pools.Read.Model(&audit.HTTPExchange{}).Where("url LIKE ?", "%/in-flight").Count(&count).Error; err != nil {
		t.Fatalf("count exchanges: %v", err)
	}
	if count != 1 {
		t.Fatalf("http_exchanges rows for the in-flight request = %d, want 1", count)
	}
}

// Close must not close the audit recorder before a plain-HTTP upgrade cut by
// shutdown records its row: goproxy relays the upgrade in the handler of a
// hijacked connection, and the row is written when the relay's last
// direction ends, which can be after the handler returns.
func TestCloseRecordsAnUpgradeItCuts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		// Hold the upgraded stream open until the proxy ends it.
		_, _ = io.Copy(io.Discard, rw)
	})
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16, StreamDir: filepath.Join(dir, "streams")},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
	defer conn.Close()
	reader := bufio.NewReader(conn)
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", origin.URL, originURL.Host); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	if err := server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	<-errCh
	if dropped := server.audit.Drops("").Dropped; dropped != 0 {
		t.Errorf("audit dropped %d event(s) at Close, want 0", dropped)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	defer pools.Close()
	var count int64
	if err := pools.Read.Model(&audit.HTTPExchange{}).Where("upgrade = ?", true).Count(&count).Error; err != nil {
		t.Fatalf("count upgrade rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("upgrade rows = %d, want 1", count)
	}
}

// A CONNECT to a host the client's egress denies is answered, not hung up on:
// the program behind it sees a 403 that says why, as a plain request does.
func TestHTTPProxyAnswersADeniedConnectWithTheReason(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Allowlist:                 AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"only.allowed.example.com"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	defer closeProxyServer(t, server, errCh)()
	addr := waitForAddr(t, server)

	conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := fmt.Fprint(conn, "CONNECT example.org:443 HTTP/1.1\r\nHost: example.org:443\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v; want a 403 naming the reason, not a closed connection", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "denied") {
		t.Fatalf("CONNECT response = %d %q, want 403 saying the host is denied", resp.StatusCode, body)
	}
}

func TestRetiredWarmBuildCertificateCannotUseTheProxy(t *testing.T) {
	ctx := t.Context()
	const id = "snapshot_warm-test"
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{Dir: filepath.Join(dir, "certs"), ServerHosts: []string{"127.0.0.1"}, ClientIDs: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ctx, Config{ListenAddress: "127.0.0.1:0", AllowLoopbackDestinations: true, CertDir: prepared.Bundle.Dir, DatabaseDSN: filepath.Join(dir, "audit.db")}, prepared.Bundle, stubResolver{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, done))
	client := mtlsHTTPClient(t, waitForAddr(t, server).String(), prepared.Clients[id])
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	defer origin.Close()
	get := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return client.Do(req)
	}
	resp, err := get()
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("active build: HTTP %d", resp.StatusCode)
	}
	if err := os.Remove(prepared.Clients[id].ClientCertPath); err != nil {
		t.Fatal(err)
	}
	resp, err = get()
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("retired build on open connection: HTTP %d", resp.StatusCode)
		}
	}
	client.CloseIdleConnections()
	resp, err = get()
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("retired build used a new proxy connection: HTTP %d", resp.StatusCode)
		}
	}
}
