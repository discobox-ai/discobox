package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputqueue"
	"github.com/discobox-ai/discobox/pkg/execstream/inputwindow"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// registerPoolConsoleRoutes exposes the pool host's administrative console.
//
// Unlike the sandbox attach routes, this one is not a reverse proxy to the pool
// agent: the console is opened against the pool host's own runtime through the
// provider driver, so it still answers on a host whose agent never registered —
// which is the situation an operator opens a console for. The control plane
// therefore terminates the websocket itself. A one-off command runs over
// pipes (ADR 26-12-04-307), and the route pumps execstream frames between the
// client and it. A terminal (no command, or tty=true) is the agent's console
// helper on the pool's host, which speaks those frames itself, so the route
// relays them unread (ADR 26-12-11-469).
func registerPoolConsoleRoutes(router chi.Router, service services.PoolService) {
	router.Method(http.MethodGet, "/api/projects/{projectId}/pools/{poolId}/console", poolConsoleHandler(service))
}

func poolConsoleHandler(service services.PoolService) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeSandboxAgentProxyError(w, http.StatusServiceUnavailable, "pool service is not configured")
			return
		}
		query := r.URL.Query()
		opts := sandbox.ConsoleOptions{Command: query["command"]}
		// A console with no command is a shell on a terminal; with one, it
		// is on a terminal only when asked. This is the query a CLI from
		// before the console lost its terminal sends, too.
		opts.Terminal = len(opts.Command) == 0 || query.Get("tty") == "true"
		if opts.Terminal {
			// Refused before the upgrade, so the client reads why as an
			// HTTP error.
			rows, rowsErr := consoleDimension(query.Get("rows"))
			cols, colsErr := consoleDimension(query.Get("cols"))
			if rowsErr != nil || colsErr != nil {
				writeSandboxAgentProxyError(w, http.StatusBadRequest, "the console's rows and cols are terminal dimensions: whole numbers from 1 to 65535")
				return
			}
			opts.Rows, opts.Cols = rows, cols
		}
		// Accept validates both the handshake and Origin before anything can
		// execute on the pool host. Provider failures travel in the framed stream.
		// Only a command's frames are read here: a terminal's are relayed to
		// its helper, which agrees no window.
		var accept *websocket.AcceptOptions
		if !opts.Terminal {
			accept = &websocket.AcceptOptions{Subprotocols: []string{inputwindow.Subprotocol}}
		}
		socket, err := websocket.Accept(w, r, accept)
		if err != nil {
			return
		}
		defer socket.Close(websocket.StatusNormalClosure, "done")
		conn := websocket.NetConn(r.Context(), socket, websocket.MessageBinary)
		defer conn.Close()
		console, err := service.OpenPoolConsole(r.Context(), chi.URLParam(r, "projectId"), chi.URLParam(r, "poolId"), opts)
		if err != nil {
			_ = frame.Write(conn, frame.Error, []byte(err.Error()))
			return
		}
		defer console.Close()

		if opts.Terminal {
			relayPoolConsoleTerminal(r.Context(), console, conn)
			return
		}
		pumpPoolConsole(r.Context(), console, conn, socket.Subprotocol() == inputwindow.Subprotocol)
	})
}

// consoleDimension reads a terminal dimension from the query, where it is
// optional: empty is zero, the pty's default.
func consoleDimension(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > 0xffff {
		return 0, errors.New("not a terminal dimension")
	}
	return n, nil
}

// consoleHelperDiagnostics is how much of the console helper's stderr is kept
// to say why it never started.
const consoleHelperDiagnostics = 4 * 1024

// consoleTerminalInputLimit is how many bytes of the client's frames wait for
// the helper's exec to take them. The helper reads its stdin whatever the
// program on its terminal does (it holds typed input in a queue of its own),
// so this fills only when the exec's transport stops taking writes. Past it
// the console is closed rather than the client left unread.
const consoleTerminalInputLimit = 8 << 20

// consoleTerminalReadSize is the most one read of the client takes.
const consoleTerminalReadSize = 32 * 1024

