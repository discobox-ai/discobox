package execs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// An exec is starting from the write of its record until its command runs, and
// only the agent that wrote the record, or has since been asked to start it, is
// working on that launch. An agent replaced in between leaves a record nothing
// finishes by itself. The agent remembers the runs it has claimed, and any
// other starting record is one an earlier agent left.

// claimLaunch records that this agent is working on exec's run, and reports
// whether that is new. A run is claimed before its starting record is written,
// so an observation never reads a run of this agent's as one left behind.
func (m *Manager) claimLaunch(exec Exec) bool {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	unit := unitBaseName(exec.Unit)
	claimed := m.launched[unit]
	m.launched[unit] = true
	return !claimed
}

// unclaimLaunch gives back a claim nothing came of.
func (m *Manager) unclaimLaunch(exec Exec) {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	delete(m.launched, unitBaseName(exec.Unit))
}

// LeftStarting reports whether an earlier agent left exec starting: its command
// never ran and this agent has not claimed it. A record with a block is a
// restored shell being taken back, which the restore finishes or fails.
func (m *Manager) LeftStarting(exec Exec) bool {
	if exec.Status != StatusStarting || exec.StartedAt != nil || exec.BlockID != "" {
		return false
	}
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	return !m.launched[unitBaseName(exec.Unit)]
}

// leftError is what is recorded of a launch ended because the agent that was
// making it was replaced.
const leftError = "the sandbox agent was replaced before this exec started"

// EndedLeft reports whether exec is a run an earlier agent left, recorded as
// failed for that.
func EndedLeft(exec Exec) bool {
	return exec.NeverRan() && exec.Error == leftError
}

// MetadataPrimary is the metadata key that marks the primary terminal.
const MetadataPrimary = "primary"

// relaunchPending reports whether exec is a primary terminal ended as left that
// is still to be relaunched under its id. It has not run, so a terminal call to
// it is early (ErrNotUp) and not a call to a program that ended.
func relaunchPending(exec Exec) bool {
	return EndedLeft(exec) && !exec.Stopped && exec.Metadata[MetadataPrimary] == "true"
}

// EndLeftLaunch ends a run an earlier agent left starting: it stops what that
// agent started for it and records it failed without having run, so it can be
// relaunched. Any other record is returned as it is.
func (m *Manager) EndLeftLaunch(ctx context.Context, id string) (Exec, error) {
	// Get asks the shim first: one that was told to start says it is running.
	exec, ok := m.Get(ctx, id)
	if !ok {
		return Exec{}, ErrNotFound
	}
	// Claimed here, so a run a start has already taken up is not ended.
	if !m.LeftStarting(exec) || !m.claimLaunch(exec) {
		return exec, nil
	}
	if err := m.stopRun(ctx, exec); err != nil {
		m.unclaimLaunch(exec)
		return Exec{}, fmt.Errorf("stop what an earlier agent started for exec %s: %w", id, err)
	}
	record := m.lockRecord(id)
	current, ok := m.readRuntime(id)
	if record.deleted || !ok {
		record.Unlock()
		return Exec{}, ErrNotFound
	}
	// The stopped shim may have recorded its own end. That end is replaced
	// too: the command still never ran.
	if current.Unit != exec.Unit || current.StartedAt != nil || current.Stopped {
		record.Unlock()
		return cloneExec(current), nil
	}
	_ = os.Remove(current.SocketPath)
	exitedAt := time.Now().UTC()
	current.Status, current.Error, current.ExitedAt = StatusFailed, leftError, &exitedAt
	current.ExitCode, current.PID = nil, 0
	err := writeRuntime(current.RuntimePath, current)
	if err == nil {
		_ = m.observe(ctx, current)
	}
	record.Unlock()
	if err != nil {
		m.unclaimLaunch(exec)
		return Exec{}, err
	}
	slog.WarnContext(ctx, "ended an exec launch an earlier agent left", "exec", current.ID, "unit", current.Unit)
	_ = m.recordEvent(ctx, current, noCaller, "exec.start.failed", "start failed ("+current.Error+")", map[string]any{"error": current.Error})
	return cloneExec(current), nil
}
