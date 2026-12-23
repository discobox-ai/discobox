package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputwindow"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// stubPoolConsole is a console command whose pipes the test drives: what the
// handler writes lands in written, and what the test wants the command to emit
// is fed through output.
type stubPoolConsole struct {
	projectID string
	poolID    string
	openOpts  sandbox.ConsoleOptions

	output chan []byte

	mu      sync.Mutex
	written []byte
	signals []string
	closed  bool
	// closedByClose is a console ended by Close, not by its output ending.
	closedByClose bool
	stderr        io.Reader
	inputClosed   chan struct{}
	// writeErr fails every stdin write; writeHeld, when set, holds each one
	// until the console is closed, as a command that never reads its stdin
	// holds a full pipe.
	writeErr     error
	failedWrites int
	writeHeld    chan struct{}
	releaseHeld  sync.Once
	exitCode     int
	exitErr      error
	// waitHeld, when set, is closed by the test to let the command exit.
	waitHeld chan struct{}
}

func newStubPoolConsole() *stubPoolConsole {
	return &stubPoolConsole{output: make(chan []byte, 8)}
}

func (c *stubPoolConsole) Read(p []byte) (int, error) {
	chunk, ok := <-c.output
	if !ok {
		// A real console's output, closed under its reader, ends with
		// ErrClosedPipe; one whose command exited ends with EOF.
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closedByClose {
			return 0, io.ErrClosedPipe
		}
		return 0, io.EOF
	}
	return copy(p, chunk), nil
}

func (c *stubPoolConsole) Stderr() io.Reader { return c.stderr }
func (c *stubPoolConsole) CloseWrite() error {
	if c.inputClosed != nil {
		close(c.inputClosed)
	}
	return nil
}

func (c *stubPoolConsole) Write(p []byte) (int, error) {
	if c.writeHeld != nil {
		<-c.writeHeld
		return 0, io.ErrClosedPipe
	}
	if c.writeErr != nil {
		c.mu.Lock()
		c.failedWrites++
		c.mu.Unlock()
		return 0, c.writeErr
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.written = append(c.written, p...)
	return len(p), nil
}

func (c *stubPoolConsole) Signal(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.signals = append(c.signals, name)
	if name == "INT" && !c.closed {
		c.closed = true
		close(c.output)
	}
	return nil
}

func (c *stubPoolConsole) Wait(context.Context) (int, error) {
	if c.waitHeld != nil {
		<-c.waitHeld
	}
	return c.exitCode, c.exitErr
}

func (c *stubPoolConsole) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.closedByClose = true
		close(c.output)
	}
	// A Signal may have ended the command first; Close still releases a
	// held write, as closing a real stream would.
	if c.writeHeld != nil {
		c.releaseHeld.Do(func() { close(c.writeHeld) })
	}
	return nil
}

// endOutput ends the command's output as its exit would, without closing the
// console, so a held stdin write stays held.
func (c *stubPoolConsole) endOutput() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.output)
	}
}

// writeReleased reports whether Close has released the held stdin write.
func (c *stubPoolConsole) writeReleased() bool {
	select {
	case <-c.writeHeld:
		return true
	default:
		return false
	}
}

func (c *stubPoolConsole) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *stubPoolConsole) snapshot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.written)
}

func newPoolConsoleTestServer(t *testing.T, stubs *routerTestServices) *httptest.Server {
	t.Helper()
	router, err := NewRouter(services.Services{
		Projects:       stubs,
		HarnessConfigs: stubs,
		Sandboxes:      stubs,
		Providers:      stubs,
		Pools:          stubs,
		Jobs:           stubs,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server
}

func dialPoolConsole(ctx context.Context, t *testing.T, server *httptest.Server, poolID, query string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/projects/" + testDefaultProjectID + "/pools/" + poolID + "/console" + query
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: server.Client()})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial console: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "done") })
	return conn
}