// relayPoolConsoleTerminal relays the console helper's frames and the
// client's, both ways, without reading them (ADR 26-12-11-469 §2): the helper
// owns the terminal, and says itself how the program on it ended.
//
// The client is read on its own goroutine, never behind a write to the
// helper, so its leaving is seen whatever the helper is doing: it closes the
// console, which ends the helper and hangs the program up. So does the
// request's context ending, the helper's output ending, the input queue
// overflowing, and a write to the helper failing; closing the console is also
// what releases a write held on it.
//
// A helper that started writes at least its Exit frame. One that wrote
// nothing before its output ended never ran, and the route says why, from its
// status and stderr (consoleHelperError).
func relayPoolConsoleTerminal(ctx context.Context, console sandbox.Stream, conn net.Conn) {
	stopOnEnd := context.AfterFunc(ctx, func() { _ = console.Close() })
	defer stopOnEnd()

	diagnostics := &boundedBuffer{limit: consoleHelperDiagnostics}
	stderrDone := make(chan struct{})
	if stderr := console.Stderr(); stderr != nil {
		go func() {
			defer close(stderrDone)
			_, _ = io.Copy(diagnostics, stderr)
		}()
	} else {
		close(stderrDone)
	}

	output := &relayedOutput{to: conn, started: make(chan struct{})}
	outputEnded := make(chan struct{})
	input := inputqueue.New(consoleTerminalInputLimit)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			chunk, ok := input.Next()
			if !ok {
				return
			}
			if _, err := console.Write(chunk); err != nil {
				// The helper never closes its stdin, so a write it refuses
				// means it or its transport is gone. One that started is
				// closed rather than left a shell whose output still flows
				// ignoring what is typed. One whose output ends first never
				// started, and is left for the route to say why: closing it
				// here would cut that short, and on Docker remove the
				// container whose status says it.
				select {
				case <-output.started:
					_ = console.Close()
				case <-outputEnded:
				}
				return
			}
		}
	}()
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer input.Close()
		buf := make([]byte, consoleTerminalReadSize)
		for {
			n, err := conn.Read(buf)
			if n > 0 && !input.Push(bytes.Clone(buf[:n])) {
				// Input can't be dropped from a framed stream, and waiting
				// would stop reading the client.
				_ = console.Close()
				return
			}
			if err != nil {
				_ = console.Close()
				return
			}
		}
	}()

	// Once the helper has written anything, a frame of the route's own could
	// land inside one of its: a stream cut short is left for the client to
	// read as one that ended with no exit status.
	relayed, err := io.Copy(output, console)
	close(outputEnded)
	switch {
	case relayed > 0:
	case err != nil && !errors.Is(err, io.EOF):
		_ = frame.Write(conn, frame.Error, []byte("read pool console output: "+err.Error()))
	default:
		// Waited before the close below: closing a Docker console removes
		// the container whose status this reads.
		code, waitErr := console.Wait(ctx)
		<-stderrDone
		_ = frame.Write(conn, frame.Error, []byte(consoleHelperError(code, waitErr, diagnostics.String()).Error()))
	}
	_ = console.Close()
	_ = conn.Close()
	<-readerDone
	<-writerDone
}

// relayedOutput is the client's side of the helper's output, and says when
// the first byte of it has been relayed: from then on the helper has started.
type relayedOutput struct {
	to      io.Writer
	once    sync.Once
	started chan struct{}
}

func (o *relayedOutput) Write(p []byte) (int, error) {
	if len(p) > 0 {
		o.once.Do(func() { close(o.started) })
	}
	return o.to.Write(p)
}

// consoleHelperError says why the console helper never started, from how its
// exec ended: the guard the backend runs it behind exits
// agentlayer.ConsolePTYNoAgentExit for a host with no agent, and an agent from before the helper refuses it with
// agentlayer.ConsolePTYUnknownExit.
func consoleHelperError(code int, waitErr error, stderr string) error {
	if waitErr != nil {
		return fmt.Errorf("open the pool console's terminal: %w", waitErr)
	}
	switch code {
	case agentlayer.ConsolePTYNoAgentExit:
		return sandbox.ErrPoolConsoleNoAgent
	case agentlayer.ConsolePTYUnknownExit:
		return sandbox.ErrPoolConsoleAgentTooOld
	}
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if line == "" {
		return fmt.Errorf("the pool console's terminal ended before it started (exit status %d)", code)
	}
	return fmt.Errorf("the pool console's terminal ended before it started (exit status %d): %s", code, line)
}

// boundedBuffer keeps the first limit bytes written to it and drops the rest,
// so a reader copying into it is never held up.
type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// consoleOverrunGrace is how long the Error frame for a client that sent past
// its input window waits for output the client is not reading, before the
// connection is closed under it.
const consoleOverrunGrace = 5 * time.Second

