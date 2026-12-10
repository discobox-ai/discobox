package server

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/service"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// revocableEnrollment is the managed layer with one peer in it until it is
// revoked.
type revocableEnrollment struct {
	mu      sync.Mutex
	peer    endpoint.IrohID
	revoked bool
}

func (e *revocableEnrollment) EnrolledPeer(_ context.Context, peer endpoint.IrohID) (model.Peer, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if peer != e.peer || e.revoked {
		return model.Peer{}, false, nil
	}
	return model.Peer{ID: peer.Key(), Role: model.PeerRoleAdmin}, true, nil
}

func (e *revocableEnrollment) revoke() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.revoked = true
}

// A tunnel is a hijacked connection, which ending its request's context does
// not close by itself: revoking the peer that opened one ends it all the same,
// because the proxy carrying it closes both sides once its request ends.
func TestRevokingAPeerEndsItsOpenTunnel(t *testing.T) {
	var key [32]byte
	key[0] = 0xcc
	peer, err := endpoint.IrohIDFromPublicKey(key[:])
	if err != nil {
		t.Fatalf("IrohIDFromPublicKey() error = %v", err)
	}
	enrollment := &revocableEnrollment{peer: peer}
	admission := irohd.NewAdmission(t.TempDir())
	admission.SetStore(enrollment)

	// The pool agent's end: it upgrades and echoes until the connection ends.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack upstream: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tunnel\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	t.Cleanup(upstream.Close)

	stubs := newRouterTestServices()
	stubs.sandboxes["sandbox-1"] = model.Sandbox{
		ID:              "sandbox-1",
		ProjectID:       testDefaultProjectID,
		CreatedByUserID: service.DefaultUserID,
		Name:            "sandbox",
		PoolID:          "pool-1",
	}
	stubs.sandboxLease = transport.NewHTTPClientLeaseWithBaseURLAndAuth(upstream.Client(), upstream.URL, "worker-token", func() {})
	router, err := NewRouter(tcpProxyTestServices(stubs))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	// The router's own order: authenticated as the peer, then held for it.
	handler := auth.Authentication(auth.IrohPeerAuthenticator{Admission: admission, UserID: service.DefaultUserID})(
		auth.HoldIrohPeerRequests(admission)(router))
	front := httptest.NewUnstartedServer(handler)
	front.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return auth.WithIrohPeer(ctx, peer)
	}
	front.Start()
	t.Cleanup(front.Close)

	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, front.URL+"/api/projects/"+testDefaultProjectID+"/sandboxes/sandbox-1/tcp/attach?host=127.0.0.1&port=8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "tunnel")
	if err := request.Write(conn); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("tunnel as the enrolled peer = %d (%s), want 101", response.StatusCode, body)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("echo through the tunnel = %q, %v", echo, err)
	}

	enrollment.revoke()
	admission.Recheck()

	const bound = 10 * time.Second
	_ = conn.SetReadDeadline(time.Now().Add(bound))
	if n, err := reader.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("the revoked peer's tunnel is still open after revocation: read %d bytes, %v", n, err)
	}
}
