package execs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// The manager's side of a restore (ADR 26-12-12-338 §3): which restored
// blocks are a run's to take back, the new generation a shell taken back is,
// and what rex holds of each run's resume. It is rexexec.Runs.

// Restorer is what the terminal layer says of a restore.
type Restorer interface {
	// Restores reports whether an exec is a harness terminal whose restored
	// shell is taken back: one revive would relaunch, and, for a primary rex
	// would resume from a report, one with no gate to pass first.
	Restores(exec Exec, resumed bool) bool
	// Resume is what a restored shell of exec is given: what revive would
	// give it, and the preparation its harness declares.
	Resume(ctx context.Context, exec Exec) (RestoredShell, error)
	// Failed revives a terminal whose takeover failed.
	Failed(ctx context.Context, execID string)
	// Released relaunches what a hold left to relaunch.
	Released(ctx context.Context)
}

// RestoredShell is what a restored shell is given.
type RestoredShell struct {
	Env     map[string]string
	User    *User
	Prepare []string
	// Runner is whether rex resumes the harness by running its runner again,
	// rather than a command the harness reported.
	Runner bool
}

// SetRestorer gives the manager the terminal layer's side of a restore, which
// is made after the manager.
func (m *Manager) SetRestorer(restorer Restorer) {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	m.restorer = restorer
}

func (m *Manager) restoring() Restorer {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	return m.restorer
}

// keeperPrefix names a run's keeper after its unit.
const keeperPrefix = "discobox-keeper-"

// keeperUnit is the service a rex run's keeper runs as.
func keeperUnit(unit string) string {
	return keeperPrefix + strings.TrimPrefix(unitBaseName(unit), "discobox-exec-") + unitType
}

// observedUnit is the unit whose state says whether a run still stands: a
// kept run's keeper, which records the exit after the run's scope has
// emptied.
func observedUnit(exec Exec) string {
	if exec.onRex() && exec.Kept && exec.Unit != "" {
		return keeperUnit(exec.Unit)
	}
	return unitName(exec)
}

// stopRun stops a run's unit and, for a kept run, its keeper.
func (m *Manager) stopRun(ctx context.Context, exec Exec) error {
	if err := m.units.Stop(ctx, unitName(exec)); err != nil {
		return err
	}
	if exec.onRex() && exec.Kept && exec.Unit != "" {
		return m.units.Stop(ctx, keeperUnit(exec.Unit))
	}
	return nil
}

// KeepRun starts a run's keeper (rexexec.Config.Keep): its spec in a file
// only root can read, beside the run's record.
func (m *Manager) KeepRun(ctx context.Context, spec rexexec.KeeperSpec) error {
	data, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	path := spec.RuntimePath + ".keeper"
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write the keeper spec: %w", err)
	}
	exe, err := m.agentPath()
	if err != nil {
		return err
	}
	return m.units.Keep(ctx, KeepRequest{ID: spec.ExecID, Unit: keeperUnit(spec.Unit), Command: []string{exe, KeeperCommand, path}})
}

// KeeperCommand is the subcommand of the agent binary a keeper's unit runs.
const KeeperCommand = "rex-keeper"

// saveRexRun records a run as it starts.
func (m *Manager) saveRexRun(ctx context.Context, exec Exec, outcome, record string) error {
	if m.rexStore == nil {
		return nil
	}
	m.recordsMu.Lock()
	instance, restores := m.rexInstance, m.rexRestores
	m.recordsMu.Unlock()
	run := RexRun{
		ExecID: exec.ID, Unit: unitBaseName(exec.Unit), BlockID: exec.BlockID,
		Instance: instance, Restores: restores, Outcome: outcome, Record: record,
		HadRunner: exec.HarnessRunner,
	}
	if ids, err := launchIdentity(exec.User); err == nil {
		run.UID, run.GID, run.Groups = ids.uid, ids.gid, ids.groups
	}
	return m.rexStore.SaveRexRun(ctx, run)
}

