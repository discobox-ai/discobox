package execs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// HistoryRetention is how long what an exec leaves behind is kept: a settled
// exec's record and state from its end, and each event and transcript chunk
// from when it was written. It is a constant rather than sandbox-configurable:
// nothing today needs a policy per sandbox.
const HistoryRetention = 14 * 24 * time.Hour

// pruneInterval is how often a running agent prunes. A box that is off prunes
// as its agent next starts.
const pruneInterval = time.Hour

// RunPruner prunes what is older than HistoryRetention now, and then on an
// interval until ctx ends. keep is Prune's.
func (m *Manager) RunPruner(ctx context.Context, logger *slog.Logger, keep func(Exec) bool) {
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()
	for {
		pruned, err := m.Prune(ctx, time.Now().Add(-HistoryRetention), keep)
		if err != nil && ctx.Err() == nil {
			logger.Warn("prune old execs", "error", err)
		}
		if pruned > 0 {
			logger.Info("pruned old execs", "count", pruned)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Prune removes every exec that ended before the cutoff, with its record,
// observed state and runtime files, and returns how many it removed. An exec
// keep reports true for stays whatever its age: one a layer above can still
// run again under its id, which this package cannot tell.
//
// Events and transcript chunks go by their own age, whichever exec they are
// of. A kept or running exec goes on adding to both, and a deleted exec's
// events outlive its record, so going by the exec would leave both to grow.
//
// One exec that cannot be pruned does not hold up the rest; the next prune
// tries it again.
func (m *Manager) Prune(ctx context.Context, before time.Time, keep func(Exec) bool) (int, error) {
	var errs []error
	pruned := 0
	if m.audit != nil {
		records, err := m.audit.LoadExecRecords(ctx)
		if err != nil {
			return 0, err
		}
		for _, record := range records {
			if ctx.Err() != nil {
				return pruned, ctx.Err()
			}
			if !endedBefore(record, before) || keep(record) {
				continue
			}
			ok, err := m.pruneExec(ctx, record, before)
			if err != nil {
				errs = append(errs, fmt.Errorf("prune exec %s: %w", record.ID, err))
			}
			if ok {
				pruned++
			}
		}
		if err := m.audit.DeleteExecEventsBefore(ctx, before); err != nil {
			errs = append(errs, fmt.Errorf("prune exec events: %w", err))
		}
	}
	if m.logs != nil {
		if err := m.logs.DeleteExecLogsBefore(ctx, before); err != nil {
			errs = append(errs, fmt.Errorf("prune exec transcripts: %w", err))
		}
	}
	return pruned, errors.Join(errs...)
}

// pruneExec removes one exec, if it still ended before the cutoff, and
// reports whether it did.
func (m *Manager) pruneExec(ctx context.Context, durable Exec, before time.Time) (bool, error) {
	id := durable.ID
	// Only an exec with a runtime file has another process writing it, so one a
	// reboot left only a record of is locked without costing a lock file.
	lock := m.lockExec
	if exec, ok := m.readRuntime(id); ok {
		lock = m.lockRecord
		// The run is of this boot, so its unit may still be up: a shim stays
		// for the clients still attached to it, and a kept rex run has its
		// keeper. Released as Delete releases it, before the lock, which is
		// never held across a systemd or rex call. The exec cannot have moved
		// on by the time the lock is held: only the execs keep names, which
		// the caller never passes here, are run again.
		if !endedBefore(withRecordedEnd(exec, durable), before) {
			return false, nil
		}
		if err := m.release(ctx, exec); err != nil {
			return false, err
		}
	}
	record := lock(id)
	defer record.Unlock()
	if record.deleted {
		return false, nil
	}
	exec, ok := m.readRuntime(id)
	if !ok {
		stored, found, err := m.audit.LoadExecRecord(ctx, id)
		if err != nil || !found {
			return false, err
		}
		exec = m.withRuntimePaths(stored)
	}
	if !endedBefore(withRecordedEnd(exec, durable), before) {
		return false, nil
	}
	// A run of an earlier boot has no unit or block left, but restore still
	// lists its rex run. One of this boot had it deleted by release.
	if err := m.deleteRexRun(ctx, exec); err != nil {
		return false, err
	}
	if err := m.discard(ctx, record, exec); err != nil {
		return false, err
	}
	return true, nil
}

// discard removes an exec's durable record and then its files, and marks it
// deleted, so that no write in flight brings it back. The caller holds record.
// The durable record goes first because its removal is the one that can fail
// and must be reported, and a failure must leave the exec whole.
func (m *Manager) discard(ctx context.Context, record *recordLock, exec Exec) error {
	if m.audit != nil {
		if err := m.audit.DeleteExecRecord(ctx, exec.ID); err != nil {
			return err
		}
	}
	record.deleted = true
	_ = os.Remove(exec.RuntimePath)
	_ = os.Remove(m.rexRunPath(exec.ID))
	_ = os.Remove(exec.SocketPath)
	return nil
}

// endedBefore reports whether an exec's run is over and ended before t. It
// goes by the end, not the start: a long run that just ended is recent. A run
// with no recorded end is not aged at all, because its start says nothing of
// how long ago it ended.
func endedBefore(exec Exec, t time.Time) bool {
	return settled(exec) && exec.ExitedAt != nil && exec.ExitedAt.Before(t)
}

// withRecordedEnd gives an ended exec, read from a runtime file that does not
// say when it ended, the end its durable record has. An earlier agent wrote
// such files, and they outlive an agent upgrade within the boot.
func withRecordedEnd(exec, record Exec) Exec {
	if settled(exec) && exec.ExitedAt == nil && exec.Unit == record.Unit {
		exec.ExitedAt = record.ExitedAt
	}
	return exec
}
