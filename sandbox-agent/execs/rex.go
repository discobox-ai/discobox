package execs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/procio"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// Runtime is what runs an exec's run: the exec-shim, or a block of the box's
// rex-server (ADR 26-12-08-817 §12). A run never moves; the next run of the
// same exec is placed afresh.
type Runtime string

const (
	// RuntimeShim is a run under exec-shim, in a transient service. A record
	// that names no runtime is one.
	RuntimeShim Runtime = "shim"
	// RuntimeRex is a run in a rex block, launched by rex-launch into a
	// transient scope.
	RuntimeRex Runtime = "rex"
)

// onRex reports whether an exec's current run is in a rex block.
func (e Exec) onRex() bool { return e.Runtime == RuntimeRex }

// scopeType is the suffix of a rex run's unit, the scope its launcher is
// adopted into.
const scopeType = ".scope"

// RexRuntime is the box's rex-server as the Manager uses it (rexexec.Runtime).
// A Manager without one runs every exec on the shim: a box that did not ask
// for rex, or a platform rex does not run on.
type RexRuntime interface {
	// Accepts reports whether a new terminal run as uid, gid and groups goes
	// to rex. It waits for a hold to be released, and never for the box's rex
	// feature, which the terminal layer's provisioning gate does on its
	// caller's context.
	Accepts(ctx context.Context, uid, gid uint32, groups []uint32) bool
	// AwaitRelease waits for the hold on new terminals while rex restores.
	AwaitRelease(context.Context) error
	Launch(context.Context, rexexec.LaunchRequest) (rexexec.Launched, error)
	Screen(context.Context, rexexec.RunRef, int) (shimruntime.ScreenText, error)
	// EndedScreen reads an ended run's block while it lingers, with Exited
	// set: rexexec.ErrEnded when the agent holds nothing of the run, and
	// rexexec.IsNotFound when the block is already closed.
	EndedScreen(context.Context, rexexec.RunRef, int) (shimruntime.ScreenText, error)
	// Input sends input parts and returns the bytes the program was sent.
	Input(context.Context, rexexec.RunRef, []shimruntime.InputPart) ([]byte, error)
	// Type writes text as it is, as a startup command is typed.
	Type(context.Context, rexexec.RunRef, string) error
	Await(context.Context, rexexec.RunRef, shimruntime.Await) (shimruntime.AwaitResult, *time.Time, error)
	Live(rexexec.RunRef) rexexec.Live
	// What an attach uses (rexattach.go).
	AwaitData(label string) (<-chan rexexec.DataBlock, func())
	OpenData(context.Context, rexexec.RunRef) (*rexexec.RunData, error)
	Done(rexexec.RunRef) <-chan struct{}
	Touch(rexexec.RunRef)
	Write(context.Context, rexexec.RunRef, string) error
	Resize(ctx context.Context, ref rexexec.RunRef, rows, cols uint16) error
	Signal(context.Context, rexexec.RunRef, string) (procio.Delivery, error)
	// CloseBlock forgets a run's live state and closes its block after
	// linger.
	CloseBlock(unit, block string, linger time.Duration)
}

// placeRun says which runtime a new run of an exec goes to (ADR
// 26-12-08-817 §§6, 11): one with a terminal goes to rex once the box's rex
// feature is ready, and its user and groups are rex's (ADR 26-12-12-338 §1).
// One without stays on the shim: rex is for terminals only.
func (m *Manager) placeRun(ctx context.Context, tty bool, user *User) Runtime {
	if !tty || m.rex == nil {
		return RuntimeShim
	}
	ids, err := launchIdentity(user)
	if err != nil || !m.rex.Accepts(ctx, ids.uid, ids.gid, ids.groups) {
		return RuntimeShim
	}
	return RuntimeRex
}

// unitName is the name a unit manager knows a run's unit by: a rex run's is
// a scope, named in full; a shim's is the bare name the runner completes.
func unitName(exec Exec) string {
	if exec.onRex() && exec.Unit != "" {
		return unitBaseName(exec.Unit) + scopeType
	}
	return exec.Unit
}

func rexRef(exec Exec) rexexec.RunRef {
	return rexexec.RunRef{Unit: unitName(exec), Block: exec.BlockID, Socket: exec.SocketPath, PID: exec.PID, Kept: exec.Kept}
}

