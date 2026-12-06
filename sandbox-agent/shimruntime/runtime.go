// Package shimruntime is the sandbox-agent's platform half of an exec attach
// stream. The fan-out — attachers, ordering, buffering, the retained exit frame
// — lives in the root module's execstream/host; what stays here is everything
// that touches this machine: the PTY, the terminal emulator behind
// repaint-on-attach, the Unix socket, and the HTTP upgrade.
package shimruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/procio"
)

// Runtime owns the terminal side of one exec and delegates the stream to
// host.Stream. It is also the stream's host.Replayer: repaint-on-attach is
// backed by the screen emulator and the PTY, both of which are this machine's
// business, not the protocol's.
type Runtime struct {
	protocol string
	stream   *host.Stream

	mu sync.Mutex
	// screen, when set (TTY execs), mirrors the live output in an in-memory
	// terminal emulator so a late attacher can be repainted with the current
	// screen state instead of only output produced after it connected.
	screen *screenBuffer
	// tty is the PTY master for TTY execs, set alongside the screen in
	// EnableScreen and nil for pipe execs. It receives resizes, the emulator's
	// terminal-query answers while no client is attached, and the post-replay
	// redraw jiggle. It outlives the screen: an emulator panic drops screen but
	// keeps tty, so attach still forces a program redraw.
	tty *os.File
	// outputAt is when the program last wrote output and inputAt when it was
	// last written to; activitySignal is closed by the next of either, for a
	// caller waiting for the terminal to go quiet (ADR 0137 §3). Output is
	// tracked here because every byte of TTY output passes through Observe on
	// its way to the screen and the attachers.
	outputAt       time.Time
	inputAt        time.Time
	activitySignal chan struct{}
	// sentAt is when the input route last wrote to the terminal: input a
	// caller sent, as against everything an attach carries (NoteSent).
	sentAt time.Time
}

func New(protocol string, done <-chan struct{}, onFrame func(frame.Frame) error) *Runtime {
	r := &Runtime{protocol: protocol}
	r.stream = host.New(host.Options{Done: done, OnFrame: onFrame})
	return r
}

// EnableScreen turns on in-memory screen tracking for repaint-on-attach. It is
// called once, after the PTY exists but before output is broadcast, for TTY
// execs; plain (pipe) execs have no screen and attach without a repaint.
//
// Installing the replayer here rather than at New is what keeps a pipe exec
// from waiting on a repaint handshake it will never satisfy.
//
// tty is the PTY master: it answers the program's terminal queries while no
// client is attached (see pumpScreenResponses) and carries resizes and the
// post-replay redraw jiggle.
func (r *Runtime) EnableScreen(rows, cols uint16, scrollbackLines int, tty *os.File) {
	r.mu.Lock()
	screen := newScreenBuffer(rows, cols, scrollbackLines)
	// Both run inside the emulator, so under r.mu: the foreground read may use
	// the handle, which is only a handle until ReleaseTTY.
	screen.foreground = func() int { return procio.ForegroundGroup(r.tty) }
	// The reply goes out the way the emulator's own answers do, through its
	// response pipe, so it reaches the program in the order the queries came:
	// a program that follows its probe with DA1 and reads an answer to DA1
	// arriving first as "not supported" must see this one first. The pump
	// below drains the pipe, as it must for the emulator's answers.
	screen.answer = func(reply []byte) { screen.emu.SendText(string(reply)) }
	r.screen = screen
	r.tty = tty
	r.mu.Unlock()
	r.stream.SetReplayer(r)
	go r.pumpScreenResponses(screen, tty)
}

// Title is the window title the program last set (OSC 0/2), held by the
// screen emulator as it goes past. Empty for a program that never set one,
// and always empty for pipe execs, which have no screen to hold it.
func (r *Runtime) Title() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return ""
	}
	return r.screen.title
}

// ProgramStatus is what the program reported of itself over OSC 7501: the
// record that stands for the terminal (ADR 26-10-16-424 §§2-3). It reports
// false for a program that has reported nothing it still stands by, and
// always for pipe execs, which have no screen to hear it on.
func (r *Runtime) ProgramStatus() (programstatus.Status, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return programstatus.Status{}, false
	}
	var (
		status programstatus.Status
		ok     bool
	)
	r.runScreenLocked(func(screen *screenBuffer) { status, ok = screen.programStatusNow() })
	return status, ok
}

// ScreenChangedAt is when what the program shows last changed — the text on
// its screen or its title: zero for one that has shown nothing, and always
// zero for pipe execs. A program at work shows it, whether by printing,
// animating a spinner, or animating its title, so this is what the sandbox's
// idle stop reads as the program being busy (ADR 0124).
func (r *Runtime) ScreenChangedAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return time.Time{}
	}
	var at time.Time
	r.runScreenLocked(func(screen *screenBuffer) { at = screen.screenChangedAt() })
	return at
}

