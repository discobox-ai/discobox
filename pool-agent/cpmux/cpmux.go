// Package cpmux multiplexes the control-plane channel over a single duplex
// byte stream.
//
// Some pool transports can only be dialed inward: a wslc guest is reached by
// spawning a process and relaying its stdio, and nothing in the guest can open
// a connection back to the host. That breaks the one hop that must run the
// other way — the pool agent registering with, and reporting to, the control
// plane.
//
// One multiplexed session over one such stream fixes both directions at once,
// because a stream multiplexer is symmetric: either end may open a stream. The
// host opens streams to reach the agent's API; the guest opens streams to reach
// the control plane. Neither side needs a listener the other can dial.
//
// Only control-plane traffic belongs here. Docker traffic keeps its own
// per-connection transport: it carries image loads and build contexts, and
// funneling that bulk through the same session would let it head-of-line block
// the agent's heartbeats.
//
// Half-close is preserved end to end. yamux's Stream.Close sends FIN and keeps
// reads working ("LocalClose only prohibits further local writes"), so it is
// exposed here as CloseWrite — the convention HTTP and the Docker API depend on.
package cpmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// TargetControlPlane is the target a guest names when it opens a stream toward
// the control plane. Host-opened streams instead name a guest-side address,
// using the same "tcp:host:port" and "unix:/path" vocabulary as the bridge.
const TargetControlPlane = "control-plane"

// keepAliveInterval is how often each end pings the other. writeTimeout is how
// long a ping may go unanswered before the session is given up, how long a
// stream's write may wait to be sent before that write fails, and how long an
// accepted stream may take to name its target.
//
// The channel crosses a third party's edge, over a link that may be busy, and
// stalls of many seconds that recover on their own happen there. Giving up on
// one fails every request on the channel, so the timeout is three times
// yamux's 10 seconds. A pool whose status has not arrived for 90 seconds is
// taken to have stopped answering, and a pool sends one every 30 seconds. A
// dead channel is noticed after up to an interval and a timeout, so the two
// together stay under 60 seconds.
const (
	keepAliveInterval = 15 * time.Second
	writeTimeout      = 30 * time.Second
)

// maxTargetLength bounds the per-stream header so a malformed peer cannot make
// the reader allocate without limit.
const maxTargetLength = 512

// Session is a multiplexed control-plane channel. Both ends may open streams.
type Session struct {
	inner *yamux.Session
	meter *meter
	// cause is why keepalive gave the session up, nil when it did not.
	cause atomic.Pointer[error]

	// targetTimeout is how long an accepted stream may take to name its target.
	targetTimeout time.Duration
	// The first Accept starts acceptStreams, which hands each named stream to
	// accepted. ended is closed, after endErr is set, when the session is over.
	accepting sync.Once
	accepted  chan acceptedStream
	ended     chan struct{}
	endErr    error
}

type acceptedStream struct {
	conn   *streamConn
	target string
}

// Client starts the session end that initiates the underlying connection. Use
// it on the host, which spawns the guest helper and owns its stdio.
func Client(conn net.Conn, monitor Monitor) (*Session, error) {
	s, err := start(yamux.Client, conn, monitor, keepAliveInterval, writeTimeout, stallAfter)
	if err != nil {
		return nil, fmt.Errorf("start control-plane mux client: %w", err)
	}
	return s, nil
}

// Server starts the other end. Use it in the guest helper.
func Server(conn net.Conn, monitor Monitor) (*Session, error) {
	s, err := start(yamux.Server, conn, monitor, keepAliveInterval, writeTimeout, stallAfter)
	if err != nil {
		return nil, fmt.Errorf("start control-plane mux server: %w", err)
	}
	return s, nil
}

