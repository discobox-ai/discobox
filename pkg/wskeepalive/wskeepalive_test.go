package wskeepalive

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	// The pipe is synchronous and the server never reads, so the write stays
	// pending until the connection closes, however the test is scheduled.
	serverEnd, clientEnd := net.Pipe()
	socket := dialPipe(ctx, t, serverEnd, clientEnd, watch, func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		<-ctx.Done()
	})
	read(ctx, socket, watch)
	watch.WriteStarted()
	go func() {
		defer watch.WriteEnded()
		_ = socket.Write(ctx, websocket.MessageBinary, make([]byte, 64*1024))
	}()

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

// pipeListener is a net.Listener that hands out one end of a net.Pipe once.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// quietConn is a connection whose first read after Quiet is called delivers
// nothing for the quiet's length: TCP holding a segment it dropped for its
// retransmission timeout.
type quietConn struct {
	net.Conn
	quiet atomic.Int64
}

func (c *quietConn) Quiet(d time.Duration) { c.quiet.Store(int64(d)) }

func (c *quietConn) Read(p []byte) (int, error) {
	if d := c.quiet.Swap(0); d != 0 {
		time.Sleep(time.Duration(d))
	}
	return c.Conn.Read(p)
}

// dialPipe opens a websocket over a synchronous pipe, clientEnd to a server
// serving handler on serverEnd, with watch answering the server's pings. A
// write on either end of the pipe is pending until the other end reads it.
func dialPipe(ctx context.Context, t *testing.T, serverEnd, clientEnd net.Conn, watch *Watch, handler http.HandlerFunc) *websocket.Conn {
	t.Helper()
	listener := &pipeListener{conns: make(chan net.Conn, 1), done: make(chan struct{})}
	listener.conns <- serverEnd
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	socket, response, err := websocket.Dial(ctx, "ws://pipe/", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientEnd, nil },
		}},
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

// stallThenQuiet runs a websocket over a synchronous pipe, so a write is
// pending until the other end reads it. The peer writes the whole time,
// marking its writes and answering pings only while none is pending, as an
// exec attach's end does. This end, running the keepalive, stops reading for
// stall after each of its first stops messages (its consumer is slow to take
// the data), then reads on, and the first read after the last stop gets
// nothing for quiet. It returns the keepalive's error, nil if it called the
// peer dead at no point in the stops, the quiet or the drain after them.
func stallThenQuiet(t *testing.T, watch *Watch, stops int, stall, quiet time.Duration) error {
	t.Helper()
	const (
		interval = 50 * time.Millisecond
		timeout  = 150 * time.Millisecond
		drain    = 500 * time.Millisecond
	)
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(stops)*stall+quiet+30*time.Second)
	defer cancel()
	serverEnd, clientEnd := net.Pipe()
	conn := &quietConn{Conn: serverEnd}

	keepalive := make(chan error, 1)
	peer := NewWatch()
	socket := dialPipe(ctx, t, conn, clientEnd, peer, func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{OnPingReceived: watch.AnswerPing})
		if err != nil {
			keepalive <- err
			return
		}
		defer socket.CloseNow()
		go func() {
			err := watch.Keepalive(ctx, socket, interval, timeout)
			if err != nil {
				// The peer is gone: end the connection, as an attach does.
				_ = socket.CloseNow()
			}
			keepalive <- err
		}()
		for n := 1; ; n++ {
			watch.ReadStarted()
			_, _, err := socket.Read(ctx)
			watch.ReadEnded()
			if err != nil {
				return
			}
			if n <= stops {
				time.Sleep(stall)
			}
			if n == stops {
				conn.Quiet(quiet)
			}
		}
	})
	read(ctx, socket, peer)
	chunk := make([]byte, 1024)
	end := time.Now().Add(time.Duration(stops)*stall + quiet + drain)
	for time.Now().Before(end) {
		peer.WriteStarted()
		err := socket.Write(ctx, websocket.MessageBinary, chunk)
		peer.WriteEnded()
		if err != nil {
			return <-keepalive
		}
	}
	cancel()
	return <-keepalive
}

// This end stopped reading for a while and its peer's write backed up behind
// it. A segment TCP dropped at the stall is retransmitted only when its
// timeout, backed off through the stall, comes round again: for up to about
// the stall's length after this end reads again nothing arrives, and the
// peer, its write still pending, answers no ping. The peer is live and must
// not be called dead in that quiet (#2375).
func TestKeepaliveWaitsOutTheQuietAfterAReadStall(t *testing.T) {
	if err := stallThenQuiet(t, NewWatch(), 1, time.Second, 600*time.Millisecond); err != nil {
		t.Fatalf("keepalive = %v: a live peer quiet after a read stall was called dead", err)
	}
}

