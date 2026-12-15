package proxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// passthroughClient is mitmClient that also trusts the origin's own
// certificate, as a client that pins its server would.
func (f *trustFixture) passthroughClient(t *testing.T, id string) *http.Client {
	t.Helper()
	client := f.clients[id]
	transport := client.Transport.(*http.Transport).Clone()
	pool := transport.TLSClientConfig.RootCAs.Clone()
	pool.AddCert(f.origin.Certificate())
	transport.TLSClientConfig.RootCAs = pool
	return &http.Client{Transport: transport}
}

func (f *trustFixture) applyPassthrough(t *testing.T, allow map[string][]string, passthrough map[string][]string) {
	t.Helper()
	cfg := f.cfg
	cfg.Allowlist = AllowlistConfig{Clients: allow}
	cfg.Passthrough = PassthroughConfig{Clients: passthrough}
	if err := f.server.ApplyConfig(cfg); err != nil {
		t.Fatalf("ApplyConfig() error = %v", err)
	}
}

func TestPassthroughSplicesTheTunnelUnreadAndAuditsIt(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})

	client := f.passthroughClient(t, "sandbox-1")
	resp, err := getURL(t, client, f.origin.URL)
	if err != nil {
		t.Fatalf("GET through passthrough: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
	if got := resp.TLS.PeerCertificates[0]; !got.Equal(f.origin.Certificate()) {
		t.Fatalf("the client saw %q, not the origin's own certificate: the tunnel was intercepted", got.Subject)
	}
	client.CloseIdleConnections()

	rows := waitForTunnelRows(t, f.dsn, 2)
	open, closed := rows[0], rows[1]
	if open.Tunnel.Phase != "open" || closed.Tunnel.Phase != "close" {
		t.Fatalf("phases = %q, %q; want open, close", open.Tunnel.Phase, closed.Tunnel.Phase)
	}
	if open.Tunnel.ID == "" || open.Tunnel.ID != closed.Tunnel.ID {
		t.Fatalf("tunnel IDs = %q, %q; want one shared ID", open.Tunnel.ID, closed.Tunnel.ID)
	}
	if open.Method != http.MethodConnect || open.ClientID != "sandbox-1" || open.Status != http.StatusOK {
		t.Fatalf("open row = %s %s by %q, want a 200 CONNECT by sandbox-1", open.Method, open.Host, open.ClientID)
	}
	if open.Tunnel.Entry != "127.0.0.1" || open.Tunnel.DialedAddress == "" {
		t.Fatalf("open row entry = %q, dialed = %q", open.Tunnel.Entry, open.Tunnel.DialedAddress)
	}
	if !open.Tunnel.TLS || open.Tunnel.ALPN != "http/1.1" || open.Tunnel.TLSVersions == "" {
		t.Fatalf("open row did not record the ClientHello: %+v", open.Tunnel)
	}
	if closed.Tunnel.C2SBytes == 0 || closed.Tunnel.S2CBytes == 0 || closed.Tunnel.ClosedBy == "" {
		t.Fatalf("close row = %+v, want bytes each way and who closed", closed.Tunnel)
	}
}

func TestPassthroughIsPerClientAndOthersAreStillIntercepted(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})

	resp, err := getURL(t, f.passthroughClient(t, "sandbox-2"), f.origin.URL)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		if resp.TLS.PeerCertificates[0].Equal(f.origin.Certificate()) {
			t.Fatal("sandbox-2 has no passthrough but reached the origin unread")
		}
	}
	// Intercepted, the proxy's upstream refuses the origin's private CA; what
	// matters is that no tunnel row was written for sandbox-2.
	time.Sleep(100 * time.Millisecond)
	if rows := readTunnelRows(t, f.dsn); len(rows) != 0 {
		t.Fatalf("tunnel rows = %d, want none", len(rows))
	}
}

func TestPassthroughNeverAdmitsAHost(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t,
		map[string][]string{"sandbox-1": {"example.com"}},
		map[string][]string{"sandbox-1": {"127.0.0.1"}})

	if resp, err := getURL(t, f.passthroughClient(t, "sandbox-1"), f.origin.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("a host passthrough names but allow does not was reached: %d", resp.StatusCode)
	}
	blocked := waitForAuditRows(t, f.dsn, true, 1)
	if blocked[0].BlockedReason != "host denied" || blocked[0].Tunnel.Phase != "" {
		t.Fatalf("blocked row = %q, tunnel %+v; want a host denial and no tunnel", blocked[0].BlockedReason, blocked[0].Tunnel)
	}
}

func TestPassthroughRecordsAFailedDial(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := listener.Addr().String()
	_ = listener.Close()

	if resp, err := getURL(t, f.passthroughClient(t, "sandbox-1"), "https://"+closedAddr); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a dial that failed was answered")
	}
	rows := waitForTunnelRows(t, f.dsn, 1)
	if rows[0].Tunnel.Phase != "failed" || rows[0].Status != http.StatusBadGateway || rows[0].Tunnel.Error == "" {
		t.Fatalf("row = %d %+v, want a failed 502 with its error", rows[0].Status, rows[0].Tunnel)
	}
}

