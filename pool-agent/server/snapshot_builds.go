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

	"github.com/coder/websocket"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/inputqueue"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// A snapshot build is reached through the guest the pool agent holds for it,
// by its key, on every runtime (ADR 26-11-23-004 §4): its feature logs, read
// by the pool agent's own fixed tail, and a command or shell in its box,
// which keeps its result from being committed (§5). The server forwards both
// from its admin routes; neither is in the generated API, since each is an
// unbounded stream.

func registerSnapshotBuildRoutes(router chi.Router, service *sandboxService) {
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/snapshot-builds/{key}/logs", service.snapshotBuildLogsHandler())
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/snapshot-builds/{key}/exec", service.snapshotBuildExecHandler())
}

// snapshotBuildLogsHandler streams a build's feature logs as text: `feature`
// names one, `tail` how many lines of each, and `follow` keeps reading until
// the build ends.
func (s *sandboxService) snapshotBuildLogsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeTree(r, ScopeSnapshotBuildRead); err != nil {
			writeProblem(w, statusCodeForTreeError(err), err.Error())
			return
		}
		query := r.URL.Query()
		req := sandboxruntime.SnapshotLogsRequest{Feature: query.Get("feature"), Follow: query.Get("follow") == "true"}
		if tail := query.Get("tail"); tail != "" {
			lines, err := strconv.Atoi(tail)
			if err != nil || lines < 0 {
				writeProblem(w, http.StatusBadRequest, "tail must be a count of lines")
				return
			}
			req.Lines = lines
		}
		out := &startedWriter{w: w}
		err := s.runtime.SnapshotBuildLogs(r.Context(), chi.URLParam(r, "key"), req, out)
		if err != nil && !out.started {
			writeProblem(w, statusCodeForSnapshotBuildError(err), err.Error())
		}
	})
}

// startedWriter writes a streamed body, flushing each write, and reports
// whether it has begun: an error before it has is still the response's.
type startedWriter struct {
	w       http.ResponseWriter
	started bool
}

func (s *startedWriter) Write(p []byte) (int, error) {
	if !s.started {
		s.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
	n, err := s.w.Write(p)
	if flusher, ok := s.w.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, err
}

// snapshotBuildExecHandler runs a command, or a shell, in a build's box over
// a WebSocket carrying execstream frames, as `admin pool console` does:
// `command` (repeated) is its argv, none a login shell on a terminal, and
// `tty` asks for the command on a terminal of `rows` by `cols`. A command
// runs over pipes, stdout and stderr apart. A terminal is the box's own agent
// run as the console helper (`agentlayer.ConsolePTYCommand`), which makes the
// pty and speaks frames over its pipes: they are relayed unread both ways,
// since the guest's exec has no terminal of its own. The session ends when the
// command exits, the caller leaves, or the build ends.
func (s *sandboxService) snapshotBuildExecHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeTree(r, ScopeSnapshotBuildExec); err != nil {
			writeProblem(w, statusCodeForTreeError(err), err.Error())
			return
		}
		query := r.URL.Query()
		argv := query["command"]
		terminal := query.Get("tty") == "true" || len(argv) == 0
		req := machine.ExecRequest{Argv: argv}
		if terminal {
			req.Argv = agentlayer.ConsolePTYArgs(agentlayer.AgentPath, int(dimension(query.Get("rows"))), int(dimension(query.Get("cols"))), argv)
		}
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.Close(websocket.StatusNormalClosure, "done")
		conn := websocket.NetConn(r.Context(), socket, websocket.MessageBinary)
		defer conn.Close()
		process, ended, err := s.runtime.SnapshotBuildExec(r.Context(), chi.URLParam(r, "key"), req)
		if err != nil {
			_ = frame.Write(conn, frame.Error, []byte(err.Error()))
			return
		}
		defer process.Close()
		pumpSnapshotBuildExec(ended, process, conn, terminal)
	})
}

// snapshotBuildInputLimit is how many bytes of the caller's input wait for the
// process to take them. A process that stops reading its stdin does not hold
// up reading the caller (its leaving, a signal): the queue only fills when the
// exec's transport stops taking writes, and then the session is ended rather
// than the input dropped, since a paste that loses its middle runs a different
// script.
const snapshotBuildInputLimit = 8 << 20

// snapshotBuildReadSize is the most one read of a terminal caller takes.
const snapshotBuildReadSize = 32 * 1024

// snapshotBuildHelperDiagnostics is how much of the console helper's stderr is
// kept to say why it never started.
const snapshotBuildHelperDiagnostics = 4 * 1024

