package bridge_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/wstunnel"
	"github.com/discobox-ai/discobox/proxy/bridge"
)

// credentialedEdge is a provider's edge that admits only a holder of its port
// credential, as Archil's does (ADR 26-11-16-619 §2): it offers HTTP/2, checks
// the credential on HTTP/1.1, and answers 401 to a request without it before
// anything reaches the pool. What it admits is spliced onto the pool's
// listener, as the pool's tunnel listener splices it.
type credentialedEdge struct {
	server *httptest.Server

	mu       sync.Mutex
	token    string
	hosts    []string
	refused  int
	admitted int
}

const edgeHeader = "X-Edge-Token"

func newCredentialedEdge(t *testing.T, pool, token string) *credentialedEdge {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e := &credentialedEdge{token: token}
	tunnel := wstunnel.Handler(ctx, func(stream net.Conn) {
		defer func() { _ = stream.Close() }()
		var dialer net.Dialer
		target, err := dialer.DialContext(ctx, "tcp", pool)
		if err != nil {
			return
		}
		defer func() { _ = target.Close() }()
		go func() { _, _ = io.Copy(target, stream) }()
		_, _ = io.Copy(stream, target)
	})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		admit := r.ProtoMajor == 1 && r.Header.Get(edgeHeader) == e.token
		e.hosts = append(e.hosts, r.Host)
		if admit {
			e.admitted++
		} else {
			e.refused++
		}
		e.mu.Unlock()
		if !admit {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		tunnel.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	e.server = server
	return e
}

func (e *credentialedEdge) rotate(token string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.token = token
}

func (e *credentialedEdge) counts() (admitted, refused int, hosts []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.admitted, e.refused, append([]string(nil), e.hosts...)
}

func writeEdge(t *testing.T, path string, edge bridge.Edge) {
	t.Helper()
	data, err := json.Marshal(edge)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A sandbox's tunnel through an edge that answers 401 without its credential
// carries the credential the edge file names, over HTTP/1.1, and dials the
// address the file names in place of the edge's name, resolving nothing: the
// edge sees its own name as the Host and the TLS server name, so it routes as
// it would by name. A credential renewed in the file is sent on the next
// tunnel, with no new dialer.
func TestDialerTunnelsThroughACredentialedEdgeAtItsGivenAddress(t *testing.T) {
	prepared := poolMaterial(t)
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	servePool(t, listener, prepared.Bundle, echoPeer)
	edge := newCredentialedEdge(t, listener.Addr().String(), "first")
	_, port, err := net.SplitHostPort(edge.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// example.com is a name httptest's certificate covers, and it does not
	// lead to this edge: only the address the file names does.
	url := "wss://example.com:" + port + "/tunnel/proxy"
	edgePath := filepath.Join(t.TempDir(), bridge.EdgeFile)

	// Without the credential the edge refuses the tunnel.
	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1"})
	config := dialConfig(prepared.Clients["sandbox-1"], url, poolServerName)
	config.EdgePath = edgePath
	dialer, err := bridge.NewDialer(config)
	if err != nil {
		t.Fatalf("NewDialer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if conn, err := dialer.Dial(ctx); err == nil {
		_ = conn.Close()
		t.Fatal("Dial without the edge's credential went through, want the edge's 401")
	} else if !strings.Contains(err.Error(), "401") {
		t.Fatalf("Dial without the edge's credential = %v, want the edge's 401", err)
	}

	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1", Header: edgeHeader, Token: "first"})
	conn, err := dialer.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial with the edge's credential: %v", err)
	}
	if _, identity, _ := readIdentity(t, conn); identity != "sandbox-1" {
		t.Fatalf("pool saw client %q, want sandbox-1", identity)
	}

	// Renewed: the open tunnel is busy, so the next stream opens a new one,
	// which carries the new credential.
	edge.rotate("second")
	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1", Header: edgeHeader, Token: "second"})
	again, err := dialer.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial with the renewed credential: %v", err)
	}
	if _, identity, _ := readIdentity(t, again); identity != "sandbox-1" {
		t.Fatalf("pool saw client %q, want sandbox-1", identity)
	}
	_ = again.Close()
	_ = conn.Close()

	admitted, refused, hosts := edge.counts()
	if admitted != 2 || refused != 1 {
		t.Fatalf("edge admitted %d and refused %d tunnels, want 2 and 1", admitted, refused)
	}
	for _, host := range hosts {
		if host != "example.com:"+port {
			t.Fatalf("edge saw Host %q, want its own name, never the address", host)
		}
	}
}

// An edge file answers a tunnel alone: an https pool URL is dialed by its own
// rules (Address).
func TestNewDialerRefusesAnEdgeFileForAnHTTPSURL(t *testing.T) {
	config := dialConfig(poolMaterial(t).Clients["sandbox-1"], "https://pool.example.com:443", "")
	config.EdgePath = filepath.Join(t.TempDir(), bridge.EdgeFile)
	if _, err := bridge.NewDialer(config); err == nil || !strings.Contains(err.Error(), "edge file") {
		t.Fatalf("NewDialer with an edge file for an https URL = %v, want it refused", err)
	}
}

// A sandbox client whose request the edge refuses — the edge credential it
// holds is no longer accepted — is told so, not hung up on: the forwarder
// answers with an error that names the edge's refusal, so a fetch through it
// can tell a refused credential from a pool that is briefly down.
func TestForwarderAnswersAnEdgeRefusalInsteadOfClosing(t *testing.T) {
	prepared := poolMaterial(t)
	var listenConfig net.ListenConfig
	pool, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	servePool(t, pool, prepared.Bundle, echoPeer)
	edge := newCredentialedEdge(t, pool.Addr().String(), "current")
	_, port, err := net.SplitHostPort(edge.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	edgePath := filepath.Join(t.TempDir(), bridge.EdgeFile)
	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1", Header: edgeHeader, Token: "revoked"})
	config := dialConfig(prepared.Clients["sandbox-1"], "wss://example.com:"+port+"/tunnel/proxy", poolServerName)
	config.EdgePath = edgePath
	forwarder, err := bridge.New(context.Background(), bridge.Config{Pool: config})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	local, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = forwarder.Serve(local) }()
	t.Cleanup(func() { _ = forwarder.Close() })

	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", local.Addr().String())
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "CONNECT assets.discobox.internal:443 HTTP/1.1\r\nHost: assets.discobox.internal:443\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("CONNECT through a refused edge: read %v, want an answer naming the edge's 401", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK || !strings.Contains(resp.Status+string(body), "401") {
		t.Fatalf("CONNECT through a refused edge = %s %q, want an error naming the edge's 401", resp.Status, body)
	}
}

// serveForwarder serves a forwarder for config on a loopback listener, and
// is the address to dial it at.
func serveForwarder(t *testing.T, config bridge.DialConfig) string {
	t.Helper()
	forwarder, err := bridge.New(context.Background(), bridge.Config{Pool: config})
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	var listenConfig net.ListenConfig
	local, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = forwarder.Serve(local) }()
	t.Cleanup(func() { _ = forwarder.Close() })
	return local.Addr().String()
}