func TestPeekClientHelloPassesNonTLSBytesOn(t *testing.T) {
	server, client := net.Pipe()
	go func() { _, _ = client.Write([]byte("SSH-2.0-OpenSSH_9.6\r\n")) }()
	hello, first := peekClientHello(t.Context(), server, time.Second)
	if hello != nil {
		t.Fatalf("hello = %+v, want none for a non-TLS first flight", hello)
	}
	if !bytes.HasPrefix([]byte("SSH-2.0-OpenSSH_9.6\r\n"), first) || len(first) == 0 {
		t.Fatalf("peeked bytes = %q, want the start of what the client sent", first)
	}
}

func getURL(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client.Do(req)
}

func readTunnelRows(t *testing.T, dsn string) []audit.HTTPExchange {
	t.Helper()
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	defer func() { _ = pools.Close() }()
	var rows []audit.HTTPExchange
	if err := pools.Read.Where("tunnel_phase <> ''").Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("read audit exchanges: %v", err)
	}
	return rows
}

func waitForTunnelRows(t *testing.T, dsn string, want int) []audit.HTTPExchange {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows := readTunnelRows(t, dsn)
		if len(rows) >= want {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel rows = %d, want %d", len(rows), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The gate is never passed through, however its name is spelled: the checks
// before the filter match it as written, and a trailing dot would otherwise
// slip past them into a passthrough "*".
func TestPassthroughNeverSplicesTheGate(t *testing.T) {
	f := newTrustFixture(t, "")
	cfg := f.cfg
	cfg.Secrets.GateHost = "gate.discobox.test"
	cfg.Passthrough = PassthroughConfig{Clients: map[string][]string{"sandbox-1": {"*"}}}
	if err := f.server.ApplyConfig(cfg); err != nil {
		t.Fatalf("ApplyConfig() error = %v", err)
	}
	for _, host := range []string{"gate.discobox.test", "gate.discobox.test.", "GATE.discobox.test.", "ｇate.discobox.test", "gate。discobox。test"} {
		if resp, err := getURL(t, f.passthroughClient(t, "sandbox-1"), "https://"+host+"/"); err == nil {
			_ = resp.Body.Close()
		}
	}
	time.Sleep(200 * time.Millisecond)
	if rows := readTunnelRows(t, f.dsn); len(rows) != 0 {
		t.Fatalf("the gate was passed through: %+v", rows[0].Tunnel)
	}
}

// A tunnel whose server is done sending half-closes toward the client and
// goes on copying everything the client still sends. Closing the client
// there instead lingers, reading the client alongside the tunnel's copy, so
// the server would miss what the linger read, or the client be cut off.
func TestPassthroughHalfClosesTowardTheClient(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	// The server answers, half-closes, and reads to the end.
	received := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "hello")
		_ = conn.(*net.TCPConn).CloseWrite()
		got, _ := io.ReadAll(conn)
		received <- got
	}()

	tlsConfig := f.clients["sandbox-1"].Transport.(*http.Transport).TLSClientConfig.Clone()
	conn, err := (&tls.Dialer{Config: tlsConfig}).DialContext(t.Context(), "tcp", waitForAddr(t, f.server).String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "CONNECT %[1]s HTTP/1.1\r\nHost: %[1]s\r\n\r\n", ln.Addr()); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d", resp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if answer, err := io.ReadAll(reader); err != nil || string(answer) != "hello" {
		t.Fatalf("client read %q, %v; want the server's answer, then its end", answer, err)
	}

	// The client still sends after the server's end, as one finishing an
	// upload would, for longer than the proxy would linger.
	sent := bytes.Repeat([]byte("0123456789abcdef"), 4<<10)
	for chunk := range slices.Chunk(sent, 8<<10) {
		if _, err := conn.Write(chunk); err != nil {
			t.Fatalf("client write: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err := conn.(*tls.Conn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if !bytes.Equal(got, sent) {
			t.Fatalf("server received %d bytes, want the %d the client sent", len(got), len(sent))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server never saw the client's end")
	}
}

// Close must not close the audit recorder before a passthrough tunnel it cuts
// writes its close row. The row is written after both directions end, which
// Close closing the client's connection brings about, so the connection
// closing is not the end of recording on it. The origin here takes a moment
// to hang up once the proxy half-closes toward it, as a real one may.
func TestCloseRecordsAPassthroughTunnelsCloseRow(t *testing.T) {
	f := newTrustFixture(t, "")
	f.applyPassthrough(t, nil, map[string][]string{"sandbox-1": {"127.0.0.1"}})
	relay := lingeringRelay(t, f.origin.Listener.Addr().String(), 300*time.Millisecond)

	client := f.passthroughClient(t, "sandbox-1")
	resp, err := getURL(t, client, "https://"+relay+"/")
	if err != nil {
		t.Fatalf("GET through passthrough: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	waitForTunnelRows(t, f.dsn, 1)

	// The client keeps the tunnel open, idle, for its next request.
	if err := f.server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if dropped := f.server.audit.Drops("").Dropped; dropped != 0 {
		t.Errorf("audit dropped %d event(s) at Close, want 0", dropped)
	}
	rows := readTunnelRows(t, f.dsn)
	if len(rows) != 2 || rows[1].Tunnel.Phase != "close" {
		t.Fatalf("tunnel rows = %d, want an open and a close row", len(rows))
	}
}

// lingeringRelay forwards each connection to target, and once the client
// side has finished sending, waits linger before it hangs up.
func lingeringRelay(t *testing.T, target string, linger time.Duration) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				upstream, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(conn, upstream) }()
				_, _ = io.Copy(upstream, conn)
				time.Sleep(linger)
			}()
		}
	}()
	return ln.Addr().String()
}
