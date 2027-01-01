package execs

import (
	"context"
	"net/http"
	"os"
	"strconv"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// A terminal read, typed into, and waited on through its shim, without an
// attach (ADR 0137). Each asks the shim that holds the terminal: it alone has
// the emulator, the PTY, and the output as it happens.

// Screen reads an exec's terminal screen as text.
func (m *Manager) Screen(ctx context.Context, id string, scrollback int) (shimruntime.ScreenText, error) {
	if exec, ok := m.Get(ctx, id); ok && exec.onRex() {
		if exec.Status.Ended() {
			return m.rexEndedScreen(ctx, exec, scrollback)
		}
		ref, err := m.rexTerminal(exec)
		if err != nil {
			return shimruntime.ScreenText{}, err
		}
		screen, err := m.rex.Screen(ctx, ref, scrollback)
		return screen, rexTerminalError(err)
	}
	socket, err := m.liveSocket(ctx, id)
	if err != nil {
		return shimruntime.ScreenText{}, err
	}
	return shimproxy.CallJSON[shimruntime.ScreenText](ctx, socket, http.MethodGet, "/screen?scrollback="+strconv.Itoa(max(scrollback, 0)), nil)
}

// Input writes caller's input parts to an exec's terminal. Each call that was
// delivered is one event in the exec's trail, which has no other sign of who
// typed: nobody is attached (ADR 26-12-21-903 §4).
func (m *Manager) Input(ctx context.Context, caller execcaller.Caller, id string, parts []shimruntime.InputPart) error {
	exec, ok := m.Get(ctx, id)
	if ok && exec.onRex() {
		ref, err := m.rexTerminal(exec)
		if err != nil {
			return err
		}
		sent, err := m.rex.Input(ctx, ref, parts)
		if err != nil {
			return rexTerminalError(err)
		}
		m.recordInput(ctx, id, sent)
		m.recordInputEvent(ctx, caller, exec)
		return nil
	}
	socket, err := m.liveSocket(ctx, id)
	if err != nil {
		return err
	}
	if _, err := shimproxy.CallJSON[struct{}](ctx, socket, http.MethodPost, "/input", ShimInput{Input: parts}); err != nil {
		return err
	}
	m.recordInputEvent(ctx, caller, exec)
	return nil
}

// AwaitTerminal waits in an exec's shim for its terminal to go quiet or its
// process to exit, bounded by the wait's timeout.
func (m *Manager) AwaitTerminal(ctx context.Context, id string, wait ShimWait) (ShimWaitResult, error) {
	if exec, ok := m.Get(ctx, id); ok && exec.onRex() {
		return m.awaitRex(ctx, exec, wait)
	}
	socket, err := m.liveSocket(ctx, id)
	if err != nil {
		return ShimWaitResult{}, err
	}
	return shimproxy.CallJSON[ShimWaitResult](ctx, socket, http.MethodPost, "/wait", wait)
}

// liveSocket is the shim socket of an exec that still has one. With none, the
// exec's status says why, since a caller ends a wait on one answer and asks
// again on the others: an exec that exited or failed has no terminal left to
// read or type into (ErrSessionGone); one lost with its boot or unit may be
// revived (ErrExecLost); one that has not ended is not up yet, being created
// or relaunched before its shim binds the socket (ErrNotUp).
func (m *Manager) liveSocket(ctx context.Context, id string) (string, error) {
	exec, ok := m.Get(ctx, id)
	if !ok {
		return "", ErrNotFound
	}
	if _, err := os.Stat(exec.SocketPath); err != nil {
		switch {
		case exec.Status == StatusLost:
			return "", ErrExecLost
		case relaunchPending(exec):
			return "", ErrNotUp
		case exec.Status.Ended():
			return "", ErrSessionGone
		}
		return "", ErrNotUp
	}
	return exec.SocketPath, nil
}
