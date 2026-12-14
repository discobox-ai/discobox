package rexrelay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSubprotocolsAreReadInOrder(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Add("Sec-WebSocket-Protocol", "rex.data.terminal.v1, rex.data.other.v1")
	r.Header.Add("Sec-WebSocket-Protocol", " third ,,")
	if got := Subprotocols(r); !slices.Equal(got, []string{"rex.data.terminal.v1", "rex.data.other.v1", "third"}) {
		t.Fatalf("Subprotocols = %q", got)
	}
}

// relayed is a client, a hop that copies the client's messages to a server
// and closes the client as the server's side ended, and that server.
func relayed(t *testing.T, serve func(ctx context.Context, conn *websocket.Conn)) *websocket.Conn {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		serve(r.Context(), conn)
	}))
	t.Cleanup(upstream.Close)
	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, response, err := websocket.Dial(r.Context(), "ws"+strings.TrimPrefix(upstream.URL, "http"), nil)
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		client, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		go func() { _ = Copy(r.Context(), up, client) }()
		CloseAs(client, Copy(r.Context(), client, up))
	}))
	t.Cleanup(hop.Close)
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(hop.URL, "http"), nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// A close frame is passed on as it was given; a connection that dropped is
// dropped, with none, so rex's client stays to reconnect.
func TestCloseAsPassesOnHowTheOtherSideEnded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	closed := relayed(t, func(ctx context.Context, conn *websocket.Conn) {
		kind, message, err := conn.Read(ctx)
		if err == nil {
			_ = conn.Write(ctx, kind, message)
		}
		_ = conn.Close(websocket.StatusPolicyViolation, "refused")
	})
	if err := closed.Write(ctx, websocket.MessageText, []byte("echo")); err != nil {
		t.Fatal(err)
	}
	if _, message, err := closed.Read(ctx); err != nil || string(message) != "echo" {
		t.Fatalf("read %q, %v", message, err)
	}
	_, _, err := closed.Read(ctx)
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.StatusPolicyViolation || closeErr.Reason != "refused" {
		t.Fatalf("closed with %v, want the server's policy violation", err)
	}

	dropped := relayed(t, func(_ context.Context, conn *websocket.Conn) { _ = conn.CloseNow() })
	_, _, err = dropped.Read(ctx)
	if errors.As(err, &closeErr) && closeErr.Code != websocket.StatusAbnormalClosure {
		t.Fatalf("a drop was passed on as a close frame: %v", err)
	}
	if err == nil {
		t.Fatal("the hop kept the client after the server dropped")
	}
}
