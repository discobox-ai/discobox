// Package keepalive is the in-band keepalive of an exec attach whose
// websocket agreed Subprotocol (ADR 26-11-24-684): its pings and pongs are
// frames in the attach's own stream (frame.KeepalivePing and
// frame.KeepalivePong), not websocket control frames, so they queue behind
// output and input exactly as data does and nothing about them has a fixed
// deadline. coder/websocket gives every control frame five seconds and closes
// the connection when one stalls that long, which a paused client's full send
// path makes happen with no write pending (#1695).
//
// Conn is one end of such an attach, the sandbox agent's or a client's. Every
// frame it sends goes through one frame writer, a lock held for one whole
// frame. It pings at least every Timing.Interval from a goroutine of its own,
// answers a ping by queueing a pong (a pong not yet written is replaced by one
// for the newer ping, which answers both), and strips the keepalive frames it
// reads before its caller sees them.
//
// A peer is taken for gone only when a read has waited on the connection for
// Timing.Silence with nothing at all arriving. A live peer writes at least
// every Interval unless its writer is blocked, and it blocks only on the path
// toward this end, which fills only while this end is not reading, and then
// no read is waiting. A missing pong judges nothing: pongs time Probe only.
//
// A read that follows a stop of the reads waits out a grace as well, the
// stops' sum, capped at Timing.MaxGrace (ADR 26-12-11-473): TCP may hold back
// a segment it dropped while the reads were stopped for about that long. A
// pong clears the stops counted before the ping it answers was written: it
// arrived behind everything the peer had sent by then.
package keepalive

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// Subprotocol is the websocket subprotocol an exec attach's client asks for
// to carry the keepalive in-band. Its timing (DefaultTiming.Interval) is part
// of it: changing that is a new subprotocol name.
const Subprotocol = "discobox-exec-keepalive"

// Timing is a Conn's keepalive timing.
type Timing struct {
	// Interval is how often the end pings, at least.
	Interval time.Duration
	// Silence is how long a read waits with nothing arriving before the peer
	// is taken for gone: the peer's Interval plus slack.
	Silence time.Duration
	// MaxGrace caps the grace a read earns from the reads stopped before it.
	MaxGrace time.Duration
}

// DefaultTiming is the subprotocol's timing. MaxGrace is Linux's longest
// retransmission timeout (TCP_RTO_MAX).
var DefaultTiming = Timing{Interval: 30 * time.Second, Silence: 40 * time.Second, MaxGrace: 2 * time.Minute}

// ErrPeerGone is the error a Conn's reads and writes return once a read has
// waited out its silence with nothing arriving.
var ErrPeerGone = errors.New("exec attach peer sent nothing for the keepalive's silence")

// Side is which end of the attach a Conn is.
type Side int

const (
	// Agent is the sandbox agent's end. After it has written an exit frame
	// it writes nothing but keepalive frames and leaves the close to the
	// client: Close then closes the connection only once the client has
	// closed it, been found gone or the Conn's context ended, and Linger
	// waits for that.
	Agent Side = iota
	// Client is a client's end. It closes the connection once it has read an
	// exit frame, so the agent's answering close reaches a client that reads.
	Client
)

const counterSize = 8