// The console is a byte pipe: input frames reach the command's stdin, and its
// output comes back as stdout frames.
func TestPoolConsoleStreamsFramesBothWays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)

	conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=sh")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

	if err := frame.Write(netConn, frame.Input, []byte("uname -a\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	console.output <- []byte("Linux pool-host\n")

	got, err := frame.Read(netConn)
	if err != nil {
		t.Fatalf("read output frame: %v", err)
	}
	if got.Type != frame.Stdout || string(got.Payload) != "Linux pool-host\n" {
		t.Fatalf("output frame = %d %q", got.Type, got.Payload)
	}

	deadline := time.Now().Add(5 * time.Second)
	for console.snapshot() != "uname -a\n" {
		if time.Now().After(deadline) {
			t.Fatalf("console input = %q", console.snapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if console.poolID != "pool-1" || console.projectID != testDefaultProjectID {
		t.Fatalf("console opened for %q/%q", console.projectID, console.poolID)
	}
}

// A console with no command, or one that asks for a terminal, opens the
// agent's terminal helper at the size the query gives, and the route relays
// its frames and the client's unread: the bytes the client wrote reach the
// helper as they were, and the helper's reach the client.
func TestPoolConsoleTerminalRelaysFramesUnread(t *testing.T) {
	for name, tc := range map[string]struct {
		query   string
		command []string
	}{
		"shell":   {query: "?rows=40&cols=120"},
		"command": {query: "?command=top&tty=true&rows=40&cols=120", command: []string{"top"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stubs := newRouterTestServices()
			console := newStubPoolConsole()
			stubs.console = console
			server := newPoolConsoleTestServer(t, stubs)

			conn := dialPoolConsole(ctx, t, server, "pool-1", tc.query)
			netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

			resize, err := frame.EncodeResize(100, 30)
			if err != nil {
				t.Fatal(err)
			}
			var sent bytes.Buffer
			_ = frame.Write(&sent, frame.Input, []byte("ls\r"))
			_ = frame.Write(&sent, frame.Resize, resize)
			_ = frame.Write(&sent, frame.Signal, []byte("INT"))
			if _, err := netConn.Write(sent.Bytes()); err != nil {
				t.Fatalf("write frames: %v", err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for console.snapshot() != sent.String() {
				if time.Now().After(deadline) {
					t.Fatalf("helper stdin = %q, want the client's frames %q", console.snapshot(), sent.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			// The Signal frame went to the helper, not to the stream.
			console.mu.Lock()
			signals := console.signals
			console.mu.Unlock()
			if len(signals) != 0 {
				t.Fatalf("signals delivered by the route: %v", signals)
			}

			var out bytes.Buffer
			_ = frame.Write(&out, frame.Stdout, []byte("prompt# "))
			exitCode := int64(0)
			exit, _ := frame.EncodeExit("exited", &exitCode, "")
			_ = frame.Write(&out, frame.Exit, exit)
			console.output <- out.Bytes()
			console.endOutput()

			for _, want := range []byte{frame.Stdout, frame.Exit} {
				got, err := frame.Read(netConn)
				if err != nil {
					t.Fatalf("read frame %d: %v", want, err)
				}
				if got.Type != want {
					t.Fatalf("frame = %d %q, want %d", got.Type, got.Payload, want)
				}
			}
			if _, err := frame.Read(netConn); err == nil {
				t.Fatal("a frame followed the helper's exit")
			}

			want := sandbox.ConsoleOptions{Command: tc.command, Terminal: true, Rows: 40, Cols: 120}
			if !reflect.DeepEqual(console.openOpts, want) {
				t.Fatalf("opened with %+v, want %+v", console.openOpts, want)
			}
		})
	}
}

// A terminal's size is checked before the upgrade, and a bad one opens
// nothing.
func TestPoolConsoleRefusesABadTerminalSize(t *testing.T) {
	for name, query := range map[string]string{
		"rows not a number": "?rows=tall&cols=80",
		"cols zero":         "?rows=24&cols=0",
		"too large":         "?command=top&tty=true&rows=70000&cols=80",
	} {
		t.Run(name, func(t *testing.T) {
			stubs := newRouterTestServices()
			stubs.console = newStubPoolConsole()
			server := newPoolConsoleTestServer(t, stubs)
			url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/projects/" + testDefaultProjectID + "/pools/pool-1/console" + query
			socket, resp, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPClient: server.Client()})
			if socket != nil {
				_ = socket.CloseNow()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("response=%v error=%v, want 400", resp, err)
			}
			stubs.mu.Lock()
			defer stubs.mu.Unlock()
			if stubs.console.poolID != "" {
				t.Fatal("refused request opened a console")
			}
		})
	}
}

// A helper that wrote nothing never ran: the route says why, from how its
// exec ended, and names what still works.
func TestPoolConsoleTerminalSaysWhyTheHelperNeverRan(t *testing.T) {
	for name, tc := range map[string]struct {
		code   int
		stderr string
		want   string
	}{
		"no agent":       {code: 127, want: sandbox.ErrPoolConsoleNoAgent.Error()},
		"agent too old":  {code: 2, stderr: "flag provided but not defined: -console-pty\nUsage of discobox-sandbox-agent:\n", want: sandbox.ErrPoolConsoleAgentTooOld.Error()},
		"something else": {code: 1, stderr: "\nbash: cannot set terminal process group\nmore\n", want: "exit status 1): bash: cannot set terminal process group"},
		"nothing at all": {code: 9, want: "exit status 9)"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stubs := newRouterTestServices()
			console := newStubPoolConsole()
			console.exitCode = tc.code
			console.stderr = strings.NewReader(tc.stderr)
			stubs.console = console
			server := newPoolConsoleTestServer(t, stubs)

			conn := dialPoolConsole(ctx, t, server, "pool-1", "")
			netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
			console.endOutput()

			got, err := frame.Read(netConn)
			if err != nil {
				t.Fatalf("read frame: %v", err)
			}
			if got.Type != frame.Error || !strings.Contains(string(got.Payload), tc.want) {
				t.Fatalf("frame = %d %q, want an error with %q", got.Type, got.Payload, tc.want)
			}
		})
	}
}

// A client that leaves a terminal closes it, which ends the helper.
func TestPoolConsoleTerminalClosesWhenTheClientLeaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)

	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	if err := conn.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("close: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !console.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("the console stayed open after its client left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A command that exits ends the session with its status, rather than dropping
// the websocket and leaving the client to guess.
func TestPoolConsoleReportsCommandExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.exitCode = 3
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)

	conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=false")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

	console.endOutput()

	got, err := frame.Read(netConn)
	if err != nil {
		t.Fatalf("read exit frame: %v", err)
	}
	if got.Type != frame.Exit {
		t.Fatalf("frame type = %d, want exit", got.Type)
	}
	exit, err := frame.DecodeExit(got.Payload)
	if err != nil {
		t.Fatalf("decode exit: %v", err)
	}
	if exit.Status != "exited" || exit.ExitCode == nil || *exit.ExitCode != 3 {
		t.Fatalf("exit payload = %#v", exit)
	}
}

// Provider errors remain visible after the handshake has been accepted.
func TestPoolConsoleReportsProviderFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	stubs.consoleErr = apperrors.NewStatusError(http.StatusNotFound, "pool not found")
	server := newPoolConsoleTestServer(t, stubs)
	socket := dialPoolConsole(ctx, t, server, "missing", "?command=true")
	next, err := frame.Read(websocket.NetConn(ctx, socket, websocket.MessageBinary))
	if err != nil || next.Type != frame.Error || !strings.Contains(string(next.Payload), "pool not found") {
		t.Fatalf("frame=%+v err=%v", next, err)
	}
}

func TestPoolConsoleRejectsHandshakeBeforeOpening(t *testing.T) {
	stubs := newRouterTestServices()
	stubs.console = newStubPoolConsole()
	server := newPoolConsoleTestServer(t, stubs)
	url := server.URL + "/api/projects/" + testDefaultProjectID + "/pools/pool-1/console?command=sh&command=-c&command=touch+sentinel"
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	headers := http.Header{"Origin": []string{"https://attacker.example"}}
	socket, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(url, "http"), &websocket.DialOptions{HTTPClient: server.Client(), HTTPHeader: headers})
	if socket != nil {
		_ = socket.CloseNow()
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin response=%v error=%v", resp, err)
	}
	stubs.mu.Lock()
	defer stubs.mu.Unlock()
	if stubs.console.poolID != "" {
		t.Fatal("rejected request opened a console")
	}
}

func TestPoolConsoleCommandStreamsStderrAndEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.stderr = strings.NewReader("stderr\n")
	console.inputClosed = make(chan struct{})
	console.exitCode = 37
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=cat&command=--help")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	_ = frame.Write(netConn, frame.Input, []byte("stdin\n"))
	_ = frame.Write(netConn, frame.CloseInput, nil)
	select {
	case <-console.inputClosed:
	case <-ctx.Done():
		t.Fatal("stdin not closed")
	}
	console.output <- []byte("stdout\n")
	console.endOutput()
	got := map[byte]string{}
	for {
		next, err := frame.Read(netConn)
		if err != nil {
			t.Fatal(err)
		}
		if next.Type == frame.Exit {
			exit, err := frame.DecodeExit(next.Payload)
			if err != nil || exit.ExitCode == nil || *exit.ExitCode != 37 {
				t.Fatalf("exit=%+v %v", exit, err)
			}
			break
		}
		got[next.Type] += string(next.Payload)
	}
	if got[frame.Stdout] != "stdout\n" || got[frame.Stderr] != "stderr\n" {
		t.Fatalf("output=%v", got)
	}
	if !reflect.DeepEqual(console.openOpts.Command, []string{"cat", "--help"}) {
		t.Fatalf("opts=%+v", console.openOpts)
	}
}

type brokenConsoleOutput struct{}

func (brokenConsoleOutput) Read([]byte) (int, error) { return 0, errors.New("driver connection lost") }

func TestPoolConsoleReportsOutputFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.stderr = brokenConsoleOutput{}
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	socket := dialPoolConsole(ctx, t, server, "pool-1", "?command=cat")
	next, err := frame.Read(websocket.NetConn(ctx, socket, websocket.MessageBinary))
	if err != nil || next.Type != frame.Error || !strings.Contains(string(next.Payload), "driver connection lost") {
		t.Fatalf("frame=%+v err=%v", next, err)
	}
}

