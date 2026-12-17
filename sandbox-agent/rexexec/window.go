package rexexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"
)

// The window of a restore (ADR 26-12-12-338 §3): from the list of a new
// instance's blocks until every expected shell has been taken back, has
// failed to be, or did not call in.

type takeoverWindow struct {
	session *session
	blocks  map[string]*takeover
	// shut refuses any later call, once the window's time is up.
	shut bool
	// changed closes, and is replaced, whenever a takeover moves.
	changed chan struct{}
}

type takeover struct {
	expected Expected
	// called is set once the shell has called in, and resolved once its
	// takeover has ended.
	called, resolved bool
	confirm          chan confirmation
}

type confirmation struct {
	ok bool
	// ack receives the answer to the shell.
	ack chan error
}

func (r *Runtime) openWindow(current *session, expected []Expected) *takeoverWindow {
	window := &takeoverWindow{session: current, blocks: map[string]*takeover{}, changed: make(chan struct{})}
	for _, e := range expected {
		window.blocks[e.BlockID] = &takeover{expected: e, confirm: make(chan confirmation, 1)}
	}
	r.mu.Lock()
	r.window = window
	r.windowMovedLocked()
	r.mu.Unlock()
	return window
}

// closeWindow forgets the window. A takeover still confirming keeps its own
// state.
func (r *Runtime) closeWindow() {
	r.mu.Lock()
	r.window = nil
	r.windowMovedLocked()
	r.mu.Unlock()
}

// windowMovedLocked wakes whatever waits on the window.
func (r *Runtime) windowMovedLocked() {
	close(r.moved)
	r.moved = make(chan struct{})
}

// awaitTakeovers waits for every expected shell to be taken back or given up.
func (r *Runtime) awaitTakeovers(ctx context.Context, current *session, window *takeoverWindow) {
	deadline := time.After(windowWait)
	for {
		r.mu.Lock()
		moved := r.moved
		uncalled, unresolved := 0, 0
		for _, t := range window.blocks {
			if !t.called && !t.resolved {
				uncalled++
			}
			if !t.resolved {
				unresolved++
			}
		}
		shut := window.shut
		r.mu.Unlock()
		if unresolved == 0 {
			return
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return
		case <-current.ctl.done:
			return
		case <-deadline:
			if !shut {
				r.shutWindow(ctx, current, window)
			}
		}
	}
}

// shutWindow closes every expected block that has not called in.
func (r *Runtime) shutWindow(ctx context.Context, current *session, window *takeoverWindow) {
	r.mu.Lock()
	window.shut = true
	var late []*takeover
	for _, t := range window.blocks {
		if !t.called && !t.resolved {
			late = append(late, t)
		}
	}
	r.mu.Unlock()
	for _, t := range late {
		r.cfg.Runs.Abandon(ctx, t.expected)
		if err := current.ctl.closeBlock(ctx, current.id, t.expected.BlockID); err != nil {
			slog.Warn("close a restored block that did not call in", "block", t.expected.BlockID, "error", err)
		}
	}
	if len(late) > 0 {
		select {
		case <-time.After(abandonWait):
		case <-ctx.Done():
		}
	}
	r.mu.Lock()
	for _, t := range late {
		t.resolved = true
	}
	r.windowMovedLocked()
	r.mu.Unlock()
}

