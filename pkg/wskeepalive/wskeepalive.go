// Package wskeepalive is the keepalive for one end of a coder/websocket
// connection that carries data both ways, such as an exec attach between the
// CLI and the sandbox agent that did not agree the in-band keepalive
// (pkg/execstream/keepalive, which has none of the window below). It finds a
// peer that is gone without calling a live one dead because this end was
// backed up.
//
// coder/websocket reads a pong only inside a Read, so a reader stopped behind
// a paused consumer (`| less`) holds the pong behind its data: a pong missed
// then is unread, not missing. It also gives every ping and pong it writes
// five seconds to take the connection's one writer and be written, and closes
// the connection when one that took it stalls that long: behind a data write
// blocked on a peer that is not reading, a ping could only fail, and an
// automatic pong fails the Read that answered it.
//
// So an end marks its reads and data writes on a Watch, answers pings only
// through Watch.AnswerPing (its OnPingReceived), and runs Watch.Keepalive,
// which pings only while the end is idle (a read waiting, no write pending)
// and counts a failed or missing pong only if the end stayed idle throughout.
//
// An end whose reads stopped for a while judges no ping the moment a read
// waits: an unanswered ping counts only once the read waiting has waited as
// long as the reads were stopped since the peer last answered one, up to
// maxReadStallGrace (ADR 26-12-11-473). The peer's write backed up behind the
// stops, and a segment TCP dropped then is retransmitted only when a timeout
// backed off through them comes round, so nothing may arrive for about that
// long while the peer, its write still pending, answers no ping.
package wskeepalive

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// ErrPingUnanswered is Keepalive's error when a ping went unanswered for its
// whole timeout while the end was idle.
var ErrPingUnanswered = errors.New("keepalive ping unanswered")

// maxReadStallGrace caps the time a read waits before an unanswered ping
// counts, after the end's reads stopped: Linux's longest retransmission
// timeout (TCP_RTO_MAX), the longest its TCP waits before sending a dropped
// segment again.
const maxReadStallGrace = 2 * time.Minute

// Watch records what Keepalive needs to judge an unanswered ping: whether a
// read is waiting on the socket and since when it counts as idle, and
// whether a data write is pending or has moved since. Times are on the
// monotonic clock, as offsets from epoch. The zero value is not usable; use
// NewWatch.
type Watch struct {
	epoch time.Time
	// maxGrace is maxReadStallGrace, shorter in a test.
	maxGrace time.Duration
	// judgeFrom is when the read now waiting on the socket began, plus the
	// grace stopped earned it: an unanswered ping sent from then on counts.
	// It is zero while no read is waiting: this end is handing what it read
	// to a consumer that has not taken it yet.
	judgeFrom atomic.Int64
	// readEndedAt is when the last read returned or, before the first, when
	// the Watch was made: the peer's writes back up from the moment the
	// connection is open. The reader's alone.
	readEndedAt atomic.Int64
	// stopped is how long the reads have been stopped, the time from the
	// Watch being made to the first read starting and from each read
	// returning to the next one starting, summed since the peer last
	// answered a ping.
	stopped atomic.Int64
	// writing is how many data writes are in progress; moves counts every
	// one that began or ended. A write blocked on a peer that is not reading
	// holds the websocket's writer, and no ping or pong can be sent behind it.
	writing atomic.Int32
	moves   atomic.Int64
}

// NewWatch returns a Watch with nothing reading or writing. Its reads count
// as stopped from now until the first one starts. A Watch is made before its
// websocket, which takes AnswerPing, so that count includes the handshake: a
// slow one only lengthens the grace until the peer first answers a ping.
func NewWatch() *Watch {
	w := &Watch{epoch: time.Now(), maxGrace: maxReadStallGrace}
	w.readEndedAt.Store(w.now())
	return w
}

// now is the time since epoch, never zero.
func (w *Watch) now() int64 { return int64(time.Since(w.epoch)) + 1 }

// ReadStarted marks a read now waiting on the socket; ReadEnded marks it
// returned. Reads are not concurrent.
//
// An unanswered ping counts against the peer only once the read waiting has
// waited as long as the reads were stopped since the peer last answered one,
// capped at the Watch's grace. The stops are summed, not taken one by one:
// TCP's backoff grows through a slow drain of many short stops as through one
// long one. Data arriving shows the peer live, so only a read that waits
// needs the grace, and every read gets it whole, since the quiet may come
// after the first bytes drained.
func (w *Watch) ReadStarted() {
	now := w.now()
	stopped := w.stopped.Add(now - w.readEndedAt.Load())
	w.judgeFrom.Store(now + min(stopped, int64(w.maxGrace)))
}

