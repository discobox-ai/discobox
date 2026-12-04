package shimruntime

import (
	"bytes"
	"context"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/host"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/restartcommand"
)

// screenPipe returns a pipe standing in for the PTY master: EnableScreen
// writes emulator query answers to the returned write end, and the test reads
// them from the read end.
func screenPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return r, w
}

func readWithTimeout(f *os.File, d time.Duration) []byte {
	ch := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 256)
		n, err := f.Read(buf)
		if err != nil {
			ch <- nil
			return
		}
		ch <- buf[:n]
	}()
	select {
	case b := <-ch:
		return b
	case <-time.After(d):
		return nil
	}
}

// pipeConn is an execstream.Conn over an io pipe: enough transport to attach a
// client to the runtime without HTTP or a socket.
type pipeConn struct {
	conn net.Conn
	mu   sync.Mutex
}

func (c *pipeConn) ReadFrame() (frame.Frame, error) { return frame.Read(c.conn) }
func (c *pipeConn) WriteFrame(typ byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return frame.Write(c.conn, typ, payload)
}
func (c *pipeConn) Close() error { return c.conn.Close() }

// attachPipe attaches a client and drains whatever the runtime sends it,
// returning a func reporting the bytes received so far. Draining matters: an
// attacher write blocks until the client reads.
func attachPipe(t *testing.T, r *Runtime) func() []byte {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	go func() { _ = r.stream.Attach(context.Background(), &pipeConn{conn: server}, host.AttachOptions{}) }()

	var mu sync.Mutex
	var got []byte
	go func() {
		for {
			f, err := frame.Read(client)
			if err != nil {
				return
			}
			mu.Lock()
			got = append(got, f.Payload...)
			mu.Unlock()
		}
	}()
	for !r.HasAttachers() {
		time.Sleep(time.Millisecond)
	}
	return func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return append([]byte(nil), got...)
	}
}

// A program's terminal query (here DA1, which Claude Code blocks on at
// startup) makes the screen emulator write a response to its internal
// unbuffered pipe. Without the response pump this blocks Broadcast while it
// holds the runtime mutex and deadlocks the entire shim.
func TestBroadcastTerminalQueryDoesNotDeadlock(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	input, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	finished := make(chan struct{})
	go func() {
		r.Broadcast(frame.Stdout, []byte("hello\x1b[>0q\x1b[c"))
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Broadcast deadlocked on a terminal query")
	}

	// With no client attached the emulator's DA1 answer must be delivered to
	// the PTY input, like a real terminal would, so a headless TUI waiting on
	// the response can start.
	got := readWithTimeout(input, 5*time.Second)
	if !bytes.Contains(got, []byte("\x1b[?")) || !bytes.Contains(got, []byte("c")) {
		t.Fatalf("DA1 response never reached the PTY input, got %q", got)
	}
}

// While a client is attached its real terminal sees the query in the raw
// output stream and answers it; the emulator's answer must be dropped so the
// program does not receive duplicate responses.
func TestScreenQueryResponsesDroppedWhileAttached(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	input, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	_ = attachPipe(t, r)

	r.Broadcast(frame.Stdout, []byte("hello\x1b[c"))

	// Delivery is asynchronous; give a misrouted response time to show up.
	if got := readWithTimeout(input, 300*time.Millisecond); got != nil {
		t.Fatalf("query response was written to the PTY while attached: %q", got)
	}
}

// An emulator panic must drop the screen (disabling repaint-on-attach) but
// leave raw live streaming intact, instead of killing the exec.
func TestScreenPanicDropsScreenAndKeepsStreaming(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	_, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	r.mu.Lock()
	r.runScreenLocked(func(*screenBuffer) { panic("emulator bug") })
	r.mu.Unlock()

	if r.HasScreen() {
		t.Fatal("screen should be dropped after an emulator panic")
	}
	if !r.hasTTY() {
		t.Fatal("tty must survive a dropped screen so redrawAfterReplay still works")
	}

	received := attachPipe(t, r)
	r.Broadcast(frame.Stdout, []byte("still alive"))
	deadline := time.Now().Add(2 * time.Second)
	for !bytes.Contains(received(), []byte("still alive")) {
		if time.Now().After(deadline) {
			t.Fatalf("live streaming broken after screen drop, wire = %q", received())
		}
		time.Sleep(time.Millisecond)
	}
}

// The post-replay jiggle must leave the PTY at its original size.
func TestRedrawAfterReplayRestoresSize(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pty available: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	r.EnableScreen(40, 120, DefaultScrollbackLines, master)
	if err := pty.Setsize(master, &pty.Winsize{Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}

	r.AfterReplay()

	size, err := pty.GetsizeFull(master)
	if err != nil {
		t.Fatal(err)
	}
	if size.Rows != 40 || size.Cols != 120 {
		t.Fatalf("size not restored after jiggle: got %dx%d", size.Rows, size.Cols)
	}
}

// Title reads back the OSC title the program last set, for the shim's status
// report; a runtime with no screen (a pipe exec) has none to give.
func TestTitleReadsTheEmulatorTitle(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	if got := r.Title(); got != "" {
		t.Fatalf("title = %q before EnableScreen, want empty", got)
	}
	_, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	r.Broadcast(frame.Stdout, []byte("\x1b]0;fixing the reaper\x07output"))
	if got := r.Title(); got != "fixing the reaper" {
		t.Fatalf("title = %q, want the OSC title", got)
	}
}

// What the program shows is dated when it changes — its title as well as its
// screen — and not when it re-emits what it has: the idle stop reads it as the
// program being busy (ADR 0124), and shells re-send their title on every
// redraw.
func TestScreenChangedAtMovesOnlyOnANewTitle(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	if got := r.ScreenChangedAt(); !got.IsZero() {
		t.Fatalf("screen changed at = %v before EnableScreen, want zero", got)
	}
	_, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)
	if got := r.ScreenChangedAt(); !got.IsZero() {
		t.Fatalf("screen changed at = %v before any output, want zero", got)
	}

	r.Broadcast(frame.Stdout, []byte("\x1b]0;⠋ fixing the reaper\x07"))
	first := r.ScreenChangedAt()
	if first.IsZero() {
		t.Fatal("screen changed at is zero after the first title")
	}
	time.Sleep(2 * time.Millisecond)
	r.Broadcast(frame.Stdout, []byte("\x1b]2;⠋ fixing the reaper\x07"))
	if got := r.ScreenChangedAt(); !got.Equal(first) {
		t.Fatalf("screen changed at = %v after re-sending the same title, want %v", got, first)
	}
	r.Broadcast(frame.Stdout, []byte("\x1b]0;⠙ fixing the reaper\x07"))
	if got := r.ScreenChangedAt(); !got.After(first) {
		t.Fatalf("screen changed at = %v after a new title, want later than %v", got, first)
	}
}