// With no terminal, a client's Ctrl-C arrives only as a Signal frame: it
// reaches the command, which ends, and the session reports how it ended.
func TestPoolConsoleDeliversSignals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.exitCode = 130
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=journalctl&command=-f")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	console.output <- []byte("a line\n")
	if next, err := frame.Read(netConn); err != nil || next.Type != frame.Stdout {
		t.Fatalf("frame=%+v err=%v, want the command's output", next, err)
	}
	if err := frame.Write(netConn, frame.Signal, []byte("INT")); err != nil {
		t.Fatal(err)
	}
	next, err := frame.Read(netConn)
	if err != nil || next.Type != frame.Exit {
		t.Fatalf("frame=%+v err=%v, want the exit", next, err)
	}
	exit, err := frame.DecodeExit(next.Payload)
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 130 {
		t.Fatalf("exit=%+v %v", exit, err)
	}
	console.mu.Lock()
	defer console.mu.Unlock()
	if !reflect.DeepEqual(console.signals, []string{"INT"}) {
		t.Fatalf("signals=%v, want INT", console.signals)
	}
}

// A stdin write that fails, or that blocks behind a command not reading its
// stdin, holds up none of the frames behind it: Ctrl-C still reaches the
// command, and the session still reports how it ended.
func TestPoolConsoleSignalsPastAStuckStdin(t *testing.T) {
	for name, stuck := range map[string]func(*stubPoolConsole){
		"write fails":  func(c *stubPoolConsole) { c.writeErr = errors.New("stdin closed") },
		"write blocks": func(c *stubPoolConsole) { c.writeHeld = make(chan struct{}) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stubs := newRouterTestServices()
			console := newStubPoolConsole()
			stuck(console)
			console.exitCode = 130
			stubs.console = console
			server := newPoolConsoleTestServer(t, stubs)
			conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=sleep&command=600")
			netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
			for range 3 {
				if err := frame.Write(netConn, frame.Input, []byte("unread\n")); err != nil {
					t.Fatal(err)
				}
			}
			if err := frame.Write(netConn, frame.Signal, []byte("INT")); err != nil {
				t.Fatal(err)
			}
			next, err := frame.Read(netConn)
			if err != nil || next.Type != frame.Exit {
				t.Fatalf("frame=%+v err=%v, want the exit", next, err)
			}
			console.mu.Lock()
			defer console.mu.Unlock()
			if !reflect.DeepEqual(console.signals, []string{"INT"}) {
				t.Fatalf("signals=%v, want INT", console.signals)
			}
		})
	}
}