func (m *Manager) endRexRun(ctx context.Context, exec Exec, outcome string) {
	if m.rexStore == nil || !exec.onRex() {
		return
	}
	if err := m.rexStore.RecordRexEnd(ctx, exec.ID, unitBaseName(exec.Unit), outcome); err != nil {
		slog.Warn("record a rex run's end", "execID", exec.ID, "error", err)
	}
}

func (m *Manager) rexRunsByBlock(ctx context.Context, block string) (RexRun, bool) {
	if m.rexStore == nil || block == "" {
		return RexRun{}, false
	}
	runs, err := m.rexStore.ListRexRuns(ctx)
	if err != nil {
		slog.Warn("list rex runs", "error", err)
		return RexRun{}, false
	}
	for _, run := range runs {
		if run.BlockID == block {
			return run, true
		}
	}
	return RexRun{}, false
}

// latestExec is an exec as it stands, from its runtime record or, past a
// reboot, its durable one.
func (m *Manager) latestExec(ctx context.Context, id string) (Exec, bool) {
	if exec, ok := m.readRuntime(id); ok {
		return exec, true
	}
	record, ok := m.loadRecords(ctx)[id]
	if !ok {
		return Exec{}, false
	}
	return m.withRuntimePaths(record), true
}

// RanThisBoot reports whether dir, the runtime records a box's start clears,
// holds any: the box has been running execs since it started.
func RanThisBoot(dir string) bool {
	matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return false
	}
	return slices.ContainsFunc(matches, func(match string) bool {
		exec, err := readRuntime(match)
		return err == nil && exec.ID != ""
	})
}

// restoreMayBring reports whether a restore may still bring a run back: it
// had not ended, on a rex that restores, and the instance it ran in has not
// answered since.
func (m *Manager) restoreMayBring(run RexRun) bool {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	return run.Restores && run.Outcome == RexRunning && run.Instance != m.rexInstance
}

// Claimed reports whether a rex block belongs to an exec's run: one that
// does not is closed.
func (m *Manager) Claimed(block string) bool {
	ctx := context.Background()
	for _, exec := range m.runtimeExecs() {
		if exec.onRex() && exec.BlockID == block {
			// An ended run's block lingers as long as retirement leaves it.
			return !exec.Status.Ended() || (exec.ExitedAt != nil && time.Since(*exec.ExitedAt) < retireLinger && exec.Status != StatusLost) || m.mayBring(ctx, block)
		}
	}
	return m.mayBring(ctx, block)
}

func (m *Manager) mayBring(ctx context.Context, block string) bool {
	run, ok := m.rexRunsByBlock(ctx, block)
	return ok && (m.restoreMayBring(run) || (run.Outcome == RexTakeover && m.restores(run.Instance)))
}

// restores reports whether instance is the one new runs are in.
func (m *Manager) restores(instance string) bool {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	return instance == m.rexInstance
}

// Instance records the rex instance new runs are in.
func (m *Manager) Instance(instance string, restores bool) {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	m.rexInstance, m.rexRestores = instance, restores
}