// The OSC 7501 feature query is answered whether or not a client is attached:
// a program probes once, when it starts, and an attached client's terminal may
// not know the protocol (ADR 26-10-16-424 §1).
func TestProgramStatusQueryAnsweredWhileAttached(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	input, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)
	_ = attachPipe(t, r)

	r.Broadcast(frame.Stdout, []byte("\x1b]7501;?\x1b\\"))
	if got := readWithTimeout(input, 5*time.Second); string(got) != programstatus.ReplySequence {
		t.Fatalf("PTY input = %q, want the feature reply %q", got, programstatus.ReplySequence)
	}
}

// What the program reports is the exec's status until it ends; a result it
// reported outlives the process.
func TestProgramStatusIsReportedUntilTheExecEnds(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	_, tty := screenPipe(t)
	if _, ok := r.ProgramStatus(); ok {
		t.Fatal("a runtime with no screen reported a status")
	}
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)
	if _, ok := r.ProgramStatus(); ok {
		t.Fatal("a program that reported nothing has a status")
	}

	r.Broadcast(frame.Stdout, []byte("\x1b]7501;state=working:app=claude-code\a"))
	status, ok := r.ProgramStatus()
	if !ok || status.State != programstatus.Working || status.App != "claude-code" || status.ReportedAt.IsZero() {
		t.Fatalf("status = %+v, %v; want working from claude-code", status, ok)
	}
	r.MarkExited([]byte("{}"))
	if status, ok := r.ProgramStatus(); ok {
		t.Fatalf("status after exit = %+v, want none: the process that was working is gone", status)
	}

	r.Broadcast(frame.Stdout, []byte("\x1b]7501;state=done\x1b\\"))
	r.MarkExited([]byte("{}"))
	if status, ok := r.ProgramStatus(); !ok || status.State != programstatus.Done {
		t.Fatalf("status after exit = %+v, %v; want done to stay", status, ok)
	}
}

// The feature reply reaches the program in the order the queries came: one
// that follows its probe with DA1 reads a DA1 answer arriving first as "not
// supported".
func TestProgramStatusReplyKeepsItsPlaceBeforeDA1(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	r := New("test", done, nil, nil)
	input, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	for i := range 20 {
		r.Broadcast(frame.Stdout, []byte("\x1b]7501;?\x1b\\\x1b[c"))
		var got []byte
		for len(got) < len(programstatus.ReplySequence) {
			chunk := readWithTimeout(input, 5*time.Second)
			if chunk == nil {
				t.Fatalf("round %d: no answer, got %q", i, got)
			}
			got = append(got, chunk...)
		}
		if !bytes.HasPrefix(got, []byte(programstatus.ReplySequence)) {
			t.Fatalf("round %d: PTY input = %q, want the feature reply first", i, got)
		}
		// Drain the DA1 answer before the next round.
		for !bytes.Contains(got, []byte("c")) {
			got = append(got, readWithTimeout(input, 5*time.Second)...)
		}
	}
}

// A program's OSC 7577 reaches the runtime's onRestart as it goes past, with
// either terminator and split across writes; a clear arrives as nil, and a
// report the protocol ignores arrives as nothing.
func TestRestartCommandReachesOnRestart(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	var got [][]string
	r := New("test", done, nil, func(report restartcommand.Report) {
		if report.Token != "t0k" {
			t.Errorf("report token = %q, want the one it carried", report.Token)
		}
		got = append(got, report.Command)
	})
	_, tty := screenPipe(t)
	r.EnableScreen(24, 80, DefaultScrollbackLines, tty)

	seq := restartcommand.Sequence("t0k", []string{"claude", "--resume", "6a1f"})
	r.Broadcast(frame.Stdout, []byte("before"+seq[:9]))
	r.Broadcast(frame.Stdout, []byte(seq[9:]+"after"))
	r.Broadcast(frame.Stdout, []byte("\x1b]7577;token=t0k:cmd=***\x07"))
	r.Broadcast(frame.Stdout, []byte("\x1b]7577;token=t0k\x07"))

	want := [][]string{{"claude", "--resume", "6a1f"}, nil}
	if len(got) != len(want) || !slices.Equal(got[0], want[0]) || got[1] != nil {
		t.Fatalf("registrations = %q, want %q", got, want)
	}
	if text := r.Snapshot(); !bytes.Contains(text, []byte("beforeafter")) {
		t.Fatalf("screen = %q, want the text around the sequence and none of it", text)
	}
}