// pumpSnapshotBuildExec moves the caller's frames to process and its output
// back until the process exits, the caller leaves, or ended does.
//
// The caller is read on its own goroutine, never behind a write to the
// process, so its leaving ends the process whatever the process is doing; its
// input is queued apart from that read (`server/REVIEW.md`, the pool console's
// stdin path). A command's session ends with an Exit frame the route writes.
// A terminal's process is the console helper, which owns the frames: they are
// relayed unread both ways, and the route writes none of its own once the
// helper has written anything, which would land inside the helper's stream. A
// helper that wrote nothing never ran, and the route says why in one Error
// frame.
func pumpSnapshotBuildExec(ended context.Context, process machine.Process, conn net.Conn, terminal bool) {
	stop := context.AfterFunc(ended, func() { _ = process.Close() })
	defer stop()
	input := inputqueue.New(snapshotBuildInputLimit)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			chunk, ok := input.Next()
			if !ok {
				if !terminal {
					// The caller closed its input and what it sent is written.
					_ = process.CloseStdin()
				}
				return
			}
			if _, err := process.Write(chunk); err != nil {
				_ = process.Close()
				return
			}
		}
	}()
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		// The caller is gone, or past what is held for it: its process goes
		// with it.
		defer func() { _ = process.Close() }()
		defer input.Close()
		if terminal {
			buf := make([]byte, snapshotBuildReadSize)
			for {
				n, err := conn.Read(buf)
				if n > 0 && !input.Push(bytes.Clone(buf[:n])) {
					return
				}
				if err != nil {
					return
				}
			}
		}
		for {
			next, err := frame.Read(conn)
			if err != nil {
				return
			}
			switch next.Type {
			case frame.Input:
				if !input.Push(next.Payload) {
					return
				}
			case frame.CloseInput:
				input.Close()
			case frame.Signal:
				// The process has no signal to take: closing it is how the
				// guest delivers one, and the session reports how it ended.
				return
			}
		}
	}()

	var writeMu sync.Mutex
	writeFrame := func(kind byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return frame.Write(conn, kind, payload)
	}
	var code int
	var err error
	diagnostics := &boundedBuffer{limit: snapshotBuildHelperDiagnostics}
	var relayed atomic.Int64
	if terminal {
		code, err = process.Wait(&relayWriter{n: &relayed, to: conn}, diagnostics)
	} else {
		code, err = process.Wait(&frameWriter{kind: frame.Stdout, write: writeFrame}, &frameWriter{kind: frame.Stderr, write: writeFrame})
	}
	switch {
	case terminal && relayed.Load() > 0:
		// A frame of the route's own could land inside one of the helper's:
		// a stream cut short is left for the caller to read as one that
		// ended with no exit status.
	case terminal && ended.Err() != nil:
		_ = writeFrame(frame.Error, []byte("the snapshot build ended, and its box with it"))
	case terminal:
		_ = writeFrame(frame.Error, []byte(snapshotBuildHelperError(code, err, diagnostics.String())))
	case ended.Err() != nil:
		payload, _ := frame.EncodeExit("failed", nil, "the snapshot build ended, and its box with it")
		_ = writeFrame(frame.Exit, payload)
	case err != nil:
		payload, _ := frame.EncodeExit("failed", nil, err.Error())
		_ = writeFrame(frame.Exit, payload)
	default:
		exitCode := int64(code)
		payload, _ := frame.EncodeExit("exited", &exitCode, "")
		_ = writeFrame(frame.Exit, payload)
	}
	_ = conn.Close()
	_ = process.Close()
	<-readerDone
	<-writerDone
}

// snapshotBuildHelperError says why the console helper never started, from how
// its exec ended and the first line of its stderr, which the caller's terminal
// is shown escaped: the box wrote it, and a box is not trusted.
func snapshotBuildHelperError(code int, waitErr error, stderr string) string {
	if waitErr != nil {
		return "open the build's terminal: " + waitErr.Error()
	}
	switch code {
	case agentlayer.ConsolePTYNoAgentExit:
		return "the build's box has no agent to open a terminal"
	case agentlayer.ConsolePTYUnknownExit:
		return "the build's box agent is too old to open a terminal"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if line == "" {
		return fmt.Sprintf("the build's terminal ended before it started (exit status %d)", code)
	}
	return fmt.Sprintf("the build's terminal ended before it started (exit status %d): %s", code, line)
}

// relayWriter passes the helper's output to the caller and counts it: a helper
// that wrote nothing never ran.
type relayWriter struct {
	n  *atomic.Int64
	to io.Writer
}

func (r *relayWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		r.n.Add(int64(len(p)))
	}
	return r.to.Write(p)
}

// boundedBuffer keeps the first limit bytes written to it and drops the rest,
// so a process writing it is never held up or made to grow the agent.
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

// frameWriter writes each write as one frame of kind.
type frameWriter struct {
	kind  byte
	write func(byte, []byte) error
}

func (f *frameWriter) Write(p []byte) (int, error) {
	if err := f.write(f.kind, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// dimension is a terminal size from a query value, or zero for none.
func dimension(value string) uint16 {
	size, err := strconv.Atoi(value)
	if err != nil || size <= 0 || size > 0xffff {
		return 0
	}
	return uint16(size)
}

// statusCodeForSnapshotBuildError is how a refused read or exec of a build
// is answered.
func statusCodeForSnapshotBuildError(err error) int {
	switch {
	case errors.Is(err, sandboxruntime.ErrSnapshotBuildNotFound), errors.Is(err, sandboxruntime.ErrSnapshotFeatureUnknown):
		return http.StatusNotFound
	case errors.Is(err, sandboxruntime.ErrSnapshotBuildQueued), errors.Is(err, sandboxruntime.ErrSnapshotBuildNoFeatures), errors.Is(err, sandboxruntime.ErrSnapshotBuildProvisioned):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}