// Expect records as lost the runs of earlier instances, and returns the
// listed blocks whose shells are to be taken back, their earlier runs retired
// all but the block.
func (m *Manager) Expect(ctx context.Context, instance string, plan rexexec.Plan, blocks []rexexec.RestoreBlock) []rexexec.Expected {
	if m.rexStore == nil {
		return nil
	}
	runs, err := m.rexStore.ListRexRuns(ctx)
	if err != nil {
		slog.Error("list rex runs; nothing is restored", "error", err)
		return nil
	}
	listed := make(map[string]rexexec.RestoreBlock, len(blocks))
	for _, block := range blocks {
		listed[block.ID] = block
	}
	restorer := m.restoring()
	var expected []rexexec.Expected
	for _, run := range runs {
		// A takeover never confirmed is a failed one.
		if run.Outcome == RexTakeover {
			m.failTakeover(ctx, run.ExecID, run.BlockID, "the sandbox agent restarted before the restored shell was taken back")
			continue
		}
		if run.Outcome != RexRunning || run.Instance == instance {
			continue
		}
		exec, ok := m.latestExec(ctx, run.ExecID)
		if !ok || !exec.onRex() || unitBaseName(exec.Unit) != run.Unit {
			m.endRexRun(ctx, Exec{ID: run.ExecID, Unit: run.Unit, Runtime: RuntimeRex}, RexGone)
			continue
		}
		exec = m.recordLost(ctx, exec)
		block, inList := listed[run.BlockID]
		if exec.Status != StatusLost || !inList || block.PID <= 0 || !plan.Restore || !run.Restores ||
			!plan.SameUser(run.UID, run.GID, run.Groups) || run.Record == RexRecordNone || (run.HadRunner && !run.RunnerStarted) ||
			restorer == nil || !restorer.Restores(exec, run.Record == RexRecordTrusted) {
			m.endRexRun(ctx, exec, RexGone)
			continue
		}
		// Nothing about the old run may touch the block from here.
		if err := m.stopRun(ctx, exec); err != nil {
			slog.Warn("stop a restored run's old units", "execID", exec.ID, "error", err)
		}
		m.rex.CloseBlock(unitName(exec), "", 0)
		m.forgetRexRun(exec)
		expected = append(expected, rexexec.Expected{ExecID: exec.ID, BlockID: run.BlockID, PID: block.PID})
	}
	return expected
}

// recordLost records as lost a run that did not end before its rex went
// away.
func (m *Manager) recordLost(ctx context.Context, exec Exec) Exec {
	record := m.lockRecord(exec.ID)
	defer record.Unlock()
	if current, ok := m.readRuntime(exec.ID); ok {
		exec = m.withRuntimePaths(current)
	}
	if record.deleted || exec.Status.Ended() {
		return exec
	}
	now := time.Now().UTC()
	exec.Status, exec.Error, exec.ExitedAt, exec.PID = StatusLost, "its rex-server went away", &now, 0
	if err := writeRuntime(exec.RuntimePath, exec); err != nil {
		slog.Warn("record a lost run", "execID", exec.ID, "error", err)
	}
	_ = m.observe(ctx, exec)
	return exec
}

// Takeover adopts a restored shell into a new generation of its exec, starts
// its keeper, and returns what the shell is given.
func (m *Manager) Takeover(ctx context.Context, expected rexexec.Expected, ref rexexec.TakeoverRef) (rexexec.TakeoverAnswer, error) {
	restorer := m.restoring()
	exec, ok := m.latestExec(ctx, expected.ExecID)
	if !ok || restorer == nil || !exec.Status.Ended() || exec.Stopped {
		return rexexec.TakeoverAnswer{}, fmt.Errorf("exec %s: %w", expected.ExecID, rexexec.ErrNotRestorable)
	}
	var previous string
	if run, ok := m.rexRunsByBlock(ctx, expected.BlockID); ok {
		previous = run.Record
	}
	given, err := restorer.Resume(ctx, exec)
	if err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	if err := m.awaitRawSecrets(ctx); err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	// As a relaunch resolves it: none named is the box's own user, and the
	// next restore compares who this run started as.
	user, err := m.ResolveUser(CreateRequest{User: given.User})
	if err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	env := m.Environment(given.Env, user)

	current := m.nextRun(exec, env, user, RuntimeRex)
	current.BlockID = expected.BlockID
	current.StartupCommand = nil
	// What rex resumes there is the runner again, or what the harness itself
	// reported; a shell whose program quit runs neither.
	current.HarnessRunner = given.Runner && previous == RexRecordTrusted
	record := m.lockRecord(current.ID)
	latest, ok := m.readRuntime(current.ID)
	// Stopped or relaunched since it was read, above all while its secrets
	// were waited for.
	if record.deleted || (ok && (latest.Unit != exec.Unit || latest.Stopped)) {
		record.Unlock()
		return rexexec.TakeoverAnswer{}, fmt.Errorf("exec %s moved on while its shell was being taken back: %w", expected.ExecID, rexexec.ErrNotRestorable)
	}
	err = writeRuntime(current.RuntimePath, current)
	if err == nil {
		_ = m.observe(ctx, current)
	}
	record.Unlock()
	if err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	// A shell whose program quit stays quit until something in it reports.
	kept := RexRecordNone
	if previous == RexRecordCleared {
		kept = RexRecordCleared
	}
	if err := m.saveRexRun(ctx, current, RexTakeover, kept); err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	_ = m.recordEvent(ctx, current, restoreCaller, "exec.restored", "restored by rex", map[string]any{"unit": current.Unit, "block": current.BlockID})
	if err := m.units.Adopt(ctx, AdoptRequest{ID: current.ID, Unit: unitBaseName(current.Unit), PID: expected.PID, With: []int{ref.HelperPID}}); err != nil {
		return rexexec.TakeoverAnswer{}, fmt.Errorf("adopt the restored shell: %w", err)
	}
	if err := m.KeepRun(ctx, rexexec.KeeperSpec{
		ExecID: current.ID, Unit: unitName(current), PID: expected.PID,
		RuntimePath: current.RuntimePath, DatabasePath: m.databasePath, SocketPath: current.SocketPath, LogPath: m.launchLogPath(current),
		RexSocket: ref.RexSocket, RexSession: ref.RexSession, RexBlock: expected.BlockID,
		Takeover: true,
	}); err != nil {
		return rexexec.TakeoverAnswer{}, fmt.Errorf("start the restored shell's keeper: %w", err)
	}
	shellEnv, err := m.runEnv(current)
	if err != nil {
		return rexexec.TakeoverAnswer{}, err
	}
	return rexexec.TakeoverAnswer{Env: shellEnv, Prepare: given.Prepare}, nil
}

