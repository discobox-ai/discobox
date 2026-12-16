package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// startHeaderProxy serves one client, sandbox-1, recording to the database
// whose path it returns, and closes when the test ends.
func startHeaderProxy(t *testing.T) (*http.Client, string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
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
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16, MaxHeaderBytes: 4096},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)
	stop := func() {
		defer cancel()
		if err := server.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("ListenAndServe() error = %v", err)
		}
	}
	return mtlsHTTPClient(t, addr.String(), prepared.Clients["sandbox-1"]), dbPath, stop
}

// A request's headers are measured as its row keeps them: a credential
// header is one [REDACTED] there, so a large one costs the request nothing,
// and is never what the row leaves out. A response's headers past the limit
// are cut to the smallest values, the row says so, and the client still gets
// them whole.
func TestHTTPProxyKeepsRedactedHeadersAndCutsAResponses(t *testing.T) {
	big := strings.Repeat("a", 8192)
	token := "Bearer " + strings.Repeat("t", 20<<10)
	var sent string
	origin := newOrigin(func(w http.ResponseWriter, req *http.Request) {
		sent = req.Header.Get("Authorization")
		w.Header().Set("X-Big-Reply", big)
		w.Header().Set("X-Small-Reply", "kept")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()
	client, dbPath, stop := startHeaderProxy(t)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("X-Small", "kept")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || sent != token || resp.Header.Get("X-Big-Reply") != big {
		t.Fatalf("status %d, origin got %d Authorization bytes, client got %d; want both sides whole", resp.StatusCode, len(sent), len(resp.Header.Get("X-Big-Reply")))
	}
	stop()

	exchanges := readExchanges(t, dbPath, 1)
	if len(exchanges) != 1 {
		t.Fatalf("rows = %d, want 1", len(exchanges))
	}
	row := exchanges[0]
	if row.RequestHeadersTruncated || !row.ResponseHeadersTruncated {
		t.Fatalf("truncated request %v response %v, want the response's alone", row.RequestHeadersTruncated, row.ResponseHeadersTruncated)
	}
	var request, response http.Header
	if err := json.Unmarshal([]byte(row.RequestHeaders), &request); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(row.ResponseHeaders), &response); err != nil {
		t.Fatal(err)
	}
	if request.Get("Authorization") != "[REDACTED]" || request.Get("X-Small") != "kept" {
		t.Fatalf("row request headers %s, want Authorization redacted and kept, and X-Small kept", row.RequestHeaders)
	}
	if response.Get("X-Big-Reply") != "" || response.Get("X-Small-Reply") != "kept" {
		t.Fatalf("row response headers %s, want X-Big-Reply left out and X-Small-Reply kept", row.ResponseHeaders)
	}
}

// A request whose headers are past what its row keeps is refused, never sent:
// cut, the row would leave out whatever the sandbox padded it to leave out.
// The refusal is recorded, marked truncated, its small headers kept.
func TestHTTPProxyRefusesARequestWhoseHeadersItCannotRecord(t *testing.T) {
	reached := false
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()
	client, dbPath, stop := startHeaderProxy(t)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Hidden", "exfiltrated")
	for i := range 64 {
		req.Header.Set(fmt.Sprintf("X-Pad-%d", i), strings.Repeat("p", 100))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge || reached {
		t.Fatalf("status = %d, reached = %v; want 431 and the origin never reached", resp.StatusCode, reached)
	}
	stop()

	exchanges := readExchanges(t, dbPath, 1)
	if len(exchanges) != 1 {
		t.Fatalf("rows = %d, want 1", len(exchanges))
	}
	row := exchanges[0]
	if !row.Blocked || row.BlockedReason != requestHeadersTooLargeReason || !row.RequestHeadersTruncated || !strings.Contains(row.RequestHeaders, "exfiltrated") {
		t.Fatalf("row = blocked %v reason %q truncated %v headers %s; want the refusal, cut, its small headers kept",
			row.Blocked, row.BlockedReason, row.RequestHeadersTruncated, row.RequestHeaders)
	}
}

// An origin's response headers past the proxy's bound fail the request rather
// than being read whole into memory and the trail: a sandbox can control an
// origin, and Go's transport would otherwise take 10 MB.
func TestHTTPProxyRefusesAnOriginsOversizedResponseHeaders(t *testing.T) {
	origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		for i := range 64 {
			w.Header().Set("X-Pad-"+string(rune('a'+i%26))+strings.Repeat("x", i), strings.Repeat("p", 32<<10))
		}
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()
	client, dbPath, stop := startHeaderProxy(t)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for 2 MB of response headers", resp.StatusCode)
	}
	stop()

	exchanges := readExchanges(t, dbPath, 1)
	if len(exchanges) != 1 || exchanges[0].Status == http.StatusOK {
		t.Fatalf("rows = %+v, want the failed exchange recorded once, not as a 200", exchanges)
	}
}