// answer is what the forwarder answered: its status, header and body.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// send writes request to the forwarder at address and is the answer it reads
// back, or the error reading one.
func send(t *testing.T, address, request string) (answer, error) {
	t.Helper()
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", address)
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, header: resp.Header, body: body}, nil
}

// The edge's refusal is marked (EdgeRefusedHeader) for a CONNECT and an
// absolute-form request alike, so a client can tell it from any other pool it
// cannot reach, which is answered 502 without the mark; a client that speaks
// no HTTP is closed, as before.
func TestForwarderMarksOnlyTheEdgesRefusal(t *testing.T) {
	prepared := poolMaterial(t)
	var listenConfig net.ListenConfig
	pool, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	servePool(t, pool, prepared.Bundle, echoPeer)
	edge := newCredentialedEdge(t, pool.Addr().String(), "current")
	_, port, err := net.SplitHostPort(edge.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	edgePath := filepath.Join(t.TempDir(), bridge.EdgeFile)
	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1", Header: edgeHeader, Token: "revoked"})
	config := dialConfig(prepared.Clients["sandbox-1"], "wss://example.com:"+port+"/tunnel/proxy", poolServerName)
	config.EdgePath = edgePath
	refused := serveForwarder(t, config)

	for _, request := range []string{
		"CONNECT assets.discobox.internal:443 HTTP/1.1\r\nHost: assets.discobox.internal:443\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
	} {
		got, err := send(t, refused, request)
		if err != nil {
			t.Fatalf("%q through a refused edge: %v", request, err)
		}
		if got.status != http.StatusBadGateway || got.header.Get(bridge.EdgeRefusedHeader) != "401" {
			t.Fatalf("%q through a refused edge = %d %v %q, want 502 marked 401", request, got.status, got.header, got.body)
		}
	}

	// No pool listens here: unreachable, but not refused.
	gone, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := gone.Addr().String()
	_ = gone.Close()
	unreachable := serveForwarder(t, dialConfig(prepared.Clients["sandbox-1"], "https://"+address, poolServerName))
	got, err := send(t, unreachable, "CONNECT assets.discobox.internal:443 HTTP/1.1\r\nHost: assets.discobox.internal:443\r\n\r\n")
	if err != nil {
		t.Fatalf("CONNECT to an unreachable pool: %v", err)
	}
	if got.status != http.StatusBadGateway || got.header.Get(bridge.EdgeRefusedHeader) != "" {
		t.Fatalf("CONNECT to an unreachable pool = %d %v %q, want 502 unmarked", got.status, got.header, got.body)
	}

	// A front a person runs that answers 401 to a tunnel sending no edge
	// credential refuses nothing the pool's server places: unmarked.
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(front.Close)
	_, frontPort, err := net.SplitHostPort(front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	unauthenticated := serveForwarder(t, dialConfig(prepared.Clients["sandbox-1"], "wss://127.0.0.1:"+frontPort+"/tunnel/proxy", poolServerName))
	got, err = send(t, unauthenticated, "CONNECT assets.discobox.internal:443 HTTP/1.1\r\nHost: assets.discobox.internal:443\r\n\r\n")
	if err != nil {
		t.Fatalf("CONNECT through a front that answers 401: %v", err)
	}
	if got.status != http.StatusBadGateway || got.header.Get(bridge.EdgeRefusedHeader) != "" || !strings.Contains(string(got.body), "401") {
		t.Fatalf("CONNECT through a front that answers 401 with no edge file = %d %v %q, want 502 unmarked, naming the 401", got.status, got.header, got.body)
	}

	// An address-only file also sends no credential.
	writeEdge(t, edgePath, bridge.Edge{Address: "127.0.0.1"})
	got, err = send(t, refused, "CONNECT assets.discobox.internal:443 HTTP/1.1\r\nHost: assets.discobox.internal:443\r\n\r\n")
	if err != nil || got.status != http.StatusBadGateway || got.header.Get(bridge.EdgeRefusedHeader) != "" || !strings.Contains(string(got.body), "401") {
		t.Fatalf("CONNECT through an edge with only an address = %+v, %v, want 502 unmarked, naming the 401", got, err)
	}

	// A SOCKS5 greeting is closed unanswered.
	if _, err := send(t, refused, "\x05\x01\x00"); err == nil {
		t.Fatal("a SOCKS greeting through a refused edge was answered over HTTP, want it closed")
	}
}
