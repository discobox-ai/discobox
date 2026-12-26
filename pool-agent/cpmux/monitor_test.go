package cpmux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
)

// stallingConn holds back everything that arrives until resumed, or for good:
// a path that stops delivering without closing.
type stallingConn struct {
	net.Conn
	mu      sync.Mutex
	stalled chan struct{}
}

func (c *stallingConn) stall() (resume func()) {
	gate := make(chan struct{})
	c.mu.Lock()
	c.stalled = gate
	c.mu.Unlock()
	return sync.OnceFunc(func() { close(gate) })
}

func (c *stallingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	gate := c.stalled
	c.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return n, err
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stallPair struct {
	host, guest *Session
	conn        *stallingConn
	logged      *syncBuffer
	dumps       string
}

// newStallPair is a host and guest whose host can be stalled, with the host's
// keepalive and stall reporting at test speed.
func newStallPair(t *testing.T, interval, timeout, stall time.Duration) stallPair {
	t.Helper()
	a, b := net.Pipe()
	p := stallPair{conn: &stallingConn{Conn: a}, logged: &syncBuffer{}, dumps: filepath.Join(t.TempDir(), "stalls")}
	monitor := Monitor{
		Logger: slog.New(slog.NewTextHandler(p.logged, nil)),
		Dumps:  &goroutinedump.Writer{Dir: p.dumps, Every: time.Hour, Keep: 5},
	}
	var err error
	if p.host, err = start(yamux.Client, p.conn, monitor, interval, timeout, stall); err != nil {
		t.Fatal(err)
	}
	if p.guest, err = start(yamux.Server, b, Monitor{Logger: slog.New(slog.DiscardHandler)}, time.Hour, time.Minute, time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.host.Close(); _ = p.guest.Close() })
	return p
}

// A stall shorter than the write timeout is logged, dumped, and survived: the
// session and the streams on it go on.
func TestAShortStallIsReportedAndSurvived(t *testing.T) {
	t.Parallel()
	p := newStallPair(t, 100*time.Millisecond, time.Minute, 100*time.Millisecond)
	resume := p.conn.stall()
	defer resume()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(p.logged.String(), "wrote a goroutine dump") {
		if time.Now().After(deadline) {
			t.Fatalf("no dump of the stall was logged: %s", p.logged.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	resume()
	for !strings.Contains(p.logged.String(), "ping answered late") {
		if time.Now().After(deadline) {
			t.Fatalf("the late answer was not logged: %s", p.logged.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	paths, _ := filepath.Glob(filepath.Join(p.dumps, "goroutines-*.txt"))
	if len(paths) != 1 {
		t.Fatalf("dumps = %q, want one", paths)
	}
	if p.host.Closed() || p.guest.Closed() {
		t.Fatal("the session did not survive the stall")
	}
}

// A ping unanswered past the write timeout ends the session, and Accept says
// why and what was waiting.
func TestAStallPastTheTimeoutEndsTheSessionWithItsState(t *testing.T) {
	t.Parallel()
	p := newStallPair(t, 100*time.Millisecond, 300*time.Millisecond, 100*time.Millisecond)
	resume := p.conn.stall()
	defer resume()
	// A request the guest never answers.
	if _, err := p.host.Dial(context.Background(), TargetControlPlane); err != nil {
		t.Fatalf("dial: %v", err)
	}
	time.AfterFunc(2*time.Second, resume)
	_, _, err := p.host.Accept()
	var lost *LostError
	if !errors.As(err, &lost) {
		t.Fatalf("Accept = %v, want a LostError", err)
	}
	if lost.State.Silent < 300*time.Millisecond || lost.State.Unanswered != 1 || lost.State.Oldest < 300*time.Millisecond {
		t.Fatalf("state = %+v", lost.State)
	}
	for _, want := range []string{"keepalive timeout", "peer silent for", "1 streams unanswered, the oldest for"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
}

// A stream stops counting as unanswered once its answer begins, on both ends.
func TestAnAnsweredStreamIsNotWaiting(t *testing.T) {
	t.Parallel()
	p := newStallPair(t, time.Hour, time.Minute, time.Minute)
	dialed, err := p.host.Dial(context.Background(), TargetControlPlane)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := p.guest.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if h, g := p.host.meter.state().Unanswered, p.guest.meter.state().Unanswered; h != 1 || g != 1 {
		t.Fatalf("unanswered = %d and %d, want 1 and 1", h, g)
	}
	if _, err := io.WriteString(accepted, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(dialed, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	if h, g := p.host.meter.state().Unanswered, p.guest.meter.state().Unanswered; h != 0 || g != 0 {
		t.Fatalf("unanswered = %d and %d, want none", h, g)
	}
}

// A write that stays blocked is reported while it is.
func TestABlockedWriteIsReported(t *testing.T) {
	t.Parallel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	logged := &syncBuffer{}
	m := newMeter(a, slog.New(slog.NewTextHandler(logged, nil)), nil, 50*time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.Write([]byte("frame"))
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logged.String(), "write is blocked") {
		if time.Now().After(deadline) {
			t.Fatal("the blocked write was not logged")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if blocked := m.state().WriteBlocked; blocked < 50*time.Millisecond {
		t.Fatalf("write blocked for %s", blocked)
	}
	if _, err := io.ReadFull(b, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	<-done
	if !strings.Contains(logged.String(), "write returned") || m.state().WriteBlocked != 0 {
		t.Fatalf("after the write returned: %s", logged.String())
	}
}

// A session lost while a stream's target is still arriving says why too.
func TestASessionLostDuringAStreamsHeaderEndsWithItsState(t *testing.T) {
	t.Parallel()
	p := newStallPair(t, time.Hour, time.Minute, time.Minute)
	// A stream whose target never comes.
	if _, err := p.guest.inner.OpenStream(); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { _ = p.guest.Close() })
	_, _, err := p.host.Accept()
	var lost *LostError
	if !errors.As(err, &lost) {
		t.Fatalf("Accept = %v, want a LostError", err)
	}
}