// ReadEnded marks the read ReadStarted marked as returned.
func (w *Watch) ReadEnded() {
	w.judgeFrom.Store(0)
	w.readEndedAt.Store(w.now())
}

// WriteStarted marks a data write begun; WriteEnded marks it returned.
func (w *Watch) WriteStarted() {
	w.moves.Add(1)
	w.writing.Add(1)
}

// WriteEnded marks a write WriteStarted marked as returned.
func (w *Watch) WriteEnded() {
	w.writing.Add(-1)
	w.moves.Add(1)
}

// Writing reports whether a data write is pending: the websocket's writer
// may be held behind a peer that is not reading, and a ping or pong written
// now could only fail.
func (w *Watch) Writing() bool { return w.writing.Load() != 0 }

// AnswerPing is the websocket's OnPingReceived (Accept's or Dial's options):
// it answers a ping only while no data write is pending. Behind a pending
// write a pong could only fail and end the connection, and a peer whose own
// read has stopped counts no pong missing.
func (w *Watch) AnswerPing(context.Context, []byte) bool { return !w.Writing() }

// idle reports whether a read is waiting on the socket and no data write is
// pending: nothing is backed up either way.
func (w *Watch) idle() bool {
	return w.judgeFrom.Load() != 0 && !w.Writing()
}

// answered records that the peer answered a ping: it had no write pending,
// so none of its data is backed up behind the reads stopped so far. The
// stops are counted again from zero, and the read waiting needs no grace.
func (w *Watch) answered() {
	w.stopped.Store(0)
	now := w.now()
	if from := w.judgeFrom.Load(); from > now {
		// A read that started or ended since is left as it marked itself.
		w.judgeFrom.CompareAndSwap(from, now)
	}
}

// Keepalive pings the peer on conn every interval until ctx is canceled, and
// returns an error when the peer is gone: the connection closed under a ping,
// or a ping failed or went unanswered for timeout while the end was idle the
// whole time, a read waiting on the socket and no data write pending, begun
// or ended.
//
// A ping is sent only while the end is idle. A ping whose timeout passes with
// the end busy at some point is given up rather than judged: its pong may be
// unread, or never sent at all, since a peer backed up behind its own write
// declines the ping (AnswerPing) and the websocket drops a declined ping for
// good. The next tick, once the end is idle again, sends a fresh one. Either
// way the connection is held back as a pipe would hold it. Nor is a ping
// judged that was sent before the read waiting had waited as long as the
// reads were stopped since the peer last answered one, capped at
// maxReadStallGrace (ReadStarted). Such a ping is still sent, so an answer
// can start that count again. The cost: a peer that dies while this end is
// backed up is left to the transport to fail the blocked write (TCP's
// retransmission timeout, many minutes on Linux defaults), or, with only the
// read stopped, is found once the consumer takes the output again and the
// read has waited out that grace. Pending is all this
// end can see: a ping written into a send buffer the peer left full with no
// write pending still stalls, and the websocket closes the connection five
// seconds into it (#1695).
func (w *Watch) Keepalive(ctx context.Context, conn *websocket.Conn, interval, timeout time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if !w.idle() {
			continue
		}
		pingCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() { result <- conn.Ping(pingCtx) }()
		err := w.awaitPong(ctx, result, timeout)
		cancel()
		if err != nil {
			return err
		}
		ticker.Reset(interval)
	}
}

// awaitPong waits for a sent ping's result, giving up on the peer only when
// the connection closed or the end stayed idle through a failed ping or the
// whole timeout (see Keepalive). A ping that failed, or whose timeout passed,
// while the end was busy is given up, and the next tick sends a fresh one:
// waiting on would judge a later idle window by a pong the peer may never
// have sent.
func (w *Watch) awaitPong(ctx context.Context, result <-chan error, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	start := w.now()
	moves := w.moves.Load()
	idleSinceStart := func() bool {
		from := w.judgeFrom.Load()
		return from != 0 && from <= start &&
			!w.Writing() && w.moves.Load() == moves
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-result:
		switch {
		case err == nil:
			w.answered()
			return nil
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, net.ErrClosed), idleSinceStart():
			return err
		}
		return nil
	case <-timer.C:
	}
	if idleSinceStart() {
		return ErrPingUnanswered
	}
	return nil
}
