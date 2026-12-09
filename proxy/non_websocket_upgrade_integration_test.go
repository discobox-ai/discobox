package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

func TestHTTPProxyForwardsNonWebSocketUpgrade(t *testing.T) {
	const protocol = "test-echo/1"
	handler := func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/ordinary" {
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", protocol)
			_, _ = fmt.Fprint(w, "ordinary HTTP response")
			return
		}
		if req.URL.Path == "/denied" || req.URL.Path == "/credential-denied" {
			t.Errorf("denied request reached the origin: %s", req.URL.Path)
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		if req.Proto != "HTTP/1.1" || req.Header.Get("X-Hop") != "" {
			t.Errorf("origin got %s with X-Hop %q", req.Proto, req.Header.Get("X-Hop"))
		}
		offer := "test-other, " + protocol
		if req.URL.Path == "/protocol-sentinel" {
			offer = wsSentinel
		}
		if req.URL.Path != "/unsolicited" && (!headerContainsToken(req.Header, "Connection", "Upgrade") ||
			req.Header.Get("Upgrade") != offer) {
			http.Error(w, "missing next protocol", http.StatusBadRequest)
			return
		}
		if req.URL.Path == "/protocol-sentinel" {
			_, _ = fmt.Fprint(w, "protocol was preserved")
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		switch req.URL.Path {
		case "/missing":
			_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n\r\n")
		case "/missing-connection":
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\n\r\n", protocol)
		case "/mismatch":
			_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-echo/2\r\n\r\n")
		case "/framing":
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nContent-Length: 0\r\n\r\n", protocol)
		case "/malformed":
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s, test-other\r\n\r\n", protocol)
		case "/echo":
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nX-Echo: %s\r\n\r\n", protocol, req.Header.Get("X-Credential"))
		default:
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", protocol)
		}
		if err := rw.Flush(); err != nil {
			return
		}
		if req.URL.Path == "/echo" {
			if req.Header.Get("X-Credential") != "Bearer "+wsRealKey {
				t.Error("origin did not get the resolved synthetic credential")
			}
			_, _ = io.CopyN(conn, rw, 4)
			_, _ = io.WriteString(conn, wsRealKey)
			return
		}
		if req.URL.Path == "/plain" {
			return
		}
		// Invalid switches must never expose these bytes to the client.
		_, _ = io.WriteString(conn, "opaque bytes")
		if req.URL.Path == "/inspect" {
			// The proxy closes a refused switch's upstream at once, as an
			// HTTP client abandons an unread body (refuseUpgrade): the
			// origin reads an EOF, or a reset when the bytes above were
			// still unread at the proxy (on Windows, even after the TLS
			// close_notify). The proxy never closing (the deadline) fails.
			if n, err := rw.Read(make([]byte, 1)); n != 0 || (!errors.Is(err, io.EOF) && !isConnReset(err)) {
				t.Errorf("refused stream upstream read = %d, %v; want the connection closed or reset", n, err)
			}
		}
	}
	origin := httptest.NewUnstartedServer(ignoringPortProbe(handler))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	t.Cleanup(origin.Close)
	h1Origin := newTLSOrigin(handler)
	t.Cleanup(h1Origin.Close)
	plainOrigin := httptest.NewServer(ignoringPortProbe(handler))
	t.Cleanup(plainOrigin.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir: filepath.Join(dir, "certs"), ProxyURL: "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"}, ClientIDs: []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dbPath, streams := filepath.Join(dir, "audit.db"), filepath.Join(dir, "streams")
	resolver := &wsResolver{grants: []secretroute.Grant{wsGrant(t,
		`POST 127.0.0.1/inspect ws=[{"at":"/token"}]`,
		"127.0.0.1",
		"127.0.0.1/credential-denied=blocked",
	)}}
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0", AllowLoopbackDestinations: true,
		CertDir: prepared.Bundle.Dir, DatabaseDSN: dbPath,
		Allowlist: AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"127.0.0.1"}}},
		Recording: RecordingConfig{Enabled: true, QueueSize: 16, StreamDir: streams},
		Secrets:   SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", Sentinels: []string{wsSentinel}}}},
	}, prepared.Bundle, resolver)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	server.http.proxy.Tr.TLSClientConfig.InsecureSkipVerify = false
	server.http.proxy.Tr.TLSClientConfig.RootCAs = roots
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server).String()
	client := mitmClient(t, addr, prepared.Clients["sandbox-1"])

	for _, tc := range []struct {
		path   string
		status int
		reason string
	}{
		{path: "/echo", status: http.StatusSwitchingProtocols},
		{path: "/plain", status: http.StatusSwitchingProtocols},
		{path: "/protocol-sentinel", status: http.StatusOK},
		{path: "/ordinary", status: http.StatusOK},
		{path: "/unsolicited", status: http.StatusBadGateway, reason: "unsolicited"},
		{path: "/missing", status: http.StatusBadGateway, reason: "select one valid protocol"},
		{path: "/missing-connection", status: http.StatusBadGateway, reason: "select one valid protocol"},
		{path: "/mismatch", status: http.StatusBadGateway, reason: "did not offer"},
		{path: "/framing", status: http.StatusBadGateway, reason: "body framing"},
		{path: "/malformed", status: http.StatusBadGateway, reason: "select one valid protocol"},
		{path: "/inspect", status: http.StatusBadGateway, reason: "cannot be inspected"},
		{path: "/credential-denied", status: http.StatusForbidden, reason: "route:"},
		{path: "/denied", status: http.StatusForbidden, reason: "host denied"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			target := origin.URL + tc.path
			sandbox := client
			if tc.path == "/unsolicited" {
				target = h1Origin.URL + tc.path
			}
			if tc.path == "/plain" {
				target = plainOrigin.URL + tc.path
				sandbox = mtlsHTTPClient(t, addr, prepared.Clients["sandbox-1"])
			}
			if tc.path == "/denied" {
				// Send an absolute-form request so the denied upgrade itself
				// is audited, without a separate CONNECT to reject first.
				_, port, err := net.SplitHostPort(origin.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				target = (&url.URL{Scheme: "http", Host: net.JoinHostPort("localhost", port), Path: tc.path}).String()
				sandbox = mtlsHTTPClient(t, addr, prepared.Clients["sandbox-1"])
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.path != "/unsolicited" {
				req.Header.Set("Connection", "X-Hop, Upgrade")
				req.Header.Set("X-Hop", "strip me")
				req.Header.Add("Upgrade", "test-other")
				req.Header.Add("Upgrade", protocol)
			}
			if tc.path == "/protocol-sentinel" {
				req.Header.Set("Upgrade", wsSentinel)
			}
			if tc.path == "/echo" || tc.path == "/credential-denied" || tc.path == "/mismatch" {
				req.Header.Set("X-Credential", "Bearer "+wsSentinel)
			}
			resp, err := sandbox.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, body %q; want %d", resp.StatusCode, body, tc.status)
			}
			if tc.status == http.StatusSwitchingProtocols {
				if got := resp.Header.Get("Upgrade"); got != protocol {
					t.Fatalf("Upgrade = %q, want %q", got, protocol)
				}
				stream, ok := resp.Body.(io.ReadWriteCloser)
				if !ok {
					t.Fatal("101 response has no bidirectional stream")
				}
				if tc.path == "/echo" {
					if resp.Header.Get("X-Echo") != "Bearer "+wsRealKey {
						t.Fatal("synthetic handshake echo was altered on the wire")
					}
					if _, err := io.WriteString(stream, "ping"); err != nil {
						t.Fatal(err)
					}
					got, err := io.ReadAll(stream)
					if err != nil || string(got) != "ping"+wsRealKey {
						t.Fatalf("echo = %q, err = %v", got, err)
					}
				}
			} else {
				got, err := io.ReadAll(resp.Body)
				if err != nil || strings.Contains(string(got), "opaque bytes") {
					t.Fatalf("response = %q, err = %v", got, err)
				}
				switch tc.path {
				case "/ordinary":
					if string(got) != "ordinary HTTP response" {
						t.Fatalf("ordinary response = %q", got)
					}
				case "/protocol-sentinel":
					if string(got) != "protocol was preserved" {
						t.Fatalf("protocol sentinel response = %q", got)
					}
				}
			}
			_ = resp.Body.Close()
			exchange := waitForHTTPExchange(t, dbPath, "url = ? AND client_id = ?", target, "sandbox-1")
			if exchange.Status != tc.status || exchange.ClientSerial == "" ||
				exchange.Blocked != (tc.reason != "") || !strings.Contains(exchange.BlockedReason, tc.reason) {
				t.Fatalf("unexpected audit exchange: %+v", exchange)
			}
			if strings.Contains(exchange.RequestHeaders, "dsc_REAL") || strings.Contains(exchange.ResponseHeaders, "dsc_REAL") {
				t.Fatal("audit headers contain the resolved synthetic credential")
			}
			if tc.status != http.StatusSwitchingProtocols {
				if exchange.Upgrade || exchange.StreamFile != "" {
					t.Fatalf("recorded stream for status %d: %+v", tc.status, exchange)
				}
				return
			}
			if !exchange.Upgrade || exchange.UpgradeType != protocol || exchange.StreamFile == "" {
				t.Fatalf("unexpected stream audit: %+v", exchange)
			}
			if tc.path == "/plain" {
				return
			}
			if exchange.UpgradeC2SBytes != 4 || exchange.UpgradeS2CBytes != int64(4+len(wsRealKey)) {
				t.Fatalf("unexpected stream byte counts: %+v", exchange)
			}
			capture, err := os.ReadFile(filepath.Join(streams, filepath.FromSlash(exchange.StreamFile)))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(capture), "ping") || strings.Contains(string(capture), wsRealKey) {
				t.Fatal("stream capture is missing relayed bytes or holds the resolved credential")
			}
			assertNoRealKey(t, dbPath)
		})
	}
}