func start(side func(io.ReadWriteCloser, *yamux.Config) (*yamux.Session, error), conn net.Conn, monitor Monitor, interval, timeout, stall time.Duration) (*Session, error) {
	logger := monitor.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cfg := yamux.DefaultConfig()
	// The session pings for itself (keepAlive), to see how long each takes.
	cfg.EnableKeepAlive = false
	cfg.ConnectionWriteTimeout = timeout
	// yamux closes the session when a stream it opened is not acknowledged in
	// time. A stream whose open frame could not be sent within the write timeout
	// is never acknowledged, so one stream's failure would end the channel. The
	// keepalive is what finds a dead peer.
	cfg.StreamOpenTimeout = 0
	// yamux logs to stderr by default, which would interleave with the guest
	// helper's own output.
	cfg.LogOutput = io.Discard
	metered := newMeter(conn, logger, monitor.Dumps, stall)
	inner, err := side(metered, cfg)
	if err != nil {
		return nil, err
	}
	s := &Session{
		inner:         inner,
		meter:         metered,
		targetTimeout: timeout,
		accepted:      make(chan acceptedStream),
		ended:         make(chan struct{}),
	}
	// The underlying transport is a relayed pipe with no independent liveness
	// signal, so the session's own keepalive is what detects a dead peer.
	go s.keepAlive(interval)
	return s, nil
}

// keepAlive pings the peer every interval until the session ends, ending it
// when a ping goes unanswered. A ping that takes long enough to be a stall is
// logged, and the goroutines are dumped while it is still unanswered.
func (s *Session) keepAlive(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	logger := s.meter.logger
	for {
		select {
		case <-s.inner.CloseChan():
			return
		case <-ticker.C:
		}
		sent := time.Now()
		slow := time.AfterFunc(s.meter.stallAfter, func() {
			logger.Warn("control-plane channel ping is unanswered", "after", time.Since(sent), "state", s.meter.state().String())
			s.meter.dump("A control-plane channel ping was unanswered for " + s.meter.stallAfter.String())
		})
		_, err := s.inner.Ping()
		answered := slow.Stop()
		if err != nil {
			if s.inner.IsClosed() {
				return
			}
			cause := fmt.Errorf("keepalive timeout: ping failed after %s: %w", time.Since(sent).Round(time.Millisecond), err)
			s.meter.fail()
			s.cause.Store(&cause)
			_ = s.inner.Close()
			return
		}
		if !answered {
			logger.Warn("control-plane channel ping answered late", "rtt", time.Since(sent))
		}
	}
}