// pumpPoolConsole moves bytes between the console's command and the framed
// websocket until one of them ends, then reports how the command ended. A
// client that leaves kills the command.
//
// Stdin is written on its own goroutine, from a queue of at most
// inputwindow.Size bytes, so a write that blocks behind a command not reading
// it, or that fails, does not hold up the frames behind it: with no terminal,
// a Signal frame is the client's only interrupt, and a client that leaves must
// still end the command.
//
// acknowledged is a client that agreed inputwindow.Subprotocol: it is told the
// bytes taken off the queue and sends no more than the window past them, so
// its frames are read without ever waiting. Any other client is bounded by
// waiting for room in the queue, which holds up the frames behind it.
func pumpPoolConsole(ctx context.Context, console sandbox.Stream, conn net.Conn, acknowledged bool) {
	// A revoked peer's streams are canceled this way, and a quiet command
	// would keep running.
	stopOnEnd := context.AfterFunc(ctx, func() { _ = console.Close() })
	defer stopOnEnd()

	// stdout, stderr and acknowledgements are written concurrently, but frames
	// must stay atomic. overrun is a client past its window: its Error frame
	// is then the only one left to send.
	var writeMu sync.Mutex
	var overrun atomic.Bool
	writeFrame := func(kind byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if overrun.Load() && kind != frame.Error {
			return nil
		}
		return frame.Write(conn, kind, payload)
	}

	input := inputqueue.New(inputwindow.Size)
	// consumed is the Input bytes done with: written to the command's stdin,
	// or dropped because that stdin is gone.
	var consumed atomic.Uint64
	unacknowledged := make(chan struct{}, 1)
	consume := func(n int) {
		consumed.Add(uint64(n))
		select {
		case unacknowledged <- struct{}{}:
		default:
		}
	}
	// inputClosed is a CloseInput frame, as against the queue ending because
	// the client left or the session did.
	var inputClosed atomic.Bool
	go func() {
		failed := false
		for {
			chunk, ok := input.Next()
			if !ok {
				break
			}
			if !failed {
				if _, err := console.Write(chunk); err != nil {
					failed = true
				}
			}
			consume(len(chunk))
		}
		if inputClosed.Load() && !failed {
			_ = console.CloseWrite()
		}
	}()

	// Acknowledgements have their own goroutine, so output the client is not
	// reading holds up neither the command's stdin nor the frame reader.
	stopAcks := make(chan struct{})
	acksDone := make(chan struct{})
	go func() {
		defer close(acksDone)
		if !acknowledged {
			return
		}
		for {
			select {
			case <-stopAcks:
				return
			case <-unacknowledged:
				if writeFrame(frame.InputAck, inputwindow.EncodeAck(consumed.Load())) != nil {
					return
				}
			}
		}
	}()

	// roomCtx ends a wait for room in the queue: the request ending, or the
	// command.
	roomCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer input.Close()
		var received uint64
		for {
			next, err := frame.Read(conn)
			if err != nil {
				// The client is gone, and with it the command's reader.
				// Closed before the input queue, so the command does not read
				// cut-off input as the end of its stdin.
				_ = console.Close()
				return
			}
			switch next.Type {
			case frame.Input:
				n := len(next.Payload)
				if n == 0 {
					continue
				}
				received += uint64(n)
				switch {
				case acknowledged && received-consumed.Load() > inputwindow.Size:
					overrun.Store(true)
					_ = console.Close()
					grace := time.AfterFunc(consoleOverrunGrace, func() { _ = conn.Close() })
					_ = writeFrame(frame.Error, []byte("the client sent more stdin than its window allows"))
					grace.Stop()
					return
				case inputClosed.Load():
					consume(n)
				case acknowledged:
					// The window is the queue's bound, so this has room.
					input.Push(next.Payload)
				case !input.PushWait(roomCtx, next.Payload):
					return
				}
			case frame.CloseInput:
				inputClosed.Store(true)
				input.Close()
			case frame.Signal:
				// With no terminal, a client's Ctrl-C reaches the command
				// only as this frame. A signal the backend cannot deliver
				// is dropped, as a terminal would drop it.
				_ = console.Signal(ctx, string(next.Payload))
			}
		}
	}()

	var output sync.WaitGroup
	outputErrors := make(chan error, 2)
	copyOutput := func(reader io.Reader, kind byte) {
		defer output.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := reader.Read(buf)
			if n > 0 {
				if err := writeFrame(kind, buf[:n]); err != nil {
					_ = console.Close()
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					outputErrors <- err
					_ = console.Close()
				}
				return
			}
		}
	}
	output.Add(1)
	go copyOutput(console, frame.Stdout)
	if stderr := console.Stderr(); stderr != nil {
		output.Add(1)
		go copyOutput(stderr, frame.Stderr)
	}
	output.Wait()
	// A command can close its output and go on reading stdin, so
	// acknowledgements last until it has exited, not until its output ends.
	var outputErr error
	var exit []byte
	select {
	case outputErr = <-outputErrors:
	default:
		if !overrun.Load() {
			exit = poolConsoleExit(ctx, console)
		}
	}
	close(stopAcks)
	<-acksDone
	switch {
	case overrun.Load():
		// The reader is sending why.
		<-done
	case outputErr != nil:
		_ = writeFrame(frame.Error, []byte("read pool console output: "+outputErr.Error()))
	case exit != nil:
		_ = writeFrame(frame.Exit, exit)
	}
	_ = conn.Close()
	stopWaiting()
	<-done
}

// poolConsoleExit waits for the command and is the Exit frame's payload: its
// exit status, or why none came.
func poolConsoleExit(ctx context.Context, console sandbox.Stream) []byte {
	code, err := console.Wait(ctx)
	status, exitCode, message := "exited", new(int64(code)), ""
	if err != nil {
		status, exitCode, message = "failed", nil, err.Error()
	}
	payload, err := frame.EncodeExit(status, exitCode, message)
	if err != nil {
		return nil
	}
	return payload
}