// A consumer that takes a little at a time (a paste into a command that
// reads slowly) stops the reads many times, briefly. TCP backs off through
// all of them as through one long stall, so the quiet after them is as long:
// the stops are summed, not taken one by one.
func TestKeepaliveWaitsOutTheQuietAfterManyShortStops(t *testing.T) {
	if err := stallThenQuiet(t, NewWatch(), 10, 100*time.Millisecond, 600*time.Millisecond); err != nil {
		t.Fatalf("keepalive = %v: a live peer quiet after a slow drain was called dead", err)
	}
}

// The quiet a read stall excuses is capped at TCP's longest retransmission
// timeout: a peer that dies during a stall of an hour is not left for an
// hour once this end reads again.
func TestKeepaliveExcusesNoMoreThanTheCapAfterAReadStall(t *testing.T) {
	watch := NewWatch()
	watch.maxGrace = 200 * time.Millisecond
	if err := stallThenQuiet(t, watch, 1, time.Second, 600*time.Millisecond); !errors.Is(err, ErrPingUnanswered) {
		t.Fatalf("keepalive = %v, want %v once the capped grace has passed", err, ErrPingUnanswered)
	}
}

// pastGrace reports whether a ping sent now, with the read waiting, would be
// judged.
func pastGrace(w *Watch) bool {
	from := w.judgeFrom.Load()
	return from != 0 && from <= w.now()
}

// The peer's writes back up from the moment the connection is open, so a stop
// before the first read earns the read a grace as any later stop does.
func TestAStopBeforeTheFirstReadEarnsAGrace(t *testing.T) {
	const stop = 100 * time.Millisecond
	watch := NewWatch()
	time.Sleep(stop)
	started := watch.now()
	watch.ReadStarted()
	defer watch.ReadEnded()
	if grace := time.Duration(watch.judgeFrom.Load() - started); grace < stop {
		t.Fatalf("the first read's grace is %s after a %s stop", grace, stop)
	}
}

// A peer that answers a ping had nothing backed up behind this end's stopped
// reads, so the stops are counted again from the answer, and the read
// waiting needs no grace.
func TestAnAnswerStartsTheStopsCountAgain(t *testing.T) {
	watch := NewWatch()
	watch.ReadStarted()
	watch.ReadEnded()
	time.Sleep(100 * time.Millisecond)
	watch.ReadStarted()
	defer watch.ReadEnded()
	if pastGrace(watch) {
		t.Fatal("a read right after a 100ms stop is past its grace")
	}
	answered := make(chan error, 1)
	answered <- nil
	if err := watch.awaitPong(t.Context(), answered, time.Second); err != nil {
		t.Fatalf("awaitPong = %v for an answered ping", err)
	}
	if !pastGrace(watch) {
		t.Fatal("the read waiting is still in its grace after the peer answered")
	}
	if got := watch.stopped.Load(); got != 0 {
		t.Fatalf("stopped = %s after the peer answered, want 0", time.Duration(got))
	}
}

// A busy stream whose consumer takes a little time over each read builds up
// stopped time with nothing backed up. The end goes on pinging while a read
// waits, grace or not, so the peer's answers keep starting the count again:
// were pings held back until the grace ran out, the count would outgrow the
// wait between reads and no ping would ever be sent again.
func TestKeepaliveGoesOnPingingABusyStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	watch := NewWatch()
	socket := dial(ctx, t, watch, func(socket *websocket.Conn, r *http.Request) {
		// A message every 10ms; the automatic pong answers every ping.
		go func() { _ = socket.CloseRead(r.Context()) }()
		for r.Context().Err() == nil {
			if err := socket.Write(r.Context(), websocket.MessageText, []byte("x")); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	// A healthy run sees 5 restarts within about a second, however the
	// reader is scheduled. With pings held back it sees none and runs out
	// the deadline.
	runCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	// Only ReadStarted adds to stopped and only an answer lowers it, so the
	// count found lower at a read's start than after the last one's is an
	// answer that started it again.
	var restarts atomic.Int32
	go func() {
		var last int64
		for {
			if watch.stopped.Load() < last && restarts.Add(1) == 5 {
				stop()
			}
			watch.ReadStarted()
			last = watch.stopped.Load()
			_, _, err := socket.Read(ctx)
			watch.ReadEnded()
			if err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond) // the consumer's share
		}
	}()

	// 13ms is no multiple of the stream's 10ms period, so the ticks drift
	// across it and land in the reader's waits, not locked in its busy half.
	if err := watch.Keepalive(runCtx, socket, 13*time.Millisecond, 200*time.Millisecond); err != nil {
		t.Fatalf("keepalive declared a live peer dead: %v", err)
	}
	// Not the count's final value: a reader descheduled on a loaded machine
	// backs the stream up, the pongs behind the backlog miss their timeout
	// and are given up, and the count rightly grows meanwhile.
	if got := restarts.Load(); got < 5 {
		t.Fatalf("the peer's answers started the stopped count again %d times in a busy stream, want 5", got)
	}
}