// Conn is one end of an exec attach over a websocket that agreed Subprotocol.
// conn is the websocket as a byte stream (websocket.NetConn). Reads are not
// concurrent; writes may be.
type Conn struct {
	conn   net.Conn
	side   Side
	timing Timing
	epoch  time.Time

	// writeMu is the frame writer: held for the writing of one whole frame.
	writeMu     sync.Mutex
	exitWritten atomic.Bool

	// readMu is held by each read of the connection's frames, Next's loop
	// and every read of a payload, so a drain after Close never interleaves
	// with a caller's read. payload is what is left unread of the frame Next
	// last returned.
	readMu  sync.Mutex
	payload io.LimitedReader

	// deadline is when the read now waiting is judged (monotonic, as an
	// offset from epoch); zero while no read waits. judgeAt is when judge
	// next looks, and judgeWake wakes it sooner, for a deadline before that.
	deadline  atomic.Int64
	judgeAt   atomic.Int64
	judgeWake chan struct{}
	// readEndedAt is when the last read returned, zero before the first.
	readEndedAt atomic.Int64
	// stopped is the sum of the time the reads were stopped, from each read
	// returning to the next one starting, since the Conn began; cleared is
	// the part of it a pong has cleared. The grace is stopped - cleared.
	stopped atomic.Int64
	cleared atomic.Int64

	// pinged is the highest ping counter asked for (by the interval or
	// Probe), pingWritten the highest written; pongDue the highest peer ping
	// not yet answered. wake tells the sender either moved.
	pinged      atomic.Uint64
	pingWritten atomic.Uint64
	pongDue     atomic.Uint64
	wake        chan struct{}

	// mu guards the pings written and not yet answered (counter and the
	// stopped sum at its writing), and the highest counter a pong answered,
	// whose channel is closed and replaced on each answer.
	mu         sync.Mutex
	unanswered []sentPing
	answered   uint64
	answeredCh chan struct{}

	ctx       context.Context
	readDone  chan struct{}
	readOnce  sync.Once
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
	lingering atomic.Bool
	gone      atomic.Bool
}

type sentPing struct {
	counter uint64
	stopped int64
}

// New makes a Conn over conn, the websocket of an attach that agreed
// Subprotocol, for its side, and starts its keepalive. ctx bounds it: when
// ctx ends the Conn stops pinging (the caller closes conn).
func New(ctx context.Context, conn net.Conn, side Side, timing Timing) *Conn {
	c := &Conn{
		conn:       conn,
		side:       side,
		timing:     timing,
		epoch:      time.Now(),
		wake:       make(chan struct{}, 1),
		judgeWake:  make(chan struct{}, 1),
		answeredCh: make(chan struct{}),
		ctx:        ctx,
		readDone:   make(chan struct{}),
		done:       make(chan struct{}),
	}
	go c.send(ctx)
	go c.judge()
	return c
}

// now is the time since epoch, never zero.
func (c *Conn) now() int64 { return int64(time.Since(c.epoch)) + 1 }

// read is one read of the connection: Next's and ReadFrame's reads go
// through it. It marks the read waiting, so judge can find a silent peer.
func (c *Conn) read(p []byte) (int, error) {
	now := c.now()
	stopped := c.stopped.Load()
	if ended := c.readEndedAt.Load(); ended != 0 {
		stopped = c.stopped.Add(now - ended)
	}
	grace := min(max(stopped-c.cleared.Load(), 0), int64(c.timing.MaxGrace))
	deadline := now + int64(c.timing.Silence) + grace
	c.deadline.Store(deadline)
	if deadline < c.judgeAt.Load() {
		// A pong cleared the grace judge is waiting out.
		select {
		case c.judgeWake <- struct{}{}:
		default:
		}
	}
	n, err := c.conn.Read(p)
	c.deadline.Store(0)
	c.readEndedAt.Store(c.now())
	if err != nil {
		if c.gone.Load() {
			err = ErrPeerGone
		}
		c.readOnce.Do(func() { close(c.readDone) })
	}
	return n, err
}

type connReader struct{ c *Conn }

func (r connReader) Read(p []byte) (int, error) { return r.c.read(p) }

// payloadReader reads what is left of the frame Next returned, each read
// under readMu, so it never interleaves with a drain after Close.
type payloadReader struct{ c *Conn }

func (r payloadReader) Read(p []byte) (int, error) {
	r.c.readMu.Lock()
	defer r.c.readMu.Unlock()
	return r.c.payload.Read(p)
}

// Next reads up to the next frame that is not a keepalive frame and returns
// its type and size, leaving its payload to be read from payload before Next
// is called again (what is left unread is skipped then). Keepalive frames are
// handled here: a ping is answered by queueing a pong, a pong is recorded.
func (c *Conn) Next() (typ byte, size int, payload io.Reader, err error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	typ, size, err = c.nextLocked()
	if err != nil {
		return 0, 0, nil, err
	}
	return typ, size, payloadReader{c}, nil
}

