//go:build !windows

package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// ptyOutput is a terminal's screen side: the attach writes to its tty, and
// everything it wrote is read from its master.
type ptyOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func startPTYOutput(t *testing.T) (*ptyOutput, io.Writer) {
	t.Helper()
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	t.Cleanup(func() { _ = tty.Close(); _ = master.Close() })
	out := &ptyOutput{}
	go func() {
		chunk := make([]byte, 4096)
		for {
			n, err := master.Read(chunk)
			out.mu.Lock()
			out.buf.Write(chunk[:n])
			out.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return out, tty
}

// reports waits for the reports read so far to number want, and returns them.
func (o *ptyOutput) reports(t *testing.T, want int) []resumeReport {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		o.mu.Lock()
		got := resumeReports(t, o.buf.Bytes(), testResumeToken)
		o.mu.Unlock()
		if len(got) >= want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var testResumeArgv = []string{"discobox", "--server", "https://discobox.example.com", "--project", "project-1", "attach", "--raw", "sbx_9qk5n25t2hh2rv00"}

// A raw attach on a terminal that resumes programs tells it how to attach
// again, and the detach chord, the person letting go, takes that back.
func TestRawAttachReportsItsResumeAndDetachingClearsIt(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	if got := out.reports(t, 1); len(got) != 1 || !slices.Equal(got[0].argv, testResumeArgv) {
		t.Fatalf("reports %+v, want the attach's resume", got)
	}
	if _, err := a.stdin.Write([]byte("\x01d")); err != nil {
		t.Fatal(err)
	}
	if err := a.ended(t, "the detach chord"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	if got := out.reports(t, 2); len(got) != 2 || !got[1].clear {
		t.Fatalf("reports %+v, want the resume then a clear", got)
	}
}

// Input ending is not the person detaching: it is what a terminal going away
// looks like to the attach, and a terminal that is closing keeps the record
// to resume, so nothing clears it.
func TestRawAttachInputEndingKeepsItsResume(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	_ = a.stdin.Close()
	if err := a.ended(t, "stdin closed"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := out.reports(t, 1); len(got) != 1 || got[0].clear {
		t.Fatalf("reports %+v, want the resume alone", got)
	}
}

// A terminal that gave no token is sent nothing.
func TestRawAttachWithoutTokenReportsNothing(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, "")
	if _, err := a.stdin.Write([]byte("\x01d")); err != nil {
		t.Fatal(err)
	}
	if err := a.ended(t, "the detach chord"); err != nil {
		t.Fatalf("attach = %v, want a detach", err)
	}
	time.Sleep(100 * time.Millisecond)
	out.mu.Lock()
	defer out.mu.Unlock()
	if bytes.Contains(out.buf.Bytes(), []byte("\x1b]7577;")) {
		t.Fatalf("wrote %q to a terminal that takes no reports", out.buf.String())
	}
}

// exitFrame is the frame a terminal's program exiting with code sends.
func exitFrame(t *testing.T, code int64) []byte {
	t.Helper()
	payload, err := frame.EncodeExit("exited", &code, "")
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// A program that exits by itself ends the session for good: the attach clears
// its resume, so a terminal that cannot see the attach exit does not bring
// back a terminal that is gone. The report said where to resume.
func TestRawAttachProgramExitingClearsItsResume(t *testing.T) {
	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	got := out.reports(t, 1)
	if wd, _ := os.Getwd(); len(got) != 1 || got[0].cwd != wd {
		t.Fatalf("reports %+v, want the resume in %s", got, wd)
	}
	a.stream.Broadcast(frame.Exit, exitFrame(t, 0))
	if err := a.ended(t, "the program exited"); err != nil {
		t.Fatalf("attach = %v, want the program's exit", err)
	}
	if got := out.reports(t, 2); len(got) != 2 || !got[1].clear {
		t.Fatalf("reports %+v, want the resume then a clear", got)
	}
}

// A SIGHUP is the terminal closing: the raw attach detaches without
// forwarding it, and leaves the resume for the terminal to run when it comes
// back.
func TestRawAttachDetachedByAHangupKeepsItsResume(t *testing.T) {
	// The test's own subscription keeps a SIGHUP that lands before the attach
	// subscribes from killing the test binary.
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, syscall.SIGHUP)
	defer signal.Stop(guard)

	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	if got := out.reports(t, 1); len(got) != 1 {
		t.Fatalf("reports %+v, want the resume", got)
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(3 * time.Second)
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
wait:
	for {
		select {
		case name := <-a.forwarded:
			t.Fatalf("forwarded %s on SIGHUP, want a detach", name)
		case err := <-a.done:
			if err != nil {
				t.Fatalf("attach = %v on SIGHUP, want a detach", err)
			}
			break wait
		case <-tick.C:
			// The session subscribes to signals once it is running.
			_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
		case <-deadline:
			t.Fatal("attach still running 3s after SIGHUP")
		}
	}
	time.Sleep(100 * time.Millisecond)
	if got := out.reports(t, 1); len(got) != 1 || got[0].clear {
		t.Fatalf("reports %+v, want the resume alone", got)
	}
}

// A SIGTERM the attach forwarded that ended only the program in front leaves
// the attach on the terminal's shell. When the person then types and the
// program exits, that exit is theirs: it clears the resume.
func TestRawAttachExitAfterAForwardedSignalAndTypingClearsItsResume(t *testing.T) {
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)

	out, tty := startPTYOutput(t)
	a := startRawAttach(t, tty, testResumeArgv, testResumeToken)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(3 * time.Second)
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
wait:
	for {
		select {
		case <-a.forwarded:
			break wait
		case <-tick.C:
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		case <-deadline:
			t.Fatal("SIGTERM never reached the discobox")
		}
	}
	// A retry sent before the first was forwarded may still be on its way;
	// it must land before the typing, which is what the test is about.
	for quiet := false; !quiet; {
		select {
		case <-a.forwarded:
		case <-time.After(500 * time.Millisecond):
			quiet = true
		}
	}
	if _, err := a.stdin.Write([]byte("exit\r")); err != nil {
		t.Fatal(err)
	}
	// The input reaches the box before its program exits.
	time.Sleep(200 * time.Millisecond)
	a.stream.Broadcast(frame.Exit, exitFrame(t, 0))
	if err := a.ended(t, "the program exited"); err != nil {
		t.Fatalf("attach = %v, want the program's exit", err)
	}
	if got := out.reports(t, 2); len(got) != 2 || !got[1].clear {
		t.Fatalf("reports %+v, want the resume then a clear", got)
	}
}

// watchTerminate sees the first SIGTERM, and nothing before it was
// asked to watch.
func TestWatchTerminate(t *testing.T) {
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)

	r := &programResume{out: io.Discard, token: testResumeToken, now: time.Now}
	signaled, stop := r.watchTerminate()
	defer stop()
	if signaled() {
		t.Fatal("signaled before any signal")
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	deadline := time.Now().Add(3 * time.Second)
	for !signaled() {
		if time.Now().After(deadline) {
			t.Fatal("SIGTERM was not seen")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if !signaled() {
		t.Fatal("stopping forgot the signal")
	}
	quiet, stopQuiet := r.watchTerminate()
	stopQuiet()
	if quiet() {
		t.Fatal("a watch saw a signal sent before it began")
	}
	// A session that reports nothing takes no signal.
	var none *programResume
	nothing, stopNothing := none.watchTerminate()
	stopNothing()
	if nothing() {
		t.Fatal("a nil reporter saw a signal")
	}
}

// startPoolShell opens a pool console's shell against a pool host that
// answers with end once the shell is open, and returns where it writes and
// its stdin; done gets what the console returned.
func startPoolShell(t *testing.T, end func(conn io.Writer)) (out *ptyOutput, stdin *os.File, done chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
		defer conn.Close()
		_ = frame.Write(conn, frame.Stdout, []byte("$ "))
		end(conn)
		// Hold the socket until the console lets go of it.
		for {
			if _, err := frame.Read(conn); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	out, tty := startPTYOutput(t)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdinR.Close(); _ = stdinW.Close() })
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, resumeToken: testResumeToken}
	done = make(chan error, 1)
	go func() {
		done <- app.attachPoolExec(ctx, poolConsoleRoute("proj_1", "pool_1"), nil, true, testPoolResumeArgv, stdinR, tty, io.Discard)
	}()
	return out, stdinW, done
}

var testPoolResumeArgv = []string{"discobox", "--server", "https://discobox.example.com", "--project", "project-1", "admin", "pool", "console", "pool_1"}

// A pool console's shell tells the terminal how to open it again; the shell
// exiting, or the person detaching, takes that back.
func TestPoolConsoleShellReportsItsResumeAndClearsIt(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  func(conn io.Writer)
		send string
	}{
		{name: "the shell exited", end: func(conn io.Writer) { _ = frame.Write(conn, frame.Exit, exitFrame(t, 0)) }},
		{name: "the detach chord", end: func(io.Writer) {}, send: "\x01d"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, stdin, done := startPoolShell(t, tt.end)
			if got := out.reports(t, 1); len(got) == 0 || got[0].clear || !slices.Equal(got[0].argv, testPoolResumeArgv) {
				t.Fatalf("reports %+v, want the console's resume", got)
			}
			if tt.send != "" {
				if _, err := stdin.Write([]byte(tt.send)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the console did not end")
			}
			if got := out.reports(t, 2); len(got) != 2 || !got[1].clear {
				t.Fatalf("reports %+v, want the resume then a clear", got)
			}
		})
	}
}