// Confirm records a restored shell taken back as started, or, not ok, as a
// failed start that revive takes over.
func (m *Manager) Confirm(ctx context.Context, expected rexexec.Expected, ok bool) error {
	if !ok {
		m.failTakeover(ctx, expected.ExecID, expected.BlockID, "the restored shell could not be prepared")
		return nil
	}
	record := m.lockRecord(expected.ExecID)
	current, found := m.readRuntime(expected.ExecID)
	if record.deleted || !found || current.Status != StatusStarting || current.BlockID != expected.BlockID {
		record.Unlock()
		return errors.New("the run is no longer starting")
	}
	now := time.Now().UTC()
	identity, _ := processIdentity(expected.PID)
	current.Status, current.PID, current.ProcessIdentity, current.StartedAt = StatusRunning, int64(expected.PID), identity, &now
	err := writeRuntime(current.RuntimePath, current)
	if err == nil {
		_ = m.observe(ctx, current)
	}
	record.Unlock()
	if err != nil {
		return err
	}
	if m.rexStore != nil {
		if err := m.rexStore.RecordRexEnd(ctx, current.ID, unitBaseName(current.Unit), RexRunning); err != nil {
			return err
		}
	}
	_ = m.recordEvent(ctx, current, restoreCaller, "exec.started", "started", map[string]any{"unit": current.Unit, "pid": current.PID, "block": current.BlockID})
	return nil
}