// Observe feeds the screen emulator, implementing host.Replayer. It runs under
// the stream lock, so it must not block — see pumpScreenResponses.
func (r *Runtime) Observe(payload []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.noteOutputLocked()
	if r.screen == nil {
		return
	}
	r.runScreenLocked(func(screen *screenBuffer) { screen.write(payload) })
}

// Snapshot serializes the current screen for a repaint, implementing
// host.Replayer. It returns nil once the emulator has been dropped after a
// panic; the post-replay redraw still recovers the picture.
func (r *Runtime) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return nil
	}
	var snapshot []byte
	r.runScreenLocked(func(screen *screenBuffer) { snapshot = screen.snapshot() })
	return snapshot
}

// screenReplay records size and VT from the same emulator state. The host
// holds its output fence while calling this method.
func (r *Runtime) screenReplay() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return nil
	}
	var snapshot []byte
	r.runScreenLocked(func(screen *screenBuffer) {
		snapshot = frame.EncodeScreenReplay(uint16(screen.emu.Width()), uint16(screen.emu.Height()), screen.snapshot())
	})
	return snapshot
}

// AfterReplay forces the running program to repaint itself by shrinking the PTY
// by one row and restoring it, which delivers SIGWINCH and makes a TUI redraw at
// the (restored) real size. It implements host.Replayer.
//
// The replayed snapshot paints instantly but is only as faithful as the
// emulator; the program's own redraw is the ground truth the client screen
// converges to, and it is also what recovers a repaint whose snapshot was lost
// to an emulator panic.
func (r *Runtime) AfterReplay() {
	// Under the lock for the whole of it, not just to read the handle. A size
	// ioctl asks the file for its descriptor, which is not safe against the
	// close that ends the exec, and a repaint can be asked for at any moment —
	// including the one the process is exiting in. ReleaseTTY takes the same
	// lock to say the handle is gone.
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tty == nil {
		return
	}
	size, err := pty.GetsizeFull(r.tty)
	if err != nil || size.Rows == 0 || size.Cols == 0 {
		return
	}
	jiggle := *size
	if jiggle.Rows > 1 {
		jiggle.Rows--
	} else {
		jiggle.Rows++
	}
	_ = pty.Setsize(r.tty, &jiggle)
	_ = pty.Setsize(r.tty, size)
}

// ReleaseTTY gives up the PTY handle. It is called before the process closes
// it, so nothing here reaches for a descriptor that is being taken away: a
// resize or a repaint that arrives afterwards finds no terminal and does
// nothing, which is the truth about an exec that is ending.
func (r *Runtime) ReleaseTTY() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tty = nil
}

// runScreenLocked runs fn against the screen buffer, dropping the screen if fn
// panics. The emulator is third-party code fed untrusted program output, so a
// bug in it must degrade repaint-on-attach to plain live streaming — the
// post-replay redraw jiggle still recovers the picture — rather than kill the
// exec. Callers hold r.mu and have checked r.screen is non-nil.
func (r *Runtime) runScreenLocked(fn func(*screenBuffer)) {
	defer func() {
		if v := recover(); v != nil {
			r.screen = nil
			fmt.Fprintf(os.Stderr, "screen emulator panic; disabling repaint-on-attach: %v\n%s", v, debug.Stack())
		}
	}()
	fn(r.screen)
}