// nextLocked is Next under readMu. After an agent's Close that waits for the
// client (Close), it returns no frame at all: it reads and drops what the
// client sends, keepalive frames still handled, until a read fails.
func (c *Conn) nextLocked() (byte, int, error) {
	r := connReader{c}
	if c.payload.N > 0 {
		if _, err := io.Copy(io.Discard, &c.payload); err != nil {
			return 0, 0, err
		}
	}
	for {
		typ, size, err := frame.ReadHeader(r)
		if err != nil {
			return 0, 0, err
		}
		switch typ {
		case frame.KeepalivePing, frame.KeepalivePong:
			if size != counterSize {
				return 0, 0, fmt.Errorf("keepalive frame type %d has a %d-byte payload, want %d", typ, size, counterSize)
			}
			var counter [counterSize]byte
			if _, err := io.ReadFull(r, counter[:]); err != nil {
				return 0, 0, err
			}
			n := binary.BigEndian.Uint64(counter[:])
			if typ == frame.KeepalivePing {
				raise(&c.pongDue, n)
				c.signal()
			} else {
				c.pong(n)
			}
			continue
		}
		if c.lingering.Load() {
			if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
				return 0, 0, err
			}
			continue
		}
		c.payload = io.LimitedReader{R: r, N: int64(size)}
		return typ, size, nil
	}
}

// ReadFrame reads the next frame that is not a keepalive frame, whole. On a
// client's end an exit frame closes the connection once it is read.
func (c *Conn) ReadFrame() (frame.Frame, error) {
	c.readMu.Lock()
	typ, size, err := c.nextLocked()
	if err != nil {
		c.readMu.Unlock()
		return frame.Frame{}, err
	}
	data := make([]byte, size)
	_, err = io.ReadFull(&c.payload, data)
	c.readMu.Unlock()
	if err != nil {
		return frame.Frame{}, err
	}
	if typ == frame.Exit && c.side == Client {
		go func() { _ = c.Close() }()
	}
	return frame.Frame{Type: typ, Payload: data}, nil
}

// WriteFrame writes one frame through the frame writer.
func (c *Conn) WriteFrame(typ byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := frame.Write(c.conn, typ, payload); err != nil {
		return c.writeErr(err)
	}
	if typ == frame.Exit {
		c.exitWritten.Store(true)
	}
	return nil
}

func (c *Conn) writeErr(err error) error {
	if c.gone.Load() {
		return ErrPeerGone
	}
	return err
}

// Probe sends a ping and waits for a pong that answers it: the round trip,
// including any wait behind output or input already queued on the
// connection. It is never skipped up front for a pending write. When ctx
// ends before its ping could even be written, the frame writer held by input
// backed up behind a command that is not reading, it returns
// execstream.ErrProbeSkipped: nothing left this end, so nothing was measured
// (execstream.Prober).
func (c *Conn) Probe(ctx context.Context) error {
	n := c.pinged.Add(1)
	c.signal()
	for {
		c.mu.Lock()
		answered, ch := c.answered, c.answeredCh
		c.mu.Unlock()
		if answered >= n {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			if c.pingWritten.Load() < n {
				return execstream.ErrProbeSkipped
			}
			return ctx.Err()
		case <-c.done:
			return net.ErrClosed
		}
	}
}

// Linger is what the agent's end does before it ends an attach whose exit
// frame it has written: it waits for the client to close, while its reads go
// on (the caller's), so the client's close is read and a client that is gone
// is still found. It returns at once when no exit frame was written: a stream
// that ended without one is closed at once, so the client reconnects.
func (c *Conn) Linger(ctx context.Context) {
	if c.side != Agent || !c.exitWritten.Load() {
		return
	}
	select {
	case <-c.readDone:
	case <-c.done:
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
}

// ReadDone is closed once a read of the connection has failed: the peer
// closed it, it was found gone, or it broke.
func (c *Conn) ReadDone() <-chan struct{} { return c.readDone }

// Close stops the keepalive and closes the connection. On the agent's end
// after an exit frame it only arranges that: the close is the client's (ADR
// 26-11-24-684 §7), since the agent's own would be a control write under
// coder/websocket's five-second bound behind whatever a paused client left
// queued. From the Close on no frame reaches a caller: the client is read and
// what it sends dropped, by a caller's read already waiting or by the Conn
// itself, keepalive frames still handled, so its close is read and a client
// that is gone is still found. The connection is closed once a read fails
// (the client closed it or broke), the client is found gone, or the Conn's
// context ends, and a caller's read waiting returns then, not at the Close:
// the exception execstream.Conn's contract names. Whoever closes it, the host
// stream included, closes it so.
func (c *Conn) Close() error {
	if c.side == Agent && c.exitWritten.Load() {
		if c.lingering.CompareAndSwap(false, true) {
			go c.drain()
		}
		return nil
	}
	return c.closeNow()
}

// drain reads and drops what the client sends after an agent's Close, then
// closes the connection. A caller's read in progress holds readMu and drains
// the same way until its read fails.
func (c *Conn) drain() {
	stop := context.AfterFunc(c.ctx, func() { _ = c.closeNow() })
	defer stop()
	c.readMu.Lock()
	for {
		if _, _, err := c.nextLocked(); err != nil {
			break
		}
	}
	c.readMu.Unlock()
	_ = c.closeNow()
}

// closeNow stops the keepalive and closes the connection.
func (c *Conn) closeNow() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}

