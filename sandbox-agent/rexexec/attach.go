package rexexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
)

// What an attach to a run uses (ADR 26-12-08-817 §7): a data stream to its
// block, the input, size and signals its client sends, and the program's end.

// DataBlock is a data stream opened to a block as it was launched: all the
// program writes comes through it.
type DataBlock struct {
	Block  string
	Stream *RunData
}

// AwaitData asks for a data stream to the next block launched with a label,
// opened before the launch starts the block's program. The channel takes at
// most one. Call cancel once, when no more is wanted: it closes a stream
// nobody took.
func (r *Runtime) AwaitData(label string) (streams <-chan DataBlock, cancel func()) {
	ch := make(chan DataBlock, 1)
	r.mu.Lock()
	r.awaiting[label] = append(r.awaiting[label], ch)
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		r.awaiting[label] = slices.DeleteFunc(r.awaiting[label], func(other chan DataBlock) bool { return other == ch })
		if len(r.awaiting[label]) == 0 {
			delete(r.awaiting, label)
		}
		r.mu.Unlock()
		select {
		case unused := <-ch:
			_ = unused.Stream.Close()
		default:
		}
	}
}

// serveAwaiting opens a data stream to a new block for each that awaits one.
// One that cannot be opened is left waiting: its attach opens its own once
// the run is recorded.
func (r *Runtime) serveAwaiting(ctx context.Context, current *session, label, block string) {
	r.mu.Lock()
	waiting := slices.Clone(r.awaiting[label])
	r.mu.Unlock()
	for _, ch := range waiting {
		stream, err := OpenRunData(ctx, r.cfg.Socket, current.id, block)
		if err != nil {
			slog.Warn("open a rex block's data for an attach", "block", block, "error", err)
			return
		}
		r.mu.Lock()
		// Still waiting: a cancel closes what it finds in the channel, so
		// nothing is sent once it has run.
		if slices.Contains(r.awaiting[label], ch) && len(ch) == 0 {
			ch <- DataBlock{Block: block, Stream: stream}
			stream = nil
		}
		r.mu.Unlock()
		if stream != nil {
			_ = stream.Close()
		}
	}
}

// OpenData opens a data stream to a run's block: a snapshot of the terminal
// as it is, then what the program writes after it. An ended run's block has
// one while it lingers.
//
// Each is on a rex client of its own (OpenRunData): rex refuses a client a
// second data connection to a block, and every attach to a run has one.
func (r *Runtime) OpenData(ctx context.Context, ref RunRef) (*RunData, error) {
	if ref.Block == "" {
		return nil, errors.New("the run has no rex block")
	}
	current, err := r.awaitSession(ctx)
	if err != nil {
		return nil, err
	}
	return OpenRunData(ctx, r.cfg.Socket, current.id, ref.Block)
}

// ended is a channel for a run that is over.
var ended = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Done is closed once a run's program has exited and its output is recorded,
// or the run has been retired.
func (r *Runtime) Done(ref RunRef) <-chan struct{} {
	run, err := r.run(ref)
	if err != nil {
		return ended
	}
	return run.exited
}

// Touch records that a client acted on a run: attached to it, or left.
func (r *Runtime) Touch(ref RunRef) {
	run, err := r.run(ref)
	if err != nil {
		return
	}
	run.mu.Lock()
	run.accessAt = time.Now().UTC()
	run.mu.Unlock()
}

// writeWait bounds how long a write rex has been sent is waited for. It is long
// because giving up leaves unknown whether the input arrived, and its sender
// then sends it again: a rex slow to take input holds the sender, as a full
// terminal does.
const writeWait = 5 * time.Minute

// Write types an attached client's input into a run's terminal as it is. It
// waits within ctx for a session that is being taken up again, and then, past
// ctx's end, for rex to queue the input for the program: a write cut off as a
// client leaves may still arrive. ErrEnded is a run whose program has exited;
// after any other error the input may or may not have arrived.
func (r *Runtime) Write(ctx context.Context, ref RunRef, text string) error {
	if _, err := r.awaitSession(ctx); err != nil {
		return err
	}
	run, err := r.run(ref)
	if err != nil {
		return err
	}
	// rex's block outlives the program for a while, and what it answers a
	// write to one is not input's refusal.
	if run.Exited() {
		return ErrEnded
	}
	sent, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeWait)
	defer cancel()
	if err := r.Type(sent, ref, text); err != nil {
		return err
	}
	r.Touch(ref)
	return nil
}

// Resize sizes a run's terminal as an attached client asked: the last to ask
// wins. rex applies a size at once only for the block's owner, so the agent
// takes the block first.
func (r *Runtime) Resize(ctx context.Context, ref RunRef, rows, cols uint16) error {
	current, err := r.connected()
	if err != nil {
		return err
	}
	if err := current.ctl.call(ctx, "session.own_block", map[string]any{
		"session_id": current.id, "block_ids": []string{ref.Block}, "mode": "take",
	}, nil); err != nil {
		return err
	}
	return current.ctl.terminalMethod(ctx, current.id, ref.Block, "resize", map[string]any{"columns": cols, "rows": rows}, nil)
}

// Signal sends a run's program a signal, and returns how the platform carried
// it. The agent signals it itself, the terminal's foreground group first, and
// only a group it finds in the run's scope. A run with a launcher from before
// keepers is asked of its launcher (ADR 26-12-12-338 §7).
func (r *Runtime) Signal(ctx context.Context, ref RunRef, name string) (procio.Delivery, error) {
	delivery := procio.Delivery{Requested: name}
	if ref.Kept {
		if run, err := r.run(ref); err != nil || run.Exited() {
			return delivery, ErrEnded
		}
		delivery, err := procio.SignalProgram(int(ref.PID), func(group int) bool {
			return groupInUnit(r.cfg.InUnit, group, ref.Unit)
		}, name)
		if errors.Is(err, syscall.ESRCH) {
			return delivery, ErrEnded
		}
		return delivery, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", ref.Socket)
	if err != nil {
		return delivery, fmt.Errorf("reach the run's launcher: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := WriteLine(conn, RunRequest{Signal: name}); err != nil {
		return delivery, fmt.Errorf("signal the program: %w", err)
	}
	reader := NewLineReader(conn)
	for {
		var update WatchUpdate
		if err := reader.Read(&update); err != nil {
			return delivery, fmt.Errorf("signal the program: the run's launcher did not answer: %w", err)
		}
		switch {
		case update.Signaled != nil && update.Signaled.Error != "":
			return update.Signaled.Delivery, errors.New(update.Signaled.Error)
		case update.Signaled != nil:
			return update.Signaled.Delivery, nil
		case update.Exited:
			return delivery, ErrEnded
		}
	}
}