// failTakeover records a takeover that failed, which is never the harness
// exiting, and leaves the terminal to revive. A run that has moved to another
// block is left as it is, and one stopped since keeps its record and is not
// revived: only what the takeover started goes.
func (m *Manager) failTakeover(ctx context.Context, execID, block, reason string) {
	record := m.lockRecord(execID)
	current, ok := m.latestExec(ctx, execID)
	if record.deleted || !ok || (current.BlockID != "" && current.BlockID != block) {
		record.Unlock()
		return
	}
	if current.Stopped {
		record.Unlock()
		if err := m.stopRun(context.WithoutCancel(ctx), current); err != nil {
			slog.Warn("stop a stopped run's takeover", "execID", execID, "error", err)
		}
		m.rex.CloseBlock(unitName(current), block, 0)
		return
	}
	now := time.Now().UTC()
	current.Status, current.Error, current.ExitedAt, current.ExitCode = StatusFailed, reason, &now, nil
	// A failed start, even when Confirm had recorded it running: a failed run
	// that had started reads as the primary exiting, and powers the box off.
	current.StartedAt, current.PID, current.ProcessIdentity = nil, 0, ""
	if err := writeRuntime(current.RuntimePath, current); err == nil {
		_ = m.observe(ctx, current)
	}
	record.Unlock()
	m.endRexRun(ctx, current, RexGone)
	_ = m.recordEvent(ctx, current, restoreCaller, "exec.start.failed", "start failed ("+reason+")", map[string]any{"error": reason})
	// Its own unit's, and its block: the launcher path opens another.
	if err := m.stopRun(context.WithoutCancel(ctx), current); err != nil {
		slog.Warn("stop a failed takeover", "execID", execID, "error", err)
	}
	m.rex.CloseBlock(unitName(current), current.BlockID, 0)
	if restorer := m.restoring(); restorer != nil {
		go restorer.Failed(context.WithoutCancel(ctx), execID)
	}
}

// TakeoverFailed revives the terminal of a restored shell that exited as a
// failed takeover after it was confirmed, which only its keeper saw. A run
// already replaced is left as it is: a watch that reads the end again after
// an agent restart finds its exec on a newer run.
func (m *Manager) TakeoverFailed(ctx context.Context, block string) {
	run, ok := m.rexRunsByBlock(ctx, block)
	// One the agent failed itself (a shell that reported its preparation
	// failed) is over already.
	if !ok || run.Outcome == RexGone {
		return
	}
	exec, ok := m.latestExec(ctx, run.ExecID)
	if !ok || unitBaseName(exec.Unit) != run.Unit || exec.Stopped {
		return
	}
	m.failTakeover(ctx, run.ExecID, block, "the restored shell was not taken back")
}

// Abandon gives up on a restored block that never called in.
func (m *Manager) Abandon(ctx context.Context, expected rexexec.Expected) {
	if run, ok := m.rexRunsByBlock(ctx, expected.BlockID); ok {
		m.endRexRun(ctx, Exec{ID: run.ExecID, Unit: run.Unit, Runtime: RuntimeRex}, RexGone)
	}
}

// RunUnit is the scope of an exec's current run.
func (m *Manager) RunUnit(execID string) string {
	exec, ok := m.readRuntime(execID)
	if !ok || !exec.onRex() || exec.Status.Ended() {
		return ""
	}
	return unitName(exec)
}

// HarnessStarted records that a run's runner started its harness.
func (m *Manager) HarnessStarted(ctx context.Context, execID string) error {
	exec, ok := m.readRuntime(execID)
	if !ok || m.rexStore == nil {
		return ErrNotFound
	}
	return m.rexStore.SetRexRunnerStarted(ctx, execID, unitBaseName(exec.Unit))
}

// ResumeRecords records what rex holds for a block's resume.
func (m *Manager) ResumeRecords(ctx context.Context, block string, trusted bool) {
	run, ok := m.rexRunsByBlock(ctx, block)
	if !ok || !m.restores(run.Instance) {
		return
	}
	record := run.Record
	switch {
	case trusted:
		record = RexRecordTrusted
	case run.Record == RexRecordTrusted:
		record = RexRecordCleared
	}
	if record == run.Record {
		return
	}
	if err := m.rexStore.SetRexRecord(ctx, run.ExecID, run.Unit, record); err != nil {
		slog.Warn("record what rex holds for a run", "execID", run.ExecID, "error", err)
	}
}

// restoreCaller is who a restore's events in an exec's trail are the agent's
// own: nobody asked for them.
var restoreCaller = execcaller.Agent("rex restore")

// Released hands the end of a hold to the terminal layer.
func (m *Manager) Released(ctx context.Context) {
	if restorer := m.restoring(); restorer != nil {
		restorer.Released(ctx)
	}
}