// pumpScreenResponses drains the terminal-query responses (DA1, DSR, DECRQM,
// ...) that the screen emulator generates while absorbing output. The emulator
// writes responses to an unbuffered internal pipe during screenBuffer.write —
// which Observe calls holding both the stream lock and r.mu — so an undrained
// pipe blocks output and deadlocks the whole runtime. This pump must therefore
// never stall: the reader goroutine below only reads the pipe and drops chunks
// when the delivery loop falls behind, so it can never be the blocked end.
//
// Delivery emulates a real terminal for a program running headless: while no
// client is attached the response is written to the PTY, so a TUI that blocks
// on a startup query (Claude Code waits on DA1) still comes up. While a client
// is attached its real terminal sees the query in the raw output stream and
// answers it, so the emulator's answer is dropped to avoid double responses.
// The OSC 7501 feature reply is written either way: the client's terminal may
// not know the protocol, and a program that probed unanswered never reports
// (ADR 26-10-16-424 §1). It comes through the same pipe, as a write of its
// own, so it is told apart by what it says.
//
// The pump lives for the process lifetime: vt.Emulator.Close races with the
// writes Observe issues, so the pipe is intentionally never closed.
func (r *Runtime) pumpScreenResponses(screen *screenBuffer, input io.Writer) {
	responses := make(chan []byte, 16)
	go func() {
		defer close(responses)
		defer func() {
			if v := recover(); v != nil {
				fmt.Fprintf(os.Stderr, "screen response pump panic; terminal queries will go unanswered: %v\n", v)
			}
		}()
		buf := make([]byte, 4096)
		for {
			n, err := screen.emu.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				select {
				case responses <- chunk:
				default:
					// Delivery is stalled (e.g. a full PTY input buffer); drop
					// the response rather than block the emulator pipe.
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for chunk := range responses {
		if input == nil {
			continue
		}
		if r.stream.HasAttachers() && string(chunk) != programstatus.ReplySequence {
			continue
		}
		_, _ = input.Write(chunk)
	}
}

func ListenUnix(ctx context.Context, socketPath string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return nil, err
	}
	if err := prepareSocketPath(socketPath); err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", socketPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// HandleAttach upgrades w to a framed stream and hands it to the stream.
//
// The 101 is written from the Ready callback, which host.Stream invokes only
// after the attacher has joined the broadcast set: a client that sees the
// upgrade may start the process immediately, and output broadcast before
// registration would be lost.
func (r *Runtime) HandleAttach(w http.ResponseWriter, replay string) {
	netConn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer netConn.Close()
	// The http.Server's per-request read/write deadlines survive the hijack and
	// would kill this long-lived attach stream mid-session; the attach owns the
	// conn from here on, so clear them.
	_ = netConn.SetDeadline(time.Time{})

	conn := &upgradeConn{rw: rw, conn: netConn}
	repaint, _ := strconv.ParseBool(replay)
	opts := host.AttachOptions{
		Replay: repaint || replay == frame.ScreenReplayMode,
		Ready: func() error {
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + r.protocol + "\r\n\r\n")
			return rw.Flush()
		},
	}
	if replay == frame.ScreenReplayMode {
		opts.Screen = r.screenReplay
	}
	err = r.stream.Attach(context.Background(), conn, opts)
	// A viewer the stream detached for not keeping up is the one ending worth
	// a line: its client sees only a dropped connection (and a terminal
	// reconnects and is repainted), so this is where the reason is left. A
	// client that went away ends with a write error, which says nothing.
	if errors.Is(err, host.ErrFellBehind) || errors.Is(err, host.ErrStalled) {
		slog.Warn("detached a slow exec viewer", "protocol", r.protocol, "error", err)
	}
}

// upgradeConn is an execstream.Conn over a hijacked HTTP connection.
type upgradeConn struct {
	rw   *bufio.ReadWriter
	conn net.Conn
	mu   sync.Mutex
}

func (u *upgradeConn) ReadFrame() (frame.Frame, error) { return frame.Read(u.rw) }

func (u *upgradeConn) WriteFrame(typ byte, payload []byte) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := frame.Write(u.rw, typ, payload); err != nil {
		return err
	}
	return u.rw.Flush()
}

func (u *upgradeConn) Close() error { return u.conn.Close() }

// Broadcast delivers one chunk of process output to every attacher.
func (r *Runtime) Broadcast(typ byte, payload []byte) { r.stream.Broadcast(typ, payload) }

// MarkExited retains the encoded exit frame for clients that attach later.
// The process that reported anything is gone with the exec, so what it said
// it was doing goes too; a result it reported (done, error) stays.
func (r *Runtime) MarkExited(payload []byte) {
	r.stream.MarkExited(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen != nil {
		r.runScreenLocked(func(screen *screenBuffer) { screen.dropLive(func(int) bool { return true }) })
	}
}

// Attachers returns the current attacher set.
func (r *Runtime) Attachers() []*host.Attacher { return r.stream.Attachers() }

// HasAttachers reports whether any client is attached.
func (r *Runtime) HasAttachers() bool { return r.stream.HasAttachers() }

// WaitForResize blocks until a client has sent a size or ctx is done.
func (r *Runtime) WaitForResize(ctx context.Context) { r.stream.WaitForResize(ctx) }

// InitialWinsize is the size to start the PTY at: the size a client already
// asked for, else the configured one, else a sane default.
func (r *Runtime) InitialWinsize(rows, cols uint16) *pty.Winsize {
	size := &pty.Winsize{Rows: rows, Cols: cols}
	if pending, ok := r.stream.PendingResize(); ok {
		size.Rows = pending.Rows
		size.Cols = pending.Cols
	}
	if size.Rows == 0 {
		size.Rows = 24
	}
	if size.Cols == 0 {
		size.Cols = 80
	}
	return size
}

// ApplyResize records the requested size and applies it to the screen and PTY.
func (r *Runtime) ApplyResize(resize frame.ResizePayload) {
	r.stream.ApplyResize(resize, func() {
		// The ioctl stays under the lock for the reason AfterReplay's does: the
		// handle is only a handle while ReleaseTTY has not been called.
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.screen != nil {
			r.runScreenLocked(func(screen *screenBuffer) { screen.resize(resize.Rows, resize.Cols) })
		}
		if r.tty != nil {
			_ = pty.Setsize(r.tty, &pty.Winsize{Rows: resize.Rows, Cols: resize.Cols})
		}
	})
}

// HasScreen reports whether the exec has a terminal screen: repaint on attach,
// and the screen, input, and wait of ADR 0137.
func (r *Runtime) HasScreen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.screen != nil
}

// hasTTY reports whether this exec has a PTY.
func (r *Runtime) hasTTY() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tty != nil
}

func prepareSocketPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to remove non-socket path %s", path)
	}
	return os.Remove(path)
}