// launchLogPath is where a run's keeper writes what goes wrong: its
// terminal is the program's. Like the supervisor's shim logs, it is removed
// when empty and kept when not.
func (m *Manager) launchLogPath(exec Exec) string {
	return m.runtimePath(exec.ID) + ".launch.log"
}

// AwaitRestore holds a call that would start or attach a terminal while rex
// restores, so nothing starts one before rex has.
func (m *Manager) AwaitRestore(ctx context.Context, id string) error {
	if m.rex == nil {
		return nil
	}
	if exec, ok := m.readRuntime(id); ok && !exec.TTY {
		return nil
	}
	return m.rex.AwaitRelease(ctx)
}

// startRexOnce is startRex for the first caller to start a run; a second
// caller, which a shim's idempotent /start would have answered with the same
// run, waits for that start and returns what it recorded.
func (m *Manager) startRexOnce(ctx context.Context, caller execcaller.Caller, exec Exec) (Exec, error) {
	m.recordsMu.Lock()
	if done, busy := m.rexStarting[exec.ID]; busy {
		m.recordsMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return Exec{}, ctx.Err()
		}
		current, ok := m.readRuntime(exec.ID)
		if !ok {
			return Exec{}, ErrNotFound
		}
		return cloneExec(current), nil
	}
	done := make(chan struct{})
	m.rexStarting[exec.ID] = done
	m.recordsMu.Unlock()
	defer func() {
		m.recordsMu.Lock()
		delete(m.rexStarting, exec.ID)
		m.recordsMu.Unlock()
		close(done)
	}()
	// Start read the record before it took the slot: a start that finished
	// in between has recorded its run, and launching again would make a
	// second.
	current, ok := m.readRuntime(exec.ID)
	if !ok {
		return Exec{}, ErrNotFound
	}
	if current.Status != StatusStarting {
		return cloneExec(current), nil
	}
	return m.startRex(ctx, caller, current)
}