func (c *Conn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// pong records the peer's answer to every ping up to n: the stops counted
// before the latest of them was written are cleared, and Probe is told.
func (c *Conn) pong(n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n <= c.answered {
		return
	}
	var stopped int64 = -1
	i := 0
	for ; i < len(c.unanswered) && c.unanswered[i].counter <= n; i++ {
		stopped = c.unanswered[i].stopped
	}
	c.unanswered = c.unanswered[i:]
	if stopped >= 0 {
		for {
			cleared := c.cleared.Load()
			if stopped <= cleared || c.cleared.CompareAndSwap(cleared, stopped) {
				break
			}
		}
	}
	c.answered = n
	close(c.answeredCh)
	c.answeredCh = make(chan struct{})
}

// send pings every Interval and writes the pings Probe asks for and the pongs
// the peer's pings are owed, through the frame writer, from a goroutine that
// never waits on the reader. While a write is blocked behind the peer, newer
// asks collapse into the next write: no new ping is queued while one is
// unwritten.
func (c *Conn) send(ctx context.Context) {
	ticker := time.NewTicker(c.timing.Interval)
	defer ticker.Stop()
	var pingSent, pongSent uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
			c.pinged.Add(1)
		case <-c.wake:
		}
		for {
			if due := c.pongDue.Load(); due > pongSent {
				if err := c.writeCounter(frame.KeepalivePong, due); err != nil {
					_ = c.closeNow()
					return
				}
				pongSent = due
				continue
			}
			if asked := c.pinged.Load(); asked > pingSent {
				c.mu.Lock()
				c.unanswered = append(c.unanswered, sentPing{counter: asked, stopped: c.stopped.Load()})
				c.mu.Unlock()
				if err := c.writeCounter(frame.KeepalivePing, asked); err != nil {
					_ = c.closeNow()
					return
				}
				c.pingWritten.Store(asked)
				pingSent = asked
				continue
			}
			break
		}
	}
}

func (c *Conn) writeCounter(typ byte, n uint64) error {
	var counter [counterSize]byte
	binary.BigEndian.PutUint64(counter[:], n)
	return c.WriteFrame(typ, counter[:])
}

// judge closes the connection once a read has waited past its deadline with
// nothing arriving.
func (c *Conn) judge() {
	timer := time.NewTimer(c.timing.Silence)
	defer timer.Stop()
	for {
		now := c.now()
		wait := c.timing.Silence
		deadline := c.deadline.Load()
		if deadline != 0 {
			wait = time.Duration(deadline - now)
			if wait <= 0 {
				c.gone.Store(true)
				_ = c.closeNow()
				return
			}
		}
		c.judgeAt.Store(now + int64(wait))
		// A read that set its deadline before judgeAt was stored may have
		// missed waking judge: look again. One after it wakes judge itself.
		if c.deadline.Load() != deadline {
			continue
		}
		timer.Reset(wait)
		select {
		case <-c.done:
			return
		case <-timer.C:
		case <-c.judgeWake:
		}
	}
}

// raise sets v to n when n is greater.
func raise(v *atomic.Uint64, n uint64) {
	for {
		old := v.Load()
		if n <= old || v.CompareAndSwap(old, n) {
			return
		}
	}
}
