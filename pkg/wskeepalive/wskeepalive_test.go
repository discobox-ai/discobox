package wskeepalive

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// dial opens a websocket to a server running serve, with watch answering the
// server's pings.
func dial(ctx context.Context, t *testing.T, watch *Watch, serve func(*websocket.Conn, *http.Request)) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		serve(socket, r)
	}))
	t.Cleanup(server.Close)
	socket, response, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		OnPingReceived: watch.AnswerPing,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.CloseNow() })
	return socket
}

// read runs a read on socket the whole time, marked on watch, as an end's
// one reader does.
func read(ctx context.Context, socket *websocket.Conn, watch *Watch) {
	go func() {
		for {
			watch.ReadStarted()
			_, _, err := socket.Read(ctx)
			watch.ReadEnded()
			if err != nil {
				return
			}
		}
	}()
}

// fill writes data until a write stays blocked behind a peer not reading,
// holding the websocket's writer, and returns once it has.
func fill(ctx context.Context, t *testing.T, socket *websocket.Conn, watch *Watch) {
	t.Helper()
	chunk := make([]byte, 64*1024)
	for {
		done := make(chan error, 1)
		go func() {
			watch.WriteStarted()
			defer watch.WriteEnded()
			done <- socket.Write(ctx, websocket.MessageBinary, chunk)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("write failed before backing up: %v", err)
			}
		case <-time.After(200 * time.Millisecond):
			return
		}
	}
}

func TestKeepaliveFindsUnresponsiveIdlePeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watch := NewWatch()
	// The server never reads, so it never answers a ping.
	socket := dial(ctx, t, watch, func(_ *websocket.Conn, r *http.Request) { <-r.Context().Done() })
	read(ctx, socket, watch)

	err := watch.Keepalive(ctx, socket, 10*time.Millisecond, 30*time.Millisecond)
	if !errors.Is(err, ErrPingUnanswered) {
		t.Fatalf("keepalive = %v, want %v", err, ErrPingUnanswered)
	}
}

func TestKeepaliveAnswersLivePeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watch := NewWatch()
	socket := dial(ctx, t, watch, func(socket *websocket.Conn, r *http.Request) {
		<-socket.CloseRead(r.Context()).Done()
	})
	read(ctx, socket, watch)

	runCtx, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	if err := watch.Keepalive(runCtx, socket, 10*time.Millisecond, 100*time.Millisecond); err != nil {
		t.Fatalf("keepalive declared a live peer dead: %v", err)
	}
}

// The peer stopped reading (its consumer is not taking the data), so this
// end's write blocks holding the websocket's writer. The peer is alive: a
// ping, which could not take the writer, must not call it dead.
func TestKeepaliveHoldsBehindBackedUpWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watch := NewWatch()
	socket := dial(ctx, t, watch, func(_ *websocket.Conn, r *http.Request) { <-r.Context().Done() })
	read(ctx, socket, watch)
	fill(ctx, t, socket, watch)

	if !watch.Writing() {
		t.Fatal("Writing() = false with a write blocked")
	}
	if watch.AnswerPing(ctx, nil) {
		t.Fatal("AnswerPing() = true with a write pending")
	}
	runCtx, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	if err := watch.Keepalive(runCtx, socket, 10*time.Millisecond, 30*time.Millisecond); err != nil {
		t.Fatalf("keepalive declared a live peer dead behind a backed-up write: %v", err)
	}
}

// A ping that fails after a write began during it says nothing about the
// peer: the write may have held the writer, so the ping is given up, not
// counted.
func TestAwaitPongGivesUpPingFailedAcrossWrite(t *testing.T) {
	watch := NewWatch()
	watch.ReadStarted()
	defer watch.ReadEnded()
	result := make(chan error, 1)
	go func() {
		time.Sleep(10 * time.Millisecond)
		watch.WriteStarted()
		watch.WriteEnded()
		result <- errors.New("ping failed")
	}()
	if err := watch.awaitPong(t.Context(), result, time.Second); err != nil {
		t.Fatalf("awaitPong = %v, want nil for a ping judged across a write", err)
	}
}

// A ping whose window was not idle throughout is given up, not waited on: the
// peer may have declined it while backed up behind its own write, and a
// declined ping is never answered. Judging the next, idle, window by it would
// call a live peer dead.
func TestAwaitPongGivesUpPingAcrossBusyWindow(t *testing.T) {
	watch := NewWatch()
	watch.ReadStarted()
	defer watch.ReadEnded()
	go func() {
		time.Sleep(10 * time.Millisecond)
		watch.WriteStarted()
		watch.WriteEnded()
	}()
	never := make(chan error)
	if err := watch.awaitPong(t.Context(), never, 50*time.Millisecond); err != nil {
		t.Fatalf("awaitPong = %v, want nil for a ping whose window was busy", err)
	}
}