// startRex launches a prepared rex run: the block, its launcher adopted into
// the run's scope, the program, and the startup command typed once the line
// editor is ready (ADR 0027). It is Start's counterpart to the shim's
// POST /start.
func (m *Manager) startRex(ctx context.Context, caller execcaller.Caller, exec Exec) (Exec, error) {
	spec, err := m.launchSpec(exec)
	if err != nil {
		return m.rexStartFailed(ctx, exec, err)
	}
	rows, cols := m.takeLaunchSize(exec.ID)
	// A start an earlier agent did not live to record may have left the run's
	// scope behind, its launcher in it: a stop ends it, and the launch then
	// closes its block, so the run has one of each.
	if err := m.stopRun(ctx, exec); err != nil {
		return m.rexStartFailed(ctx, exec, fmt.Errorf("stop what an earlier start left: %w", err))
	}
	launched, err := m.rex.Launch(ctx, rexexec.LaunchRequest{Spec: spec, Label: unitBaseName(exec.Unit), Rows: rows, Cols: cols})
	if err != nil {
		// A stop that ended the launcher mid-launch fails the launch: the
		// stop's record stands, and the scope the launch may have made after
		// the stop looked for one is ended too.
		if current, ok := m.readRuntime(exec.ID); ok && current.Unit == exec.Unit && current.Stopped {
			_ = m.stopRun(context.WithoutCancel(ctx), exec)
			return cloneExec(current), nil
		}
		return m.rexStartFailed(ctx, exec, err)
	}
	// The block stays the launch's until the record holds it.
	if launched.Recorded != nil {
		defer launched.Recorded()
	}
	record := m.lockRecord(exec.ID)
	current, ok := m.readRuntime(exec.ID)
	if record.deleted || !ok || current.Unit != exec.Unit {
		record.Unlock()
		// Deleted or relaunched while the launch ran: the new block is no
		// run's.
		_ = m.stopRun(context.WithoutCancel(ctx), exec)
		m.rex.CloseBlock(unitName(exec), launched.BlockID, 0)
		return exec, ErrNotFound
	}
	if current.Status != StatusStarting {
		record.Unlock()
		// Stopped while the launch ran: the stop found no program to end
		// and recorded the run's end, and its retirement found no block
		// yet. The launch ends what it made, and the stop stands.
		_ = m.stopRun(context.WithoutCancel(ctx), exec)
		m.rex.CloseBlock(unitName(exec), launched.BlockID, 0)
		return cloneExec(current), nil
	}
	current.BlockID = launched.BlockID
	if launched.Started == nil {
		// The program could not be run: it ends as a shell gives it, with
		// no start (#1542).
		exitedAt := time.Now().UTC()
		current.Status = StatusFailed
		current.Error = launched.Error
		current.ExitCode = launched.NotRunnable
		current.ExitedAt = &exitedAt
	} else {
		started := launched.Started.StartedAt
		current.Status = StatusRunning
		current.PID = launched.Started.PID
		current.ProcessIdentity = launched.Started.Identity
		if current.ProcessIdentity == "" {
			current.ProcessIdentity, _ = processIdentity(int(current.PID))
		}
		current.StartedAt = &started
	}
	// The row first: the keeper records the run's end once the record says
	// it started, and into this row.
	outcome := RexRunning
	if launched.Started == nil {
		outcome = RexFailed
	}
	err = m.saveRexRun(ctx, current, outcome, RexRecordNone)
	if err == nil {
		err = writeRuntime(current.RuntimePath, current)
	}
	if err == nil {
		_ = m.observe(ctx, current)
	}
	record.Unlock()
	if err != nil {
		return Exec{}, err
	}
	if launched.Started == nil {
		details := map[string]any{"unit": current.Unit, "error": current.Error}
		if current.ExitCode != nil {
			details["exitCode"] = *current.ExitCode
		}
		_ = m.recordEvent(ctx, current, noCaller, "exec.start.failed", "start failed ("+current.Error+")", details)
		return cloneExec(current), nil
	}
	if payload := QuoteShellCommand(current.StartupCommand); len(payload) > 0 {
		if err := m.typeStartupCommand(ctx, current, string(payload)); err != nil {
			// The run's start is recorded, so it is not ended now as a failed
			// start, which would read as the program's own end (a primary's
			// powers the box down) and could overwrite a stop: the shell is
			// left at its prompt, and the failure said.
			slog.Warn("type a rex run's startup command", "execID", current.ID, "error", err)
			_ = m.recordEvent(ctx, current, noCaller, "exec.startup.failed", "startup command not typed ("+err.Error()+")", map[string]any{"unit": current.Unit, "error": err.Error()})
		} else {
			m.recordInput(ctx, current.ID, payload)
		}
	}
	_ = m.recordEvent(ctx, current, caller, "exec.started", "started", map[string]any{"unit": current.Unit, "pid": current.PID, "block": current.BlockID})
	return cloneExec(current), nil
}

// startupRetry paces typing a startup command again while the agent has no
// session in rex.
const startupRetry = 250 * time.Millisecond

// startupTypeWait bounds how long a startup command is typed again for: a
// terminal's start runs with no deadline of its own, and the terminal's next
// launch waits on this one.
const startupTypeWait = 30 * time.Second

// typeStartupCommand types a run's startup command, again while the agent's
// session in rex is coming back, for up to startupTypeWait.
func (m *Manager) typeStartupCommand(ctx context.Context, exec Exec, payload string) error {
	ctx, cancel := context.WithTimeout(ctx, startupTypeWait)
	defer cancel()
	for {
		err := m.rex.Type(ctx, rexRef(exec), payload)
		if !errors.Is(err, rexexec.ErrNotUp) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(startupRetry):
		}
	}
}

func (m *Manager) rexStartFailed(ctx context.Context, exec Exec, err error) (Exec, error) {
	exec.Status = StatusFailed
	exec.Error = err.Error()
	exitedAt := time.Now().UTC()
	exec.ExitedAt = &exitedAt
	_ = m.stopRun(context.WithoutCancel(ctx), exec)
	_ = m.writeRecord(ctx, exec)
	_ = m.recordEvent(ctx, exec, noCaller, "exec.start.failed", "start failed ("+err.Error()+")", map[string]any{"error": err.Error()})
	m.retireRex(ctx, exec, 0)
	return cloneExec(exec), err
}

