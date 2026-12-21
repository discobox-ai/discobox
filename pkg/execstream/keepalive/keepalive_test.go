package keepalive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// testTiming is a keepalive fast enough that a test outlasts many pings and
// silences in a second or two.
var testTiming = Timing{Interval: 50 * time.Millisecond, Silence: 300 * time.Millisecond, MaxGrace: 5 * time.Second}

// rawPeer is the far end of a Conn's pipe, speaking frames by hand. The pipe
// has no buffer: a write waits for the Conn to read it.
type rawPeer struct {
	conn  net.Conn
	pings chan uint64
	pongs chan uint64
	data  chan frame.Frame
	ended chan error
}

// newRawPeer reads the far end of conn in the background, sorting what it
// reads: pings, pongs, and every other frame.
func newRawPeer(t *testing.T, conn net.Conn) *rawPeer {
	t.Helper()
	p := &rawPeer{conn: conn, pings: make(chan uint64, 1024), pongs: make(chan uint64, 1024), data: make(chan frame.Frame, 1024), ended: make(chan error, 1)}
	go func() {
		for {
			next, err := frame.Read(conn)
			if err != nil {
				p.ended <- err
				return
			}
			switch next.Type {
			case frame.KeepalivePing:
				p.pings <- binary.BigEndian.Uint64(next.Payload)
			case frame.KeepalivePong:
				p.pongs <- binary.BigEndian.Uint64(next.Payload)
			default:
				p.data <- next
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return p
}

func (p *rawPeer) write(t *testing.T, typ byte, payload []byte) {
	t.Helper()
	if err := frame.Write(p.conn, typ, payload); err != nil {
		t.Fatalf("peer write: %v", err)
	}
}

func counter(n uint64) []byte {
	var b [counterSize]byte
	binary.BigEndian.PutUint64(b[:], n)
	return b[:]
}

func newPair(t *testing.T, side Side, timing Timing) (*Conn, net.Conn) {
	t.Helper()
	near, far := net.Pipe()
	c := New(t.Context(), near, side, timing)
	t.Cleanup(func() { _ = c.Close() })
	return c, far
}

// readFrames reads c until a read fails, sending each frame it returns and,
// last, the error.
func readFrames(c *Conn) (<-chan frame.Frame, <-chan error) {
	frames := make(chan frame.Frame, 1024)
	result := make(chan error, 1)
	go func() {
		for {
			next, err := c.ReadFrame()
			if err != nil {
				result <- err
				return
			}
			frames <- next
		}
	}()
	return frames, result
}

// A ping read between two data frames is answered with a pong for it, and
// neither keepalive frame reaches the reader.
func TestKeepaliveFramesAreAnsweredAndStripped(t *testing.T) {
	c, far := newPair(t, Agent, Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour})
	peer := newRawPeer(t, far)
	frames, _ := readFrames(c)

	peer.write(t, frame.Stdout, []byte("a"))
	peer.write(t, frame.KeepalivePing, counter(7))
	peer.write(t, frame.KeepalivePong, counter(1))
	peer.write(t, frame.Stdout, []byte("b"))

	for _, want := range []string{"a", "b"} {
		select {
		case got := <-frames:
			if got.Type != frame.Stdout || string(got.Payload) != want {
				t.Fatalf("read frame %d %q, want Stdout %q", got.Type, got.Payload, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("frame %q never read", want)
		}
	}
	select {
	case n := <-peer.pongs:
		if n != 7 {
			t.Fatalf("pong %d, want 7", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ping was not answered")
	}
}

// A keepalive frame of the wrong size is a protocol error, not a frame for
// the reader.
func TestAKeepaliveFrameOfTheWrongSizeFailsTheRead(t *testing.T) {
	c, far := newPair(t, Agent, Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour})
	peer := newRawPeer(t, far)
	_, result := readFrames(c)
	// The reader stops at the header, so the payload's write on the pipe
	// never completes.
	go func() { _ = frame.Write(peer.conn, frame.KeepalivePing, []byte{1}) }()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("read succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a malformed ping did not fail the read")
	}
}

// Probe returns once a pong answers its ping, and an end pings on its own
// every interval.
func TestProbeWaitsForAPongThatAnswersIt(t *testing.T) {
	agent, client := pairOfConns(t, testTiming)
	_, agentRead := readFrames(agent)
	_, clientRead := readFrames(client)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 3 {
		if err := client.Probe(ctx); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if err := agent.Probe(ctx); err != nil {
			t.Fatalf("probe: %v", err)
		}
	}
	select {
	case err := <-agentRead:
		t.Fatalf("agent read ended: %v", err)
	case err := <-clientRead:
		t.Fatalf("client read ended: %v", err)
	default:
	}
}

func pairOfConns(t *testing.T, timing Timing) (agent, client *Conn) {
	t.Helper()
	near, far := net.Pipe()
	agent = New(t.Context(), near, Agent, timing)
	client = New(t.Context(), far, Client, timing)
	t.Cleanup(func() {
		_ = agent.Close()
		_ = client.Close()
	})
	return agent, client
}

// A client that stops reading (its output paused, behind `| less`) for many
// silences holds the agent's output back as a pipe would: the agent's writes
// wait, its keepalive frames wait behind them, nothing is judged, and every
// byte arrives once the client reads again (#1695). On a pipe with no buffer
// at all, every write waits for the reader.
func TestAPausedPeerHoldsTheStreamAndLosesNothing(t *testing.T) {
	agent, client := pairOfConns(t, testTiming)
	_, agentRead := readFrames(agent)
	const chunks = 64
	chunk := bytes.Repeat([]byte("x"), 16*1024)
	written := make(chan error, 1)
	go func() {
		for range chunks {
			if err := agent.WriteFrame(frame.Stdout, chunk); err != nil {
				written <- err
				return
			}
		}
		written <- agent.WriteFrame(frame.Exit, []byte(`{"status":"exited"}`))
	}()

	time.Sleep(5 * testTiming.Silence)

	var got int
	for {
		next, err := client.ReadFrame()
		if err != nil {
			t.Fatalf("client read after the pause, %d bytes in: %v", got, err)
		}
		if next.Type == frame.Exit {
			break
		}
		got += len(next.Payload)
	}
	if got != chunks*len(chunk) {
		t.Fatalf("read %d bytes, want %d", got, chunks*len(chunk))
	}
	if err := <-written; err != nil {
		t.Fatalf("agent write: %v", err)
	}
	// The client closes the attach once it has read the exit.
	select {
	case err := <-agentRead:
		if errors.Is(err, ErrPeerGone) {
			t.Fatalf("agent took a paused client for gone: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not close the attach after reading the exit")
	}
}

// A peer that sends nothing at all while a read waits is taken for gone once
// the silence has passed, and not before.
func TestASilentPeerIsTakenForGone(t *testing.T) {
	c, far := newPair(t, Agent, testTiming)
	newRawPeer(t, far)
	started := time.Now()
	_, result := readFrames(c)
	select {
	case err := <-result:
		if !errors.Is(err, ErrPeerGone) {
			t.Fatalf("read ended with %v, want ErrPeerGone", err)
		}
		if waited := time.Since(started); waited < testTiming.Silence {
			t.Fatalf("taken for gone after %s, before the %s silence", waited, testTiming.Silence)
		}
	case <-time.After(10 * testTiming.Silence):
		t.Fatal("a silent peer was not taken for gone")
	}
	if err := c.WriteFrame(frame.Stdout, []byte("x")); err == nil {
		t.Fatal("a write to a peer taken for gone succeeded")
	}
}

// A read that follows a stop of the reads waits out the silence and the
// stop's length on top (TCP may hold a segment it dropped meanwhile back for
// about that long), unless a pong to a ping written since clears it.
func TestAReadAfterAStopWaitsOutTheStop(t *testing.T) {
	const stop = 1500 * time.Millisecond
	for _, answer := range []bool{false, true} {
		name := "unanswered"
		if answer {
			name = "answered"
		}
		t.Run(name, func(t *testing.T) {
			c, far := newPair(t, Agent, testTiming)
			peer := newRawPeer(t, far)
			go func() { _ = frame.Write(far, frame.Stdout, []byte("a")) }()
			if _, err := c.ReadFrame(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(stop)
			resumed := time.Now()
			_, result := readFrames(c)
			from := resumed
			if answer {
				// A ping written after the reads resumed, answered.
				var latest uint64
				deadline := time.After(5 * time.Second)
				for latest == 0 {
					select {
					case n := <-peer.pings:
						if time.Since(resumed) > testTiming.Interval {
							latest = n
						}
					case <-deadline:
						t.Fatal("no ping after the reads resumed")
					}
				}
				peer.write(t, frame.KeepalivePong, counter(latest))
				from = time.Now()
			}
			select {
			case err := <-result:
				if !errors.Is(err, ErrPeerGone) {
					t.Fatalf("read ended with %v, want ErrPeerGone", err)
				}
				waited := time.Since(from)
				if !answer && waited < testTiming.Silence+stop-100*time.Millisecond {
					t.Fatalf("taken for gone %s after the reads resumed, before the silence and the %s stop", waited, stop)
				}
				if answer && waited > testTiming.Silence+stop/2 {
					t.Fatalf("taken for gone %s after an answered ping, want about the %s silence", waited, testTiming.Silence)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("a silent peer was not taken for gone")
			}
		})
	}
}

// A stop of the reads before the first one counts toward the grace as any
// later stop does: the peer's writes back up from the moment the connection
// is open, so the quiet TCP leaves after the stop is as long.
func TestAStopBeforeTheFirstReadEarnsAGrace(t *testing.T) {
	const stop = 4 * 300 * time.Millisecond
	c, far := newPair(t, Client, testTiming)
	peer := newRawPeer(t, far)

	time.Sleep(stop)
	frames, result := readFrames(c)
	// The first bytes drained, then the quiet: longer than the silence, and
	// well within the stop.
	peer.write(t, frame.Stdout, []byte("a"))
	<-frames
	select {
	case err := <-result:
		t.Fatalf("a live peer was taken for gone (%v) within the %s its reads were stopped", err, stop)
	case <-time.After(2 * testTiming.Silence):
	}
	peer.write(t, frame.Stdout, []byte("b"))
	select {
	case got := <-frames:
		if string(got.Payload) != "b" {
			t.Fatalf("read %q, want b", got.Payload)
		}
	case err := <-result:
		t.Fatalf("the read ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the peer's next frame was never read")
	}
}

// A client closes the connection once it has read an exit frame.
func TestAClientClosesOnceItHasReadTheExit(t *testing.T) {
	c, far := newPair(t, Client, Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour})
	peer := newRawPeer(t, far)
	go func() { _ = frame.Write(far, frame.Exit, []byte(`{"status":"exited"}`)) }()
	next, err := c.ReadFrame()
	if err != nil || next.Type != frame.Exit {
		t.Fatalf("read %d (err %v), want the exit", next.Type, err)
	}
	select {
	case err := <-peer.ended:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("peer read ended with %v, want EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not close after reading the exit")
	}
}

// An agent's Close with no exit written closes the connection at once: a
// stream that ended without an exit is closed so the client reconnects.
func TestAnAgentsCloseWithNoExitClosesAtOnce(t *testing.T) {
	c, far := newPair(t, Agent, Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour})
	peer := newRawPeer(t, far)
	_, result := readFrames(c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ended := range []<-chan error{peer.ended, result} {
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the connection stayed open after a Close with no exit written")
		}
	}
}

// On the agent's end, a Close after the exit (the host stream closes the conn
// it served once it has written the exit) leaves the connection open, the
// keepalive going, until the client closes it.
func TestAnAgentsCloseAfterTheExitWaitsForTheClient(t *testing.T) {
	c, far := newPair(t, Agent, testTiming)
	peer := newRawPeer(t, far)
	_, result := readFrames(c)
	if err := c.WriteFrame(frame.Exit, []byte(`{"status":"exited"}`)); err != nil {
		t.Fatal(err)
	}
	<-peer.data
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// The client is alive and pinging; the agent's end stays open.
	stopPinging := make(chan struct{})
	go func() {
		for n := uint64(1); ; n++ {
			select {
			case <-stopPinging:
				return
			case <-time.After(testTiming.Interval):
			}
			if frame.Write(far, frame.KeepalivePing, counter(n)) != nil {
				return
			}
		}
	}()
	select {
	case err := <-peer.ended:
		t.Fatalf("the agent closed the connection after the exit: %v", err)
	case err := <-result:
		t.Fatalf("the agent's read ended after the exit: %v", err)
	case <-time.After(3 * testTiming.Silence):
	}
	close(stopPinging)
	_ = far.Close()
	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent's end stayed open after the client closed")
	}
}

// A probe whose ping cannot even be written before its deadline, the frame
// writer held behind a peer that is not reading, measured nothing: it is
// skipped, not failed.
func TestAProbeWhosePingCannotBeWrittenIsSkipped(t *testing.T) {
	c, far := newPair(t, Client, Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour})
	// Nothing reads far: the pipe has no buffer, so the input write holds the
	// frame writer.
	go func() { _ = c.WriteFrame(frame.Input, []byte("held")) }()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := c.Probe(ctx); !errors.Is(err, execstream.ErrProbeSkipped) {
		t.Fatalf("probe = %v, want ErrProbeSkipped", err)
	}
	_ = far.Close()
}

// After an agent's Close after the exit, which leaves the connection open for
// the client, nothing the client sends reaches a caller, and the client is read even with no caller reading (a
// host stream whose reader has already stopped), so its close is seen.
func TestAnAgentsCloseAfterTheExitDrainsTheClient(t *testing.T) {
	quiet := Timing{Interval: time.Hour, Silence: time.Hour, MaxGrace: time.Hour}
	for _, reading := range []bool{true, false} {
		name := "no reader"
		if reading {
			name = "a reader waiting"
		}
		t.Run(name, func(t *testing.T) {
			c, far := newPair(t, Agent, quiet)
			peer := newRawPeer(t, far)
			if err := c.WriteFrame(frame.Exit, []byte(`{"status":"exited"}`)); err != nil {
				t.Fatal(err)
			}
			<-peer.data
			var frames <-chan frame.Frame
			var result <-chan error
			if reading {
				frames, result = readFrames(c)
			}
			_ = c.Close()
			// The pipe has no buffer: these writes complete only if the
			// agent's end reads them.
			for range 3 {
				peer.write(t, frame.Input, []byte("after the exit"))
			}
			_ = far.Close()
			if reading {
				select {
				case next := <-frames:
					t.Fatalf("a caller read frame %d after the Close", next.Type)
				case <-result:
				case <-time.After(5 * time.Second):
					t.Fatal("the waiting read did not end after the client closed")
				}
			}
			select {
			case <-c.done:
			case <-time.After(5 * time.Second):
				t.Fatal("the agent's end stayed open after the client closed")
			}
		})
	}
}
