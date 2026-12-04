package execs

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/restartcommand"
)

// restartWriteTimeout bounds storing one registration: a busy database must
// not hold the shim's exit for longer than the write is worth.
const restartWriteTimeout = 5 * time.Second

// restartWriter stores the restart commands an exec's program registers over
// OSC 7577 (ADR 26-12-04-219). The emulator that hears one runs under the
// stream lock, so Register only queues it, and one goroutine writes it.
// Each registration replaces the last, so only the newest pending one is kept:
// the ones it replaced would be overwritten as soon as they were written.
type restartWriter struct {
	execID   string
	scope    string
	recorder RestartCommandRecorder

	mu sync.Mutex
	// pending is the registration not yet written, and queued whether there is
	// one: a clear is a nil command, so the command alone cannot say.
	pending []string
	queued  bool
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

func newRestartWriter(execID, scope string, recorder RestartCommandRecorder) *restartWriter {
	w := &restartWriter{
		execID:   execID,
		scope:    scope,
		recorder: recorder,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go w.run()
	return w
}

// Register queues command, nil for a clear. It never blocks.
func (w *restartWriter) Register(command []string) {
	w.mu.Lock()
	w.pending = append([]string(nil), command...)
	w.queued = true
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Close writes what is still queued and stops, so a registration made just
// before the exec stops is not lost with the shim.
func (w *restartWriter) Close() {
	close(w.stop)
	<-w.done
}

func (w *restartWriter) run() {
	defer close(w.done)
	for {
		select {
		case <-w.wake:
			w.flush()
		case <-w.stop:
			w.flush()
			return
		}
	}
}

func (w *restartWriter) flush() {
	w.mu.Lock()
	command, queued := w.pending, w.queued
	w.pending, w.queued = nil, false
	w.mu.Unlock()
	if !queued {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), restartWriteTimeout)
	defer cancel()
	if err := w.recorder.SetExecRestartCommand(ctx, w.execID, w.scope, command); err != nil {
		slog.Error("store exec restart command", "execID", w.execID, "error", err)
		return
	}
	if len(command) == 0 {
		slog.Info("exec restart command cleared", "execID", w.execID)
		return
	}
	slog.Info("exec restart command registered", "execID", w.execID, "command", command)
}

// newRestartToken is a run's OSC 7577 token: random, so output a program
// only prints cannot carry it.
func newRestartToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// registerRestart takes an OSC 7577 report the program wrote, and queues it
// when it carries this run's token. Text the terminal only shows — a file
// printed with cat, a log, a web page — cannot know the token, so it cannot
// choose what a revived terminal runs (ADR 26-12-04-219). It runs inside the
// emulator, so it only queues.
func (r *shimRuntime) registerRestart(report restartcommand.Report) {
	if subtle.ConstantTimeCompare([]byte(report.Token), []byte(r.restartToken)) != 1 {
		return
	}
	r.restarts.Register(report.Command)
}