// launchSpec is the spec a run's launcher takes, resolved from the run's
// record exactly as a shim resolves its own.
func (m *Manager) launchSpec(exec Exec) (rexexec.LaunchSpec, error) {
	if len(exec.Command) == 0 || strings.TrimSpace(exec.Command[0]) == "" {
		return rexexec.LaunchSpec{}, errors.New("command is required")
	}
	env, err := m.runEnv(exec)
	if err != nil {
		return rexexec.LaunchSpec{}, err
	}
	spec := rexexec.LaunchSpec{
		ExecID:         exec.ID,
		Unit:           unitName(exec),
		Command:        append([]string{}, exec.Command...),
		Workdir:        exec.Workdir,
		Env:            env,
		RuntimePath:    exec.RuntimePath,
		DatabasePath:   m.databasePath,
		SocketPath:     exec.SocketPath,
		LogPath:        m.launchLogPath(exec),
		WaitLineEditor: len(exec.StartupCommand) > 0,
	}
	if err := setLaunchUser(&spec, exec.User); err != nil {
		return rexexec.LaunchSpec{}, err
	}
	return spec, nil
}

// runEnv is the environment a run's program is given, raw secrets read from
// the files only root can read (ADR 26-10-27-840 §3).
func (m *Manager) runEnv(exec Exec) ([]string, error) {
	env := []string{"DISCOBOX_EXEC_ID=" + exec.ID}
	defaults, err := userEnvDefaults(exec.User)
	if err != nil {
		return nil, err
	}
	for _, values := range []map[string]string{defaults, exec.Env} {
		for _, key := range sortedKeys(values) {
			if strings.TrimSpace(key) != "" {
				env = append(env, key+"="+values[key])
			}
		}
	}
	return append(env, rawEnvList(m.rawEnv(exec.Env))...), nil
}

// retireLinger is how long an ended run's block stays open: what its program
// printed as it ended stays readable that long, as a shim lingered for late
// attachers.
const retireLinger = 60 * time.Second

// retireRex ends what an ended rex run leaves: its scope is stopped, which
// ends whatever its program left running (as a service's control group was
// on its main process's exit), and its block closes after linger. It is done
// once per run in this process's life, and again after an agent restart,
// which is harmless: both are gone by then.
func (m *Manager) retireRex(ctx context.Context, exec Exec, linger time.Duration) {
	if unit, ok := m.claimRexRetirement(exec); ok {
		m.stopRexRun(ctx, exec, unit, linger)
	}
}

// retireRexInBackground is retireRex for an observation: a scope stop can
// take up to its timeout, and the watcher and sweep that observe ended runs
// must not wait on it. The claim is taken here, before any goroutine, so an
// ended run observed again (every listing observes every ended exec) costs a
// map lookup and starts nothing.
func (m *Manager) retireRexInBackground(ctx context.Context, exec Exec, linger time.Duration) {
	if unit, ok := m.claimRexRetirement(exec); ok {
		go m.stopRexRun(ctx, exec, unit, linger)
	}
}

// claimRexRetirement marks an ended rex run's unit retired, and reports
// whether this call is the one to retire it: false for a run not on rex, or
// one already claimed.
func (m *Manager) claimRexRetirement(exec Exec) (string, bool) {
	if !exec.onRex() || m.rex == nil || exec.Unit == "" {
		return "", false
	}
	unit := unitName(exec)
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	if m.rexRetired[unit] {
		return "", false
	}
	m.rexRetired[unit] = true
	delete(m.rexRuns, unitBaseName(unit))
	return unit, true
}

// stopRexRun stops a claimed run's scope and closes its block.
func (m *Manager) stopRexRun(ctx context.Context, exec Exec, unit string, linger time.Duration) {
	// Its own bound, not the caller's: a retirement outlasts the call that
	// found the end.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = m.units.Stop(ctx, unit)
	block := exec.BlockID
	// A lost run's block is what a restore takes back: it is left until the
	// restore says it is not.
	if exec.Status == StatusLost {
		if run, ok := m.rexRunsByBlock(ctx, block); ok && run.ExecID == exec.ID && m.restoreMayBring(run) {
			block = ""
		}
	}
	m.rex.CloseBlock(unit, block, linger)
}

