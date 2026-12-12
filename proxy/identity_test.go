package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// addrConn is an in-memory connection that reports a chosen remote address.
type addrConn struct {
	net.Conn
	remote string
}

type fixedAddr string

func (a fixedAddr) Network() string { return "tcp" }
func (a fixedAddr) String() string  { return string(a) }

func (c addrConn) RemoteAddr() net.Addr { return fixedAddr(c.remote) }

// identityTestServer is a proxy whose sandbox-1 may reach allowed.test only.
// 192.0.2.9 is an address it may not reach.
func identityTestServer(t *testing.T) (context.Context, *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   filepath.Join(dir, "audit.db"),
		Recording:     RecordingConfig{Enabled: true, QueueSize: 64},
		Allowlist:     AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"allowed.test"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return ctx, server
}

// serveHTTP hands the proxy's HTTP side one connection reporting remote, as
// Server.serveConn does after the handshake, and returns the client's end and
// a channel closed when the proxy is done with the connection.
func serveHTTP(ctx context.Context, server *Server, remote string, identity clientIdentity) (net.Conn, <-chan struct{}) {
	client, proxySide := net.Pipe()
	conn := addrConn{Conn: proxySide, remote: remote}
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.http.serveConn(ctx, &peekedConn{Conn: conn, reader: conn}, identity)
	}()
	return client, done
}

// serveSOCKS is serveHTTP for the SOCKS side.
func serveSOCKS(ctx context.Context, server *Server, remote string, identity clientIdentity) (net.Conn, <-chan struct{}) {
	client, proxySide := net.Pipe()
	conn := addrConn{Conn: proxySide, remote: remote}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.socks.serveConn(ctx, conn, identity)
	}()
	return client, done
}

// requestStatus sends one request on client and returns the status of the
// proxy's answer.
func requestStatus(t *testing.T, client net.Conn, method, target, host string) int {
	t.Helper()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	go fmt.Fprintf(client, "%s %s HTTP/1.1\r\nHost: %s\r\n\r\n", method, target, host)
	resp, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: method})
	if err != nil {
		t.Fatalf("read %s response: %v", method, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// socksConnectReply sends a SOCKS5 greeting and a CONNECT to ip:443 on
// client and returns the reply code (0 succeeded, 2 not allowed by ruleset).
// The destination is an address: go-socks5 resolves a name before it asks the
// rule, and a name that does not resolve never reaches it.
func socksConnectReply(t *testing.T, client net.Conn, ip string) byte {
	t.Helper()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	request := append([]byte{5, 1, 0, 1}, net.ParseIP(ip).To4()...)
	request = append(request, 0x01, 0xbb)
	go func() { _, _ = client.Write(append([]byte{5, 1, 0}, request...)) }()
	method := make([]byte, 2)
	if _, err := io.ReadFull(client, method); err != nil {
		t.Fatalf("read SOCKS method reply: %v", err)
	}
	if method[0] != 5 || method[1] != 0 {
		t.Fatalf("SOCKS method reply = %v, want [5 0]", method)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(client, reply); err != nil {
		t.Fatalf("read SOCKS connect reply: %v", err)
	}
	return reply[1]
}

var sandbox1 = clientIdentity{ID: "sandbox-1", Subject: "CN=sandbox-1", Serial: "1"}

// TestIdentityKeptWhenConnectionsShareARemoteAddress is the identity's tie to
// its connection (#2415): when another connection that reported the same
// remote address ends, a connection keeps its client identity, and with it
// its allow list.
func TestIdentityKeptWhenConnectionsShareARemoteAddress(t *testing.T) {
	ctx, server := identityTestServer(t)

	// Baseline: a connection alone at its address is held to the allow list.
	alone, _ := serveHTTP(ctx, server, "192.0.2.1:1111", sandbox1)
	if got := requestStatus(t, alone, http.MethodConnect, "denied.test:443", "denied.test:443"); got != http.StatusForbidden {
		t.Fatalf("baseline CONNECT to a denied host = %d, want 403", got)
	}
	_ = alone.Close()

	const shared = "192.0.2.1:2222"
	first, firstDone := serveHTTP(ctx, server, shared, sandbox1)
	second, _ := serveHTTP(ctx, server, shared, sandbox1)
	defer second.Close()
	// The first serves a request, so it is past whatever it does on start.
	if got := requestStatus(t, first, http.MethodConnect, "denied.test:443", "denied.test:443"); got != http.StatusForbidden {
		t.Fatalf("CONNECT on the first connection = %d, want 403", got)
	}
	_ = first.Close()
	<-firstDone

	if got := requestStatus(t, second, http.MethodConnect, "denied.test:443", "denied.test:443"); got != http.StatusForbidden {
		t.Fatalf("CONNECT to a denied host on the surviving connection = %d, want 403: the connection lost its identity and its allow list", got)
	}
}

// TestSOCKSIdentityKeptWhenConnectionsShareARemoteAddress is the SOCKS side
// of TestIdentityKeptWhenConnectionsShareARemoteAddress.
func TestSOCKSIdentityKeptWhenConnectionsShareARemoteAddress(t *testing.T) {
	ctx, server := identityTestServer(t)

	const shared = "192.0.2.1:3333"
	first, firstDone := serveSOCKS(ctx, server, shared, sandbox1)
	second, _ := serveSOCKS(ctx, server, shared, sandbox1)
	defer second.Close()
	if got := socksConnectReply(t, first, "192.0.2.9"); got != 2 {
		t.Fatalf("SOCKS CONNECT on the first connection = reply %d, want 2 (not allowed)", got)
	}
	_ = first.Close()
	<-firstDone

	if got := socksConnectReply(t, second, "192.0.2.9"); got != 2 {
		t.Fatalf("SOCKS CONNECT to a denied host on the surviving connection = reply %d, want 2 (not allowed)", got)
	}
}

// TestUnidentifiedClientRefused: a connection with no client identity is
// refused everywhere, never served as a client no allow list names.
func TestUnidentifiedClientRefused(t *testing.T) {
	ctx, server := identityTestServer(t)

	for _, tc := range []struct {
		name, method, target, host string
	}{
		{"CONNECT", http.MethodConnect, "allowed.test:443", "allowed.test:443"},
		{"plain request", http.MethodGet, "http://allowed.test/", "allowed.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := serveHTTP(ctx, server, "192.0.2.2:1", clientIdentity{})
			defer client.Close()
			if got := requestStatus(t, client, tc.method, tc.target, tc.host); got != http.StatusForbidden {
				t.Fatalf("%s from an unidentified client = %d, want 403", tc.name, got)
			}
		})
	}
	t.Run("SOCKS", func(t *testing.T) {
		client, _ := serveSOCKS(ctx, server, "192.0.2.2:2", clientIdentity{})
		defer client.Close()
		if got := socksConnectReply(t, client, "192.0.2.9"); got != 2 {
			t.Fatalf("SOCKS CONNECT from an unidentified client = reply %d, want 2 (not allowed)", got)
		}
	})
}
