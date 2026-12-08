package execs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"
)

// restartWriteTimeout bounds storing one record: a busy database must not
// hold the shim's exit for longer than the write is worth.
const restartWriteTimeout = 5 * time.Second

// restartWriter stores the resume records a terminal's program reports over
// OSC 7577 (ADR 26-12-04-219). The emulator that hears a report runs under
// the stream lock, so Register only queues the record, and one goroutine
// writes it. Each record replaces the last, so only the newest pending one is
// kept: the ones it replaced would be overwritten as soon as they were
// written.
type restartWriter struct {
	execID   string
	recorder RestartCommandRecorder

	mu sync.Mutex
	// pending is the record not yet written, nil for a removal, and reason
	// why; queued says whether there is one, which a nil pending cannot.
	pending *RestartCommand
	reason  string
	queued  bool
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

func newRestartWriter(execID string, recorder RestartCommandRecorder) *restartWriter {
	w := &restartWriter{
		execID:   execID,
		recorder: recorder,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go w.run()
	return w
}

// Register queues restart, nil to remove the record, for reason. It never
// blocks.
func (w *restartWriter) Register(restart *RestartCommand, reason string) {
	w.mu.Lock()
	w.pending, w.reason, w.queued = restart.Clone(), reason, true
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Close writes what is still queued and stops, so a report made just before
// the exec stops is not lost with the shim.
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
	restart, reason, queued := w.pending, w.reason, w.queued
	w.pending, w.reason, w.queued = nil, "", false
	w.mu.Unlock()
	if !queued {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), restartWriteTimeout)
	defer cancel()
	if err := w.recorder.SetExecRestartCommand(ctx, w.execID, restart, reason); err != nil {
		slog.Error("store exec resume record", "execID", w.execID, "reason", reason, "error", err)
		return
	}
	if restart == nil {
		slog.Info("exec resume record removed", "execID", w.execID, "reason", reason)
		return
	}
	slog.Info("exec resume record registered", "execID", w.execID, "argv", restart.Argv, "cwd", restart.Cwd)
}

// newRestartToken is a terminal run's OSC7577_TOKEN: random, so output a
// program only prints cannot carry a valid MAC. 32 hex digits is inside the
// protocol's 22 to 64 characters.
func newRestartToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