// AdoptRun puts a rex run's launcher into the run's unit, a scope, through
// the unit manager that stops, lists and watches it (rexexec.Config.Adopt).
func (m *Manager) AdoptRun(ctx context.Context, unit string, pid int) error {
	return m.units.Adopt(ctx, AdoptRequest{ID: ExecIDFromUnit(unit), Unit: unitBaseName(unit), PID: pid})
}

// RexClaims reports whether a run's unit is still its exec's current one.
func (m *Manager) RexClaims(unit string) bool {
	id := ExecIDFromUnit(unit)
	if id == "" {
		return false
	}
	exec, ok := m.readRuntime(id)
	return ok && exec.onRex() && unitBaseName(exec.Unit) == unitBaseName(unit) && !exec.Status.Ended()
}

// RexClient records what one Rex client does to the box's execs through the
// box's Rex route, which the exec API does not see (ADR 26-12-08-817 §4). It
// is one connection's, and not for concurrent use.
type RexClient struct {
	m      *Manager
	caller execcaller.Caller
	// typed is the execs this connection has typed into, by ID.
	typed map[string]bool
}

// RexClient returns the recorder of a new connection to the box's Rex route,
// opened by caller.
func (m *Manager) RexClient(caller execcaller.Caller) *RexClient {
	return &RexClient{m: m, caller: caller, typed: map[string]bool{}}
}

// Input records what the client typed into the rex run of unit as its exec's
// input, when the run is still that exec's current one. The connection's first
// input into an exec is also an event in the exec's trail, naming who typed
// and not what (ADR 26-12-21-903 §4).
func (c *RexClient) Input(ctx context.Context, unit string, data []byte) {
	if !c.m.RexClaims(unit) {
		return
	}
	id := ExecIDFromUnit(unit)
	c.m.recordInput(ctx, id, data)
	if c.typed[id] {
		return
	}
	c.typed[id] = true
	if exec, ok := c.m.readRuntime(id); ok {
		c.m.recordInputEvent(ctx, c.caller, exec)
	}
}

// Close records that the client asked for the block of the rex run of unit to
// be closed, which ends the run, as a stop requested of its exec.
func (c *RexClient) Close(ctx context.Context, unit string) {
	if !c.m.RexClaims(unit) {
		return
	}
	if exec, ok := c.m.readRuntime(ExecIDFromUnit(unit)); ok {
		_ = c.m.recordEvent(ctx, exec, c.caller, "exec.stop.requested", "stop requested", map[string]any{"unit": exec.Unit, "block": exec.BlockID})
	}
}

// recordInputEvent says in an exec's trail that caller typed into it, and not
// what: the text is in the transcript.
func (m *Manager) recordInputEvent(ctx context.Context, caller execcaller.Caller, exec Exec) {
	_ = m.recordEvent(ctx, exec, caller, "exec.input", "input", map[string]any{"unit": exec.Unit})
}

// recordInput writes input the agent sent to a rex run into its transcript:
// the keeper records only what the program writes (ADR 26-12-08-817 §4).
func (m *Manager) recordInput(ctx context.Context, id string, data []byte) {
	if m.logs == nil || len(data) == 0 {
		return
	}
	if err := AppendLogEntries(ctx, m.logs, id, []LogEntry{{Timestamp: time.Now().UTC(), Stream: LogStreamInput, Data: data}}); err != nil {
		_ = m.recordEvent(ctx, Exec{ID: id}, noCaller, "exec.log.failed", "record input ("+err.Error()+")", nil)
	}
}

// rexTerminal is the run behind a terminal call to an exec on rex, or why
// there is none, as liveSocket says it for a shim whose socket is gone: an
// ended run has no terminal left to type into or wait on. Its screen alone
// stays readable while its block lingers (rexEndedScreen).
func (m *Manager) rexTerminal(exec Exec) (rexexec.RunRef, error) {
	switch {
	case exec.Status == StatusLost:
		return rexexec.RunRef{}, ErrExecLost
	case relaunchPending(exec):
		return rexexec.RunRef{}, ErrNotUp
	case exec.Status.Ended():
		return rexexec.RunRef{}, ErrSessionGone
	case exec.BlockID == "" || exec.StartedAt == nil:
		return rexexec.RunRef{}, ErrNotUp
	}
	return rexRef(exec), nil
}

