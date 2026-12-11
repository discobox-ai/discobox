package server

import (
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

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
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

	mu          sync.Mutex
	written     []byte
	signals     []string
	closed      bool
	stderr      io.Reader
	inputClosed chan struct{}
	// writeErr fails every stdin write; writeHeld, when set, holds each one
	// until the console is closed, as a command that never reads its stdin
	// holds a full pipe.
	writeErr    error
	writeHeld   chan struct{}
	releaseHeld sync.Once
	exitCode    int
	exitErr     error
}

func newStubPoolConsole() *stubPoolConsole {
	return &stubPoolConsole{output: make(chan []byte, 8)}
}

func (c *stubPoolConsole) Read(p []byte) (int, error) {
	chunk, ok := <-c.output
	if !ok {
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

func (c *stubPoolConsole) Wait(context.Context) (int, error) { return c.exitCode, c.exitErr }

func (c *stubPoolConsole) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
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

// The console runs a command and has no terminal: an open with no command, or
// one that asks for a terminal, is refused as an HTTP error before the upgrade,
// and opens nothing.
func TestPoolConsoleRefusesNoCommandAndATerminal(t *testing.T) {
	for name, query := range map[string]string{
		"no command": "",
		"terminal":   "?command=top&tty=true",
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

	_ = console.Close()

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
	_ = console.Close()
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

// fillHeldConsoleInput starts pumpPoolConsole on one end of a pipe against a
// console whose stdin write is held, and writes input frames from the other
// end until the one the pump's reader is left holding for a full queue: the
// writer's held frame, the queue, and that one. It returns the client end and
// a channel closed when the pump returns.
func fillHeldConsoleInput(ctx context.Context, t *testing.T, console *stubPoolConsole) (net.Conn, <-chan struct{}) {
	t.Helper()
	console.writeHeld = make(chan struct{})
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		pumpPoolConsole(ctx, console, server)
	}()
	// A pipe write returns once the pump has read the frame, so the last of
	// these returning means the reader holds a frame it cannot queue.
	for range consoleInputQueue + 2 {
		if err := frame.Write(client, frame.Input, []byte("unread\n")); err != nil {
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
	client, pumped := fillHeldConsoleInput(context.Background(), t, console)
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
// the command too: a revoked peer's console is cancelled this way, and nothing
// else is reading its frames.
func TestPoolConsoleClosesWhenItsRequestEndsPastAFullInputQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	console := newStubPoolConsole()
	requestCtx, endRequest := context.WithCancel(context.Background())
	client, pumped := fillHeldConsoleInput(requestCtx, t, console)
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