// Dial opens a stream and asks the far side to connect it to target.
func (s *Session) Dial(ctx context.Context, target string) (net.Conn, error) {
	if strings.TrimSpace(target) == "" {
		return nil, errors.New("cpmux: target is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := s.inner.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("open control-plane stream: %w", err)
	}
	conn := &streamConn{Stream: raw, meter: s.meter, dialed: true}
	s.meter.opened(conn)
	if err := writeTarget(raw, target); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// Accept returns the next stream the far side opened, together with the target
// it named. It returns an error only when the session has ended: a stream that
// fails costs only its own request.
func (s *Session) Accept() (net.Conn, string, error) {
	s.accepting.Do(func() { go s.acceptStreams() })
	select {
	case next := <-s.accepted:
		s.meter.opened(next.conn)
		return next.conn, next.target, nil
	case <-s.ended:
		return nil, "", s.lost(s.endErr)
	}
}

// acceptStreams takes each stream the far side opens until the session ends.
func (s *Session) acceptStreams() {
	for {
		raw, err := s.inner.AcceptStream()
		if err != nil {
			if s.inner.IsClosed() {
				s.endErr = err
				close(s.ended)
				return
			}
			// Acknowledging this one stream failed. yamux returns no stream to
			// close, so the far side's request on it is not reset: it waits until
			// its caller gives up or the session ends. That is one request, where
			// closing the session to free it would fail all of them.
			s.meter.logger.Warn("control-plane channel could not acknowledge a stream and left it unserved", "error", err)
			continue
		}
		go s.readStream(raw)
	}
}

// readStream reads the target a stream names and hands the stream to Accept.
// Each stream has its own, because a stream can stay silent: the far side's
// open can fail after its frame was queued, and then no target ever follows.
func (s *Session) readStream(raw *yamux.Stream) {
	_ = raw.SetReadDeadline(time.Now().Add(s.targetTimeout))
	target, err := readTarget(raw)
	if err != nil {
		if !s.inner.IsClosed() {
			s.meter.logger.Warn("control-plane channel dropped a stream with no target", "error", err)
		}
		_ = raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Time{})
	select {
	case s.accepted <- acceptedStream{conn: &streamConn{Stream: raw, meter: s.meter}, target: target}:
	case <-s.ended:
	case <-s.inner.CloseChan():
	}
}

// lost is the error for a session that has ended: the keepalive's cause when it
// gave the session up, else err.
func (s *Session) lost(err error) error {
	if cause := s.cause.Load(); cause != nil {
		err = *cause
	}
	return &LostError{Cause: err, State: s.meter.fail()}
}

// Close tears down the session and every stream on it.
func (s *Session) Close() error { return s.inner.Close() }

// Closed reports whether the session has gone away, so a supervisor can restart
// the guest helper.
func (s *Session) Closed() bool { return s.inner.IsClosed() }

// Dialer connects to a target named by the peer.
type Dialer func(ctx context.Context, target string) (net.Conn, error)

// Serve accepts streams and splices each one to whatever the peer asked for.
// It is the guest helper's main loop, and also the host's loop for the streams a
// guest opens.
func Serve(ctx context.Context, session *Session, dial Dialer) error {
	for {
		conn, target, err := session.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		go func() {
			defer func() { _ = conn.Close() }()
			peer, err := dial(ctx, target)
			if err != nil {
				return
			}
			defer func() { _ = peer.Close() }()
			Splice(conn, peer)
		}()
	}
}

// Splice copies between two connections until both directions finish,
// propagating each side's end-of-stream as a half-close rather than tearing the
// whole connection down. A one-shot request that writes, half-closes, and reads
// to EOF depends on this.
func Splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(b, a)
		closeWrite(b)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(a, b)
		closeWrite(a)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(conn net.Conn) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = conn.Close()
}

// writeTarget sends the stream header: the target followed by a newline.
func writeTarget(w io.Writer, target string) error {
	if len(target) > maxTargetLength {
		return fmt.Errorf("cpmux: target %q exceeds %d bytes", target[:32], maxTargetLength)
	}
	if strings.ContainsRune(target, '\n') {
		return errors.New("cpmux: target must not contain a newline")
	}
	if _, err := io.WriteString(w, target+"\n"); err != nil {
		return fmt.Errorf("write stream target: %w", err)
	}
	return nil
}

// readTarget reads the stream header written by writeTarget.
//
// It reads one byte at a time on purpose. A buffered reader would read past the
// newline and swallow the first bytes of the payload, which the caller then
// reads directly from the stream — a corruption that only shows up under load,
// when the peer's header and first write land in the same segment.
func readTarget(r io.Reader) (string, error) {
	var builder strings.Builder
	buf := make([]byte, 1)
	for builder.Len() <= maxTargetLength {
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", fmt.Errorf("read stream target: %w", err)
		}
		if buf[0] == '\n' {
			target := builder.String()
			if strings.TrimSpace(target) == "" {
				return "", errors.New("cpmux: peer sent an empty stream target")
			}
			return target, nil
		}
		builder.WriteByte(buf[0])
	}
	return "", fmt.Errorf("cpmux: stream target exceeds %d bytes", maxTargetLength)
}

// streamConn adapts a yamux stream to the half-close convention. yamux's Close
// already means "no more writes from this side, reads continue", which is what
// CloseWrite means everywhere else; exposing it under that name lets Splice and
// net/http treat these streams like any other connection.
type streamConn struct {
	*yamux.Stream
	meter *meter
	// dialed says this end opened the stream, so the answer is what it reads;
	// on the end that accepted it, the answer is what it writes.
	dialed   bool
	answered atomic.Bool
}

func (c *streamConn) Read(p []byte) (int, error) {
	n, err := c.Stream.Read(p)
	if n > 0 && c.dialed {
		c.answer()
	}
	return n, err
}

func (c *streamConn) Write(p []byte) (int, error) {
	n, err := c.Stream.Write(p)
	if n > 0 && !c.dialed {
		c.answer()
	}
	return n, err
}

func (c *streamConn) answer() {
	if c.answered.CompareAndSwap(false, true) {
		c.meter.done(c)
	}
}

// Close gives the stream up, so nothing is waiting for its answer any more.
func (c *streamConn) Close() error {
	c.meter.done(c)
	return c.Stream.Close()
}

func (c *streamConn) CloseWrite() error {
	// The stream's own Close half-closes it, leaving the answer to come.
	return c.Stream.Close()
}
