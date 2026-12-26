package cpmux

import (
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
)

// stallAfter is how long a ping goes unanswered, or a write to the underlying
// connection stays blocked, before it is logged as a stall. It is far above a
// healthy path's round trip and well under writeTimeout, so a stall is seen
// while it is still happening.
const stallAfter = 5 * time.Second

// Monitor is where a session reports its stalls. The zero value logs them to
// the default logger and dumps nothing.
type Monitor struct {
	// Logger names the session: the channel's pool, on the server's end.
	Logger *slog.Logger
	// Dumps takes a goroutine dump while a ping goes unanswered or a write is
	// blocked, so that a stall inside this process can be told from one on the
	// path. Nil takes none.
	Dumps *goroutinedump.Writer
}

// LostError is what Accept returns once a session ends: what ended it, and the
// session's state at the moment it did.
type LostError struct {
	Cause error
	State State
}

func (e *LostError) Error() string { return fmt.Sprintf("%v (%s)", e.Cause, e.State) }

// Unwrap keeps the cause visible to errors.Is.
func (e *LostError) Unwrap() error { return e.Cause }

// State is what a session knows about where a stall is.
type State struct {
	// Silent is how long nothing has arrived from the peer.
	Silent time.Duration
	// WriteBlocked is how long the write in progress has been blocked, zero
	// with none in progress: the sign that this end cannot send, as opposed
	// to hearing nothing back.
	WriteBlocked time.Duration
	// Unanswered counts the streams whose answering side has sent nothing
	// yet, and Oldest is the age of the oldest of them.
	Unanswered int
	Oldest     time.Duration
}

func (s State) String() string {
	text := fmt.Sprintf("peer silent for %s; write blocked for %s; %d streams unanswered",
		s.Silent.Round(time.Millisecond), s.WriteBlocked.Round(time.Millisecond), s.Unanswered)
	if s.Unanswered > 0 {
		text += ", the oldest for " + s.Oldest.Round(time.Millisecond).String()
	}
	return text
}

// meter watches a session's underlying connection and its streams.
type meter struct {
	net.Conn
	logger     *slog.Logger
	dumps      *goroutinedump.Writer
	stallAfter time.Duration

	// lastRead and writeStarted are Unix nanoseconds; writeStarted is zero
	// with no write in progress.
	lastRead     atomic.Int64
	writeStarted atomic.Int64

	mu sync.Mutex
	// waiting is when each unanswered stream was opened.
	waiting map[*streamConn]time.Time
	// lost is the state when the connection first failed, taken before the
	// session closes its streams.
	lost *State
}

func newMeter(conn net.Conn, logger *slog.Logger, dumps *goroutinedump.Writer, stallAfter time.Duration) *meter {
	m := &meter{Conn: conn, logger: logger, dumps: dumps, stallAfter: stallAfter, waiting: map[*streamConn]time.Time{}}
	m.lastRead.Store(time.Now().UnixNano())
	return m
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	if n > 0 {
		m.lastRead.Store(time.Now().UnixNano())
	}
	if err != nil {
		m.fail()
	}
	return n, err
}

// Write reports a write that stays blocked, while it still is: a write that
// never returns would otherwise say nothing until the session ended.
func (m *meter) Write(p []byte) (int, error) {
	start := time.Now()
	m.writeStarted.Store(start.UnixNano())
	blocked := time.AfterFunc(m.stallAfter, func() {
		m.logger.Warn("control-plane channel write is blocked", "blocked_for", time.Since(start), "state", m.state().String())
		m.dump("A control-plane channel write was blocked for " + m.stallAfter.String())
	})
	n, err := m.Conn.Write(p)
	if !blocked.Stop() {
		m.logger.Warn("control-plane channel write returned", "blocked_for", time.Since(start), "error", err)
	}
	if err != nil {
		m.fail()
	}
	m.writeStarted.Store(0)
	return n, err
}

// dump takes a goroutine dump of a stall in progress.
func (m *meter) dump(why string) {
	path, err := m.dumps.Dump(why)
	switch {
	case err != nil:
		m.logger.Warn("write a goroutine dump of the control-plane channel stall", "error", err)
	case path != "":
		m.logger.Warn("wrote a goroutine dump of the control-plane channel stall", "path", path)
	}
}

func (m *meter) state() State {
	now := time.Now()
	state := State{Silent: now.Sub(time.Unix(0, m.lastRead.Load()))}
	if started := m.writeStarted.Load(); started != 0 {
		state.WriteBlocked = now.Sub(time.Unix(0, started))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state.Unanswered = len(m.waiting)
	for _, opened := range m.waiting {
		state.Oldest = max(state.Oldest, now.Sub(opened))
	}
	return state
}

// fail records the state at the first failure, and returns it.
func (m *meter) fail() State {
	state := m.state()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lost == nil {
		m.lost = &state
	}
	return *m.lost
}

func (m *meter) opened(c *streamConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waiting[c] = time.Now()
}

func (m *meter) done(c *streamConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.waiting, c)
}
