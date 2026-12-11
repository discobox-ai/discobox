package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// registerPoolConsoleRoutes exposes the pool host's administrative console.
//
// Unlike the sandbox attach routes, this one is not a reverse proxy to the pool
// agent: the console is opened against the pool host's own runtime through the
// provider driver, so it still answers on a host whose agent never registered —
// which is the situation an operator opens a console for. The control plane
// therefore terminates the websocket itself and pumps execstream frames between
// the client and the console's one command, which runs over pipes: there is no
// terminal (ADR 26-12-04-307).
func registerPoolConsoleRoutes(router chi.Router, service services.PoolService) {
	router.Method(http.MethodGet, "/projects/{projectId}/pools/{poolId}/console", poolConsoleHandler(service))
}

func poolConsoleHandler(service services.PoolService) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeSandboxAgentProxyError(w, http.StatusServiceUnavailable, "pool service is not configured")
			return
		}
		query := r.URL.Query()
		opts := sandbox.ConsoleOptions{Command: query["command"]}
		// Refused before the upgrade, so the client reads why as an HTTP error.
		if len(opts.Command) == 0 {
			writeSandboxAgentProxyError(w, http.StatusBadRequest, "the pool console runs a command and has no interactive shell: give it a command to run")
			return
		}
		// A client that asks for a terminal would draw the command's piped
		// output as if it came from one; a CLI from before the console lost
		// its terminal asks for one whenever its stdin is a terminal.
		if query.Get("tty") == "true" {
			writeSandboxAgentProxyError(w, http.StatusBadRequest, "the pool console has no terminal: run the command without one (an older discobox CLI asks for one when stdin is a terminal; update it)")
			return
		}
		// Accept validates both the handshake and Origin before anything can
		// execute on the pool host. Provider failures travel in the framed stream.
		socket, err := websocket.Accept(w, r, nil)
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

		pumpPoolConsole(r.Context(), console, conn)
	})
}

// consoleInputQueue is how many stdin frames wait for the command while an
// earlier one is still being written. It bounds what a command that does not
// read its stdin holds on the server; past it, reading frames waits for room.
const consoleInputQueue = 8

// pumpPoolConsole moves bytes between the console's command and the framed
// websocket until one of them ends, then reports how the command ended. A
// client that leaves kills the command.
//
// Stdin is written on its own goroutine, so a write that blocks behind a
// command not reading it, or that fails, never holds up the frames behind it:
// with no terminal, a Signal frame is the client's only interrupt, and a client
// that leaves must still end the command.
func pumpPoolConsole(ctx context.Context, console sandbox.Stream, conn net.Conn) {
	// stdin carries Input and CloseInput frames to the command in order.
	stdin := make(chan frame.Frame, consoleInputQueue)
	go func() {
		failed := false
		for next := range stdin {
			switch {
			case failed:
				// The command's stdin is gone; what the client still sends
				// for it is dropped, while its other frames are still read.
			case next.Type == frame.CloseInput:
				_ = console.CloseWrite()
			default:
				if _, err := console.Write(next.Payload); err != nil {
					failed = true
				}
			}
		}
	}()
	finished := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(stdin)
		for {
			next, err := frame.Read(conn)
			if err != nil {
				// The client is gone, and with it the command's reader. This
				// does not wait for a pending stdin write: closing the
				// console is what ends it.
				_ = console.Close()
				return
			}
			switch next.Type {
			case frame.Input, frame.CloseInput:
				select {
				case stdin <- next:
				case <-finished:
					return
				case <-ctx.Done():
					// The request ended (a revoked peer's streams are
					// cancelled this way) while the queue is full and a
					// write is held: nothing else is reading, and a quiet
					// command would keep running. Closing the console ends it.
					_ = console.Close()
					return
				}
			case frame.Signal:
				// With no terminal, a client's Ctrl-C reaches the command
				// only as this frame. A signal the backend cannot deliver
				// is dropped, as a terminal would drop it.
				_ = console.Signal(ctx, string(next.Payload))
			}
		}
	}()

	// stdout and stderr can arrive concurrently, but frames must stay atomic.
	var writeMu sync.Mutex
	writeFrame := func(kind byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return frame.Write(conn, kind, payload)
	}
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
	select {
	case err := <-outputErrors:
		_ = frame.Write(conn, frame.Error, []byte("read pool console output: "+err.Error()))
	default:
		writePoolConsoleExit(ctx, console, conn)
	}
	_ = conn.Close()
	close(finished)
	<-done
}

// writePoolConsoleExit reports the command's exit status, or why none came.
func writePoolConsoleExit(ctx context.Context, console sandbox.Stream, conn net.Conn) {
	code, err := console.Wait(ctx)
	if err != nil {
		payload, encodeErr := frame.EncodeExit("failed", nil, err.Error())
		if encodeErr == nil {
			_ = frame.Write(conn, frame.Exit, payload)
		}
		return
	}
	exitCode := int64(code)
	payload, err := frame.EncodeExit("exited", &exitCode, "")
	if err != nil {
		return
	}
	_ = frame.Write(conn, frame.Exit, payload)
}