// A client that leaves while a stdin write is blocked still ends the command.
func TestPoolConsoleClosesPastABlockedStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeHeld = make(chan struct{})
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "?command=sleep&command=600")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	if err := frame.Write(netConn, frame.Input, []byte("unread\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseNow()
	for !console.isClosed() {
		select {
		case <-ctx.Done():
			t.Fatal("the console was not closed after the client left")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// startPoolConsolePump starts pumpPoolConsole on one end of a pipe against a
// console whose stdin write is held. It returns the client end and a channel
// closed when the pump returns.
func startPoolConsolePump(ctx context.Context, t *testing.T, console *stubPoolConsole, acknowledged bool) (net.Conn, <-chan struct{}) {
	t.Helper()
	console.writeHeld = make(chan struct{})
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		pumpPoolConsole(ctx, console, server, acknowledged)
	}()
	return client, pumped
}

// fillHeldConsoleInput is a session with acknowledged stdin whose client has
// sent its whole window to a command that takes none of it.
func fillHeldConsoleInput(ctx context.Context, t *testing.T, console *stubPoolConsole) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, pumped := startPoolConsolePump(ctx, t, console, true)
	if err := frame.Write(client, frame.Input, make([]byte, inputwindow.Size)); err != nil {
		t.Fatalf("write input: %v", err)
	}
	return client, pumped
}

// blockHeldConsoleInput is a session with a client that agreed no window, sent
// input until the pump's reader is left holding a frame the queue has no room
// for: the writer's held frame, a queue's worth, and that one.
func blockHeldConsoleInput(ctx context.Context, t *testing.T, console *stubPoolConsole) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, pumped := startPoolConsolePump(ctx, t, console, false)
	// A pipe write returns once the pump has read the frame, so the last of
	// these returning means the reader holds a frame it cannot queue.
	for _, size := range []int{1, inputwindow.Size, 1} {
		if err := frame.Write(client, frame.Input, make([]byte, size)); err != nil {
			t.Fatalf("write input: %v", err)
		}
	}
	return client, pumped
}

// With the input queue full and a write held, the command ending still ends
// the pump: the exit is reported and the reader stops waiting for room. The
// held write is released only by the handler's deferred Close, which the test
// stands in for.
func TestPoolConsoleEndsPastAFullInputQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	console := newStubPoolConsole()
	defer func() {
		_ = console.Close()
		if !console.writeReleased() {
			t.Error("closing the console did not release the held write")
		}
	}()
	console.exitCode = 7
	client, pumped := blockHeldConsoleInput(context.Background(), t, console)
	console.endOutput()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	next, err := frame.Read(client)
	if err != nil || next.Type != frame.Exit {
		t.Fatalf("frame=%+v err=%v, want the exit", next, err)
	}
	select {
	case <-pumped:
	case <-ctx.Done():
		t.Fatal("the session did not end after the command did")
	}
}