// claimTakeover finds the expected block whose program is shell, and marks it
// called. A call made before the list is in waits for it.
func (r *Runtime) claimTakeover(ctx context.Context, execID string, shell int) (*takeoverWindow, *takeover, error) {
	for {
		r.mu.Lock()
		window, moved, held := r.window, r.moved, r.held
		if window != nil {
			defer r.mu.Unlock()
			for _, t := range window.blocks {
				if t.expected.PID != shell || t.expected.ExecID != execID {
					continue
				}
				if t.called || t.resolved || window.shut {
					return nil, nil, fmt.Errorf("the restored shell of exec %s is no longer awaited", execID)
				}
				t.called = true
				r.windowMovedLocked()
				return window, t, nil
			}
			return nil, nil, fmt.Errorf("no restore of exec %s is waiting for this shell", execID)
		}
		r.mu.Unlock()
		if held == nil {
			return nil, nil, errors.New("nothing is being restored")
		}
		select {
		case <-moved:
		case <-held:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// handleTakeover answers a restored shell's hook, and sees its takeover to
// its end.
func (r *Runtime) handleTakeover(ctx context.Context, conn net.Conn, hello LaunchHello) {
	refuse := func(err error) {
		slog.Warn("refuse a restored shell", "execID", hello.ExecID, "error", err)
		_ = WriteLine(conn, TakeoverAnswer{Error: err.Error()})
	}
	helper, shell, err := r.hookCaller(conn)
	if err != nil {
		refuse(err)
		return
	}
	wait, cancel := context.WithTimeout(ctx, listWait)
	defer cancel()
	window, t, err := r.claimTakeover(wait, hello.ExecID, shell)
	if err != nil {
		refuse(err)
		return
	}
	resolve := func() {
		r.mu.Lock()
		t.resolved = true
		r.windowMovedLocked()
		r.mu.Unlock()
	}
	fail := func() {
		if err := r.cfg.Runs.Confirm(ctx, t.expected, false); err != nil {
			slog.Warn("record a failed takeover", "execID", hello.ExecID, "error", err)
		}
		if err := window.session.ctl.closeBlock(ctx, window.session.id, t.expected.BlockID); err != nil {
			slog.Warn("close a failed takeover's block", "block", t.expected.BlockID, "error", err)
		}
		resolve()
	}
	// Rex is asked again: the shell calling is the block's program now.
	child, err := window.session.ctl.childPID(ctx, window.session.id, t.expected.BlockID)
	if err == nil && child != shell {
		err = fmt.Errorf("pid %d is not the program of block %s", shell, t.expected.BlockID)
	}
	if err == nil && !r.cfg.InRexGroup(shell) {
		err = fmt.Errorf("pid %d is not rex-server's", shell)
	}
	var answer TakeoverAnswer
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(confirmWait))
		answer, err = r.cfg.Runs.Takeover(ctx, t.expected, TakeoverRef{RexSocket: r.cfg.Socket, RexSession: window.session.id, HelperPID: helper})
	}
	if errors.Is(err, ErrNotRestorable) {
		refuse(err)
		if err := window.session.ctl.closeBlock(ctx, window.session.id, t.expected.BlockID); err != nil {
			slog.Warn("close the block of a run not restored", "block", t.expected.BlockID, "error", err)
		}
		resolve()
		return
	}
	if err != nil {
		refuse(err)
		fail()
		return
	}
	if err := WriteLine(conn, answer); err != nil {
		fail()
		return
	}
	select {
	case c := <-t.confirm:
		if !c.ok {
			fail()
			c.ack <- errors.New("the shell's preparation failed")
			return
		}
		err := r.cfg.Runs.Confirm(ctx, t.expected, true)
		if err != nil {
			fail()
		} else {
			resolve()
		}
		c.ack <- err
	case <-time.After(confirmWait):
		slog.Warn("a restored shell did not confirm", "execID", hello.ExecID)
		fail()
	case <-ctx.Done():
	}
}

// handleConfirm passes a shell's confirmation to its takeover, and answers
// with what became of it.
func (r *Runtime) handleConfirm(ctx context.Context, conn net.Conn, hello LaunchHello) {
	answer := func(err error) {
		ack := Ack{}
		if err != nil {
			ack.Error = err.Error()
		}
		_ = WriteLine(conn, ack)
	}
	_, shell, err := r.hookCaller(conn)
	if err != nil {
		answer(err)
		return
	}
	var found *takeover
	r.mu.Lock()
	if r.window != nil {
		for _, t := range r.window.blocks {
			if t.expected.PID == shell && t.expected.ExecID == hello.ExecID && t.called && !t.resolved {
				found = t
			}
		}
	}
	r.mu.Unlock()
	if found == nil {
		answer(errors.New("no takeover of this shell is waiting"))
		return
	}
	c := confirmation{ok: hello.OK, ack: make(chan error, 1)}
	select {
	case found.confirm <- c:
	default:
		answer(errors.New("the shell has confirmed already"))
		return
	}
	select {
	case err := <-c.ack:
		answer(err)
	case <-time.After(confirmWait):
		answer(errors.New("the takeover was not recorded in time"))
	case <-ctx.Done():
	}
}

// hookCaller is a hook's helper process and the shell that is its parent,
// from the kernel and /proc alone.
func (r *Runtime) hookCaller(conn net.Conn) (helper, shell int, err error) {
	helper, err = peerPID(conn)
	if err != nil {
		return 0, 0, fmt.Errorf("identify the caller: %w", err)
	}
	shell = parentPID(helper)
	if shell <= 1 {
		return 0, 0, fmt.Errorf("the caller %d has no parent", helper)
	}
	return helper, shell, nil
}

// handleStarted records a runner's report that it started its harness, taken
// only from a process in the run's scope.
func (r *Runtime) handleStarted(ctx context.Context, conn net.Conn, hello LaunchHello) {
	ack := Ack{}
	pid, err := peerPID(conn)
	if err == nil {
		unit := r.cfg.Runs.RunUnit(hello.ExecID)
		if unit == "" || !r.cfg.InUnit(pid, unit) {
			err = fmt.Errorf("pid %d is not in exec %s's run", pid, hello.ExecID)
		} else {
			err = r.cfg.Runs.HarnessStarted(ctx, hello.ExecID)
		}
	}
	if err != nil {
		slog.Warn("record a started harness", "execID", hello.ExecID, "error", err)
		ack.Error = err.Error()
	}
	_ = WriteLine(conn, ack)
}