// rexEndedScreen reads the last screen of an ended rex run, as a shim's
// stays readable until its linger is over: for retireLinger after the run
// ended, and only while its block is still open. A lost run's terminal went
// with its rex, and is refused as a terminal call to it is.
func (m *Manager) rexEndedScreen(ctx context.Context, exec Exec, scrollback int) (shimruntime.ScreenText, error) {
	if exec.Status == StatusLost {
		return shimruntime.ScreenText{}, ErrExecLost
	}
	if relaunchPending(exec) {
		return shimruntime.ScreenText{}, ErrNotUp
	}
	if exec.BlockID == "" || exec.ExitedAt == nil || time.Since(*exec.ExitedAt) >= retireLinger {
		return shimruntime.ScreenText{}, ErrSessionGone
	}
	screen, err := m.rex.EndedScreen(ctx, rexRef(exec), scrollback)
	if rexexec.IsNotFound(err) || errors.Is(err, rexexec.ErrNotUp) || errors.Is(err, rexexec.ErrEnded) {
		return shimruntime.ScreenText{}, ErrSessionGone
	}
	return screen, err
}

// rexTerminalError is a rex terminal call's error as the shim's would read:
// a run that ended while the call was made is gone, and one made while the
// agent has no session in rex is not up yet, for the caller to make again.
func rexTerminalError(err error) error {
	switch {
	case errors.Is(err, rexexec.ErrEnded):
		return ErrSessionGone
	case errors.Is(err, rexexec.ErrNotUp):
		return ErrNotUp
	}
	return err
}

// takeLaunchSize is the size a terminal asked to start at, for the start that
// follows its create or relaunch.
func (m *Manager) takeLaunchSize(id string) (rows, cols uint16) {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	size := m.rexSizes[id]
	delete(m.rexSizes, id)
	return size[0], size[1]
}

func (m *Manager) holdLaunchSize(id string, rows, cols uint16) {
	m.recordsMu.Lock()
	defer m.recordsMu.Unlock()
	m.rexSizes[id] = [2]uint16{rows, cols}
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// awaitRex is AwaitTerminal for a run on rex.
func (m *Manager) awaitRex(ctx context.Context, exec Exec, wait ShimWait) (ShimWaitResult, error) {
	ref, err := m.rexTerminal(exec)
	if err != nil {
		return ShimWaitResult{}, err
	}
	timeout := time.Duration(min(max(wait.TimeoutSeconds, 0), maxWaitSeconds)) * time.Second
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	await := shimruntime.Await{
		Quiet:   time.Duration(max(wait.QuietSeconds, 0)) * time.Second,
		Program: wait.Program,
	}
	if wait.Since != nil {
		await.Since = *wait.Since
	}
	held, outputAt, err := m.rex.Await(waitCtx, ref, await)
	if err != nil {
		return ShimWaitResult{}, rexTerminalError(err)
	}
	// A run that ended lost did not exit: rex went away under it, and a
	// wait on a shim lost meanwhile fails rather than answer exit. Whether
	// the keeper's last watch line or the run's retirement ended the
	// wait, the record says which by now.
	if held.Reason == shimruntime.WaitExit {
		if ended, ok := m.Get(ctx, exec.ID); ok && ended.Status == StatusLost {
			return ShimWaitResult{}, ErrExecLost
		}
	}
	return ShimWaitResult{Reason: held.Reason, OutputAt: outputAt, Program: held.Program}, nil
}

// rexLive overlays what a live rex run reports beside its record. A run not
// yet started is not taken up: a shell being taken back has its block before
// its keeper listens, and a watch that finds nothing listening records an exit.
func (m *Manager) rexLive(exec Exec) Exec {
	if exec.BlockID == "" || exec.StartedAt == nil || m.rex == nil {
		return exec
	}
	live := m.rex.Live(rexRef(exec))
	m.recordsMu.Lock()
	exec.AttacherCount = m.rexAttached[exec.ID]
	m.recordsMu.Unlock()
	exec.Title = live.Title
	exec.ScreenChangedAt = live.ScreenChangedAt
	exec.ProgramStatus = live.ProgramStatus
	exec.LastAccessedAt = live.LastAccessedAt
	if exec.AttacherCount > 0 {
		// It is being accessed now, however long ago the client arrived.
		now := time.Now().UTC()
		exec.LastAccessedAt = &now
	}
	return exec
}