// A request that ends while the input queue is full and a write is held ends
// the command too: a revoked peer's console is canceled this way, and nothing
// else is reading its frames.
func TestPoolConsoleClosesWhenItsRequestEndsPastAFullInputQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	console := newStubPoolConsole()
	requestCtx, endRequest := context.WithCancel(context.Background())
	client, pumped := blockHeldConsoleInput(requestCtx, t, console)
	go func() { // the client end drains what the pump reports
		for {
			if _, err := frame.Read(client); err != nil {
				return
			}
		}
	}()
	endRequest()
	select {
	case <-pumped:
	case <-ctx.Done():
		t.Fatal("the session did not end after its request did")
	}
	if !console.isClosed() || !console.writeReleased() {
		t.Fatalf("closed=%v writeReleased=%v, want the console closed", console.isClosed(), console.writeReleased())
	}
}

// A terminal's client is read apart from the writes to the helper: one held
// behind a helper that stopped reading its stdin neither hides the client
// leaving, which closes the console, nor outlives the console's close.
func TestPoolConsoleTerminalClosesPastAHeldWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeHeld = make(chan struct{})
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	if err := frame.Write(netConn, frame.Input, []byte("unread")); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseNow()
	for !console.isClosed() || !console.writeReleased() {
		select {
		case <-ctx.Done():
			t.Fatal("the console was not closed after the client left, past a held write")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A helper whose output ends while a write to it is held ends the session:
// the route closes the console rather than waiting on the write, which only
// that close releases.
func TestPoolConsoleTerminalEndsWithTheHelperPastAHeldWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeHeld = make(chan struct{})
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	if err := frame.Write(netConn, frame.Input, []byte("unread")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := int64(0)
	exit, _ := frame.EncodeExit("exited", &code, "")
	_ = frame.Write(&out, frame.Exit, exit)
	console.output <- out.Bytes()
	console.endOutput()
	if got, err := frame.Read(netConn); err != nil || got.Type != frame.Exit {
		t.Fatalf("frame = %+v, %v; want the helper's exit", got, err)
	}
	if _, err := frame.Read(netConn); err == nil {
		t.Fatal("the session stayed open after the helper's output ended")
	}
	if !console.writeReleased() {
		t.Fatal("the held write was not released")
	}
}

// A write the helper refuses ends the console, even while its output still
// flows: the helper never closes its stdin, so it or its transport is gone,
// and a shell left up would ignore everything typed into it.
func TestPoolConsoleTerminalClosesWhenAWriteFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeErr = io.ErrClosedPipe
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

	var prompt bytes.Buffer
	_ = frame.Write(&prompt, frame.Stdout, []byte("# "))
	console.output <- prompt.Bytes()
	if got, err := frame.Read(netConn); err != nil || got.Type != frame.Stdout {
		t.Fatalf("frame = %+v, %v; want the helper's output", got, err)
	}
	if err := frame.Write(netConn, frame.Input, []byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	for !console.isClosed() {
		select {
		case <-ctx.Done():
			t.Fatal("the console stayed open after a write to it failed")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Input past the relay's bound, held up by a transport that stopped taking
// writes, ends the console rather than being dropped or leaving the client
// unread; the client is still connected when it does.
func TestPoolConsoleTerminalClosesPastItsInputLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeHeld = make(chan struct{})
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

	go func() {
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		for sent := 0; sent <= 2*consoleTerminalInputLimit; sent += len(chunk) {
			if frame.Write(netConn, frame.Input, chunk) != nil {
				return
			}
		}
	}()
	for !console.isClosed() || !console.writeReleased() {
		select {
		case <-ctx.Done():
			t.Fatal("the console stayed open past its input limit")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A write that fails before the helper wrote anything does not close the
// console: a helper that never started ends its output by itself, and the
// route still says why from its status (here: no agent on the host).
func TestPoolConsoleTerminalSaysWhyPastAWriteThatFailedFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	console := newStubPoolConsole()
	console.writeErr = io.ErrClosedPipe
	console.exitCode = agentlayer.ConsolePTYNoAgentExit
	stubs.console = console
	server := newPoolConsoleTestServer(t, stubs)
	conn := dialPoolConsole(ctx, t, server, "pool-1", "")
	netConn := websocket.NetConn(ctx, conn, websocket.MessageBinary)

	if err := frame.Write(netConn, frame.Input, []byte("typed early")); err != nil {
		t.Fatal(err)
	}
	for {
		console.mu.Lock()
		failed := console.failedWrites
		console.mu.Unlock()
		if failed > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the typed input never reached the console")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if console.isClosed() {
		t.Fatal("the console was closed by a write that failed before the helper started")
	}
	console.endOutput()
	got, err := frame.Read(netConn)
	if err != nil || got.Type != frame.Error || string(got.Payload) != sandbox.ErrPoolConsoleNoAgent.Error() {
		t.Fatalf("frame = %d %q, %v; want the no-agent error", got.Type, got.Payload, err)
	}
}

// However much stdin a client has sent a command that does not read it, its
// Ctrl-C still reaches the command and its leaving still ends it.
func TestPoolConsoleSignalsAndClosesPastAFullInputQueue(t *testing.T) {
	t.Run("signal", func(t *testing.T) {
		console := newStubPoolConsole()
		defer func() { _ = console.Close() }()
		client, _ := fillHeldConsoleInput(context.Background(), t, console)
		go func() { _ = frame.Write(client, frame.Signal, []byte("INT")) }()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			console.mu.Lock()
			got := append([]string(nil), console.signals...)
			console.mu.Unlock()
			if reflect.DeepEqual(got, []string{"INT"}) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("signals=[], want INT: the Signal frame was not read past a full stdin queue")
	})
	t.Run("client leaves", func(t *testing.T) {
		console := newStubPoolConsole()
		defer func() { _ = console.Close() }()
		client, _ := fillHeldConsoleInput(context.Background(), t, console)
		_ = client.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if console.isClosed() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the console was not closed after the client left past a full stdin queue")
	})
}

// A client that agreed the window is told the bytes the command has taken,
// those dropped after its stdin failed among them, so it never waits on a
// stdin that is gone.
func TestPoolConsoleAcknowledgesStdin(t *testing.T) {
	for name, writeErr := range map[string]error{"written": nil, "dropped": errors.New("stdin closed")} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stubs := newRouterTestServices()
			console := newStubPoolConsole()
			console.writeErr = writeErr
			stubs.console = console
			server := newPoolConsoleTestServer(t, stubs)

			url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/projects/" + testDefaultProjectID + "/pools/pool-1/console?command=cat"
			socket, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: server.Client(), Subprotocols: []string{inputwindow.Subprotocol}})
			if resp != nil && resp.Body != nil {
				defer resp.Body.Close()
			}
			if err != nil {
				t.Fatalf("dial console: %v", err)
			}
			defer func() { _ = socket.CloseNow() }()
			if socket.Subprotocol() != inputwindow.Subprotocol {
				t.Fatalf("subprotocol = %q", socket.Subprotocol())
			}
			netConn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
			for _, chunk := range []string{"first", "second"} {
				if err := frame.Write(netConn, frame.Input, []byte(chunk)); err != nil {
					t.Fatal(err)
				}
			}
			for total := uint64(0); total < uint64(len("firstsecond")); {
				next, err := frame.Read(netConn)
				if err != nil || next.Type != frame.InputAck {
					t.Fatalf("frame=%+v err=%v, want an acknowledgement", next, err)
				}
				if total, err = inputwindow.DecodeAck(next.Payload); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A terminal's route agrees no window: its helper reads the client's frames.
func TestPoolConsoleTerminalAgreesNoInputWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stubs := newRouterTestServices()
	stubs.console = newStubPoolConsole()
	server := newPoolConsoleTestServer(t, stubs)
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/projects/" + testDefaultProjectID + "/pools/pool-1/console"
	socket, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: server.Client(), Subprotocols: []string{inputwindow.Subprotocol}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial console: %v", err)
	}
	defer func() { _ = socket.CloseNow() }()
	if got := socket.Subprotocol(); got != "" {
		t.Fatalf("subprotocol = %q, want none", got)
	}
}

// A client past its window has broken the protocol: the command is ended and
// the client told why, with no exit status.
func TestPoolConsoleEndsAClientPastItsWindow(t *testing.T) {
	console := newStubPoolConsole()
	defer func() { _ = console.Close() }()
	client, pumped := fillHeldConsoleInput(context.Background(), t, console)
	go func() { _ = frame.Write(client, frame.Input, []byte("x")) }()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	next, err := frame.Read(client)
	if err != nil || next.Type != frame.Error || !strings.Contains(string(next.Payload), "window") {
		t.Fatalf("frame=%+v err=%v, want the window error", next, err)
	}
	if next, err := frame.Read(client); err == nil {
		t.Fatalf("a frame followed the error: %+v", next)
	}
	select {
	case <-pumped:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if !console.isClosed() {
		t.Fatal("the console was left open")
	}
}

// A command can close its output and go on reading stdin, so acknowledgements
// last until it exits: without them the client stops at its window.
func TestPoolConsoleAcknowledgesStdinPastTheOutputsEnd(t *testing.T) {
	console := newStubPoolConsole()
	defer func() { _ = console.Close() }()
	console.waitHeld = make(chan struct{})
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	go pumpPoolConsole(context.Background(), console, server, true)
	console.endOutput()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	// Long enough for the pump to have seen the output end.
	time.Sleep(50 * time.Millisecond)
	if err := frame.Write(client, frame.Input, []byte("late")); err != nil {
		t.Fatal(err)
	}
	next, err := frame.Read(client)
	if err != nil || next.Type != frame.InputAck {
		t.Fatalf("frame=%+v err=%v, want an acknowledgement", next, err)
	}
	close(console.waitHeld)
	if next, err = frame.Read(client); err != nil || next.Type != frame.Exit {
		t.Fatalf("frame=%+v err=%v, want the exit", next, err)
	}
}
