package rexexec

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The box's rex as the agent keeps it (ADR 26-12-12-338 §§1, 3): the unit it
// runs in, its instances, the hold on everything that would start a terminal
// while a new instance restores, and the sweep of what no run claims.

// Plan is what the box's rex runs as, once the box is ready for a terminal.
type Plan struct {
	// Restore is whether rex brings terminals back: not for a root run user,
	// or one whose login shell has no startup hook.
	Restore bool
	// UID, GID and Groups are rex's, and so those a terminal on it has.
	UID, GID uint32
	Groups   []uint32
}

// SameUser reports whether a run's user and groups are rex's: the one rule for
// both which terminals go to rex and which of its runs are restored.
func (p Plan) SameUser(uid, gid uint32, groups []uint32) bool {
	set := func(ids []uint32) []uint32 {
		sorted := append([]uint32{gid}, ids...)
		slices.Sort(sorted)
		return slices.Compact(sorted)
	}
	return p.UID == uid && p.GID == gid && slices.Equal(set(p.Groups), set(groups))
}

// keptState is the instance the agent last finished a hold for, since the box
// started, and what its rex runs as.
type keptState struct {
	Instance string
	Plan     Plan
}

// UnitState is what systemd says of the rex unit.
type UnitState struct {
	// Instance names one start of the unit (its InvocationID); empty while it
	// is not running.
	Instance string
	// MainPID is rex-server's.
	MainPID int
}

// UnitControl controls the rex unit. Only the agent starts it.
type UnitControl interface {
	// Start starts the unit, and does nothing to one already running.
	Start(context.Context) error
	Stop(context.Context) error
	// Kill kills every process of the unit without waiting for them.
	Kill(context.Context) error
	State(context.Context) (UnitState, error)
	// Discard removes rex's saved state, so the next start restores nothing.
	Discard(context.Context) error
}

// SessionStore keeps the ID of the box's session: the agent takes up only the
// session it created.
type SessionStore interface {
	RexSession(context.Context) (string, error)
	SetRexSession(context.Context, string) error
}

// RestoreBlock is a block a new instance of rex lists.
type RestoreBlock struct {
	ID    string
	Label string
	// PID is the block's program: the restored shell.
	PID int
}

// ErrNotRestorable is a Takeover refused because the run it would take back is
// no longer the one expected, as after a stop or a relaunch. Nothing failed,
// so only the restored block goes.
var ErrNotRestorable = errors.New("the run is no longer to be restored")

// Expected is a restored block whose shell the agent is to take back.
type Expected struct {
	ExecID  string
	BlockID string
	PID     int
}

// TakeoverRef is where a shell being taken back is.
type TakeoverRef struct {
	RexSocket, RexSession string
	// HelperPID is the hook's helper process, adopted with the shell.
	HelperPID int
}

// Runs is what the exec manager knows of rex runs, which the runtime asks.
type Runs interface {
	// Claimed reports whether a block belongs to an exec's run.
	Claimed(block string) bool
	// Expect takes the list of a new instance's blocks: it records as lost
	// the runs of earlier instances, and returns the blocks whose shells are
	// to be taken back, their earlier runs retired all but the block.
	Expect(ctx context.Context, instance string, plan Plan, blocks []RestoreBlock) []Expected
	// Takeover adopts an expected block's shell into a new run of its exec.
	Takeover(context.Context, Expected, TakeoverRef) (TakeoverAnswer, error)
	// Confirm ends a takeover: ok records the new run as started, and not ok
	// records a failed start and leaves the terminal to revive.
	Confirm(ctx context.Context, expected Expected, ok bool) error
	// TakeoverFailed says a restored shell of a block exited as a failed
	// takeover, after it was confirmed: its terminal is revived.
	TakeoverFailed(ctx context.Context, block string)
	// Abandon gives up on an expected block that never called in.
	Abandon(context.Context, Expected)
	// RunUnit is the scope of an exec's current run; empty when it has none.
	RunUnit(execID string) string
	// HarnessStarted records that the run's runner started its harness.
	HarnessStarted(ctx context.Context, execID string) error
	// ResumeRecords records what rex holds for a block: whether it has a
	// trusted resume record.
	ResumeRecords(ctx context.Context, block string, trusted bool)
	// Instance records the instance that new runs are in, and whether it
	// restores.
	Instance(instance string, restores bool)
	// Released says a hold is over.
	Released(context.Context)
}

const (
	// listWait bounds how long a hold waits for a list of blocks.
	listWait = time.Minute
	// callerWait is how long a call rex leaves unanswered loses its instance.
	callerWait = 30 * time.Second
	// pingEvery is how often the agent calls rex and sweeps it.
	pingEvery = 5 * time.Second
	// windowWait is how long restored shells have to call in.
	windowWait = 30 * time.Second
	// abandonWait is what an abandoned shell's processes get to end.
	abandonWait = 5 * time.Second
	// confirmWait is how long a shell taken back has to confirm.
	confirmWait = time.Minute
)

// hold holds everything that would start a terminal on rex, until release.
func (r *Runtime) hold() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held == nil {
		r.held = make(chan struct{})
	}
}

func (r *Runtime) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held != nil {
		close(r.held)
		r.held = nil
	}
}

// holding reports whether the hold is on.
func (r *Runtime) holding() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held != nil
}

// AwaitRelease waits, within ctx, for the hold to be released: nothing starts
// a terminal before rex has restored it. A rex feature still provisioning is
// waited for only as long as terminals wait for it (AwaitFeature): past that,
// with no session in rex, there is no rex to wait for, and the terminal runs
// on the shim. A rex the agent already holds a session in is waited for
// whatever the feature says, and it alone, as after an agent restart.
func (r *Runtime) AwaitRelease(ctx context.Context) error {
	if r == nil {
		return nil
	}
	var featured chan error
	if wanted, settled := r.wanted(); wanted && !settled {
		featured = make(chan error, 1)
		go func() { featured <- r.AwaitFeature(ctx) }()
	}
	for {
		r.mu.Lock()
		held := r.held
		r.mu.Unlock()
		if held == nil {
			return nil
		}
		select {
		case <-held:
		case err := <-featured:
			if err != nil {
				return err
			}
			if _, settled := r.wanted(); !settled && !r.live() {
				return nil
			}
			featured = nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// kept is what the agent last finished a hold for; the zero value when it
// has finished none since the box started.
func (r *Runtime) kept() keptState {
	var kept keptState
	data, err := os.ReadFile(r.cfg.InstancePath)
	if err != nil || json.Unmarshal(data, &kept) != nil {
		return keptState{}
	}
	return kept
}

func (r *Runtime) keep(instance string) {
	data, err := json.Marshal(keptState{Instance: instance, Plan: r.plan()})
	if err == nil {
		err = os.MkdirAll(filepath.Dir(r.cfg.InstancePath), 0o755)
	}
	if err == nil {
		err = os.WriteFile(r.cfg.InstancePath, data, 0o600)
	}
	if err != nil {
		slog.Warn("keep the rex instance", "error", err)
	}
}

// takeIdentity reads who rex runs as from its process. systemd resolves the
// user's groups at every start of the unit, so each instance is read again.
func (r *Runtime) takeIdentity(main int) {
	uid, gid, groups, err := r.cfg.Identity(main)
	if err != nil {
		slog.Warn("read who rex runs as", "pid", main, "error", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.planned.UID, r.planned.GID, r.planned.Groups = uid, gid, groups
}

// keepUnit runs the box's own rex: it starts the unit, holds a connection to
// it, restores each new instance, and holds terminals while it has none.
//
// Every hold ends within a bound (ADR 26-12-12-338 §3). An instance the agent
// kept that stays unreached for listWait is killed. From the first new
// instance of a hold, or from the start of one with no instance kept, rex has
// listWait to list its blocks before it is given up.
func (r *Runtime) keepUnit(ctx context.Context) {
	var (
		// lost is when the kept instance was lost, and first when the wait for
		// a new instance's list began.
		lost, first time.Time
		// began is when the first new instance of the hold started. A
		// listing does not reset it, so a rex that lists and crashes on
		// every restore cannot extend the hold past holdCap.
		began time.Time
	)
	// An agent that restarts has lost the instance it kept until it reaches it.
	if r.kept().Instance != "" {
		lost = time.Now()
	}
	for ctx.Err() == nil {
		start, cancel := context.WithTimeout(ctx, callerWait)
		err := r.cfg.Unit.Start(start)
		cancel()
		if err != nil {
			slog.Warn("start the rex unit", "error", err)
		}
		state, err := r.cfg.Unit.State(ctx)
		kept := r.kept().Instance
		newInstance := state.Instance != "" && state.Instance != kept
		if first.IsZero() && (newInstance || (state.Instance == "" && lost.IsZero())) {
			first = time.Now()
		}
		if began.IsZero() && (newInstance || (state.Instance == "" && lost.IsZero())) {
			began = time.Now()
		}
		var current *session
		if state.Instance != "" {
			r.takeIdentity(state.MainPID)
			opening, cancel := context.WithTimeout(ctx, callerWait)
			current, err = r.openSession(opening, state.MainPID)
			cancel()
		}
		if current != nil {
			r.setSession(current)
			listed := false
			if state.Instance == kept {
				r.cfg.Runs.Instance(state.Instance, r.plan().Restore)
				r.release()
			} else if err = r.restore(ctx, current, state, func() { listed, first = true, time.Time{} }); err == nil {
				r.keep(state.Instance)
				r.release()
				go r.cfg.Runs.Released(ctx)
			}
			switch {
			case err == nil:
				first, began = time.Time{}, time.Time{}
				r.serveSession(ctx, current, state)
				lost = time.Now()
			case listed:
				// It listed, and went away during the restore: the next
				// instance has the whole wait again.
				lost = time.Now()
			}
			current.ctl.close()
			r.setSession(nil)
			if r.plan().Restore {
				r.hold()
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Debug("rex", "error", err)
		}
		switch {
		case !first.IsZero() && time.Since(first) >= listWait, holdOver(began, time.Now()):
			slog.Error("rex did not restore its blocks; its saved state is discarded and terminals use the exec shim")
			r.giveUp(ctx)
			return
		case !lost.IsZero() && first.IsZero() && time.Since(lost) >= listWait:
			slog.Warn("rex did not answer; killing it")
			if err := r.cfg.Unit.Kill(ctx); err != nil {
				slog.Warn("kill the rex unit", "error", err)
			}
			// What starts now has the wait a new instance has.
			lost, first = time.Time{}, time.Now()
			if began.IsZero() {
				began = first
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

// holdCap bounds a whole hold from its first new instance: the wait for a
// list, then the window and a shell's confirmation.
const holdCap = listWait + windowWait + confirmWait

// holdOver reports whether a hold that began at began has used its bound.
func holdOver(began, now time.Time) bool {
	return !began.IsZero() && now.Sub(began) >= holdCap
}

// giveUp stops rex for good: its terminals are revived on the exec shim.
func (r *Runtime) giveUp(ctx context.Context) {
	if err := r.cfg.Unit.Stop(ctx); err != nil {
		slog.Warn("stop the rex unit", "error", err)
	}
	if err := r.cfg.Unit.Discard(ctx); err != nil {
		slog.Warn("discard rex's saved state", "error", err)
	}
	r.disable()
	go r.cfg.Runs.Released(ctx)
}

// disable sends every new run to the exec shim, and releases the hold.
func (r *Runtime) disable() {
	r.mu.Lock()
	r.disabled = true
	r.mu.Unlock()
	r.release()
}

func (r *Runtime) plan() Plan {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.planned
}

func (r *Runtime) setSession(current *session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case current != nil && r.current == nil:
		r.current = current
		close(r.up)
	case current == nil && r.current != nil:
		r.current = nil
		r.up = make(chan struct{})
	}
}

// serveSession calls rex and sweeps it until the connection ends, or rex
// leaves a call unanswered.
func (r *Runtime) serveSession(ctx context.Context, current *session, state UnitState) {
	r.readResumes(ctx, current)
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-current.ctl.done:
			slog.Warn("rex control connection ended", "error", current.ctl.err)
			return
		case <-ticker.C:
		}
		call, cancel := context.WithTimeout(ctx, callerWait)
		var list sessionList
		err := current.ctl.call(call, "session.list", nil, &list)
		cancel()
		if err != nil {
			slog.Warn("rex did not answer", "error", err)
			return
		}
		if !slices.ContainsFunc(list.Sessions, func(s sessionEntry) bool { return s.ID == current.id }) {
			slog.Warn("the box's rex session is gone")
			return
		}
		r.sweep(ctx, current)
		for _, other := range list.Sessions {
			if other.ID != current.id {
				r.sweepForeign(ctx, other.ID, state.MainPID)
			}
		}
	}
}

// restore takes a new instance's blocks: it takes back the shells of the runs
// that are expected, and kills what else is in rex's group.
func (r *Runtime) restore(ctx context.Context, current *session, state UnitState, onListed func()) error {
	plan := r.plan()
	listed, err := current.ctl.listBlocks(ctx, current.id)
	if err != nil {
		return err
	}
	blocks := make([]RestoreBlock, 0, len(listed))
	for _, block := range listed {
		pid, err := current.ctl.childPID(ctx, current.id, block.ID)
		if err != nil && !IsNotFound(err) {
			return err
		}
		blocks = append(blocks, RestoreBlock{ID: block.ID, Label: block.Label, PID: pid})
	}
	onListed()
	r.cfg.Runs.Instance(state.Instance, plan.Restore)
	expected := r.cfg.Runs.Expect(ctx, state.Instance, plan, blocks)
	window := r.openWindow(current, expected)
	defer r.closeWindow()
	r.sweep(ctx, current)
	if len(expected) > 0 {
		r.awaitTakeovers(ctx, current, window)
	}
	select {
	case <-current.ctl.done:
		return errors.New("rex went away while its blocks were being restored")
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	// Only under a hold, with nothing being launched: a launcher is in rex's
	// group until it is adopted.
	if r.holding() && !r.launching() {
		r.killStrays(state.MainPID)
	}
	return nil
}

// launching reports whether a launch is in flight.
func (r *Runtime) launching() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending) > 0
}

// sweep closes the blocks of the session nothing claims, and kills what they
// run.
func (r *Runtime) sweep(ctx context.Context, current *session) {
	if r.cfg.Runs == nil {
		return
	}
	// Held so that no block is being opened, and not yet claimed.
	r.opening.Lock()
	defer r.opening.Unlock()
	blocks, err := current.ctl.listBlocks(ctx, current.id)
	if err != nil {
		slog.Warn("list rex blocks", "error", err)
		return
	}
	for _, block := range blocks {
		if r.claimed(block.ID) {
			continue
		}
		if r.cfg.Unit != nil {
			if pid, err := current.ctl.childPID(ctx, current.id, block.ID); err == nil {
				r.killTree(pid)
			}
		}
		if err := current.ctl.closeBlock(ctx, current.id, block.ID); err != nil {
			slog.Warn("close an unclaimed rex block", "block", block.ID, "label", block.Label, "error", err)
		}
	}
}

// claimed reports whether a block is a launch's, one being restored, or a
// run's.
func (r *Runtime) claimed(block string) bool {
	r.mu.Lock()
	for _, p := range r.pending {
		if p.block == block {
			r.mu.Unlock()
			return true
		}
	}
	if r.window != nil {
		if t, ok := r.window.blocks[block]; ok && !t.resolved {
			r.mu.Unlock()
			return true
		}
	}
	// A run being watched holds its block, whatever its record says yet.
	for _, run := range r.runs {
		if run.block == block {
			r.mu.Unlock()
			return true
		}
	}
	r.mu.Unlock()
	return r.cfg.Runs.Claimed(block)
}

// sweepForeign kills and closes every block of a session that is not the
// agent's, on a client of its own.
func (r *Runtime) sweepForeign(ctx context.Context, id string, main int) {
	ctl, err := dialControl(ctx, r.cfg.Socket, nil)
	if err != nil {
		return
	}
	defer ctl.close()
	blocks, err := ctl.listBlocks(ctx, id)
	if err != nil || len(blocks) == 0 {
		return
	}
	if err := ctl.call(ctx, "session.attach", map[string]any{"session_id": id}, nil); err != nil {
		slog.Warn("attach to a session the agent did not open", "session", id, "error", err)
		return
	}
	for _, block := range blocks {
		if pid, err := ctl.childPID(ctx, id, block.ID); err == nil && pid != main {
			r.killTree(pid)
		}
		if err := ctl.closeBlock(ctx, id, block.ID); err != nil {
			slog.Warn("close a block the agent did not open", "block", block.ID, "error", err)
		}
	}
}

// readResumes reads what rex holds of every claimed block: what changed while
// the agent was not there to see it.
func (r *Runtime) readResumes(ctx context.Context, current *session) {
	blocks, err := current.ctl.listBlocks(ctx, current.id)
	if err != nil {
		return
	}
	for _, block := range blocks {
		r.readResume(ctx, current, block.ID)
	}
}

func (r *Runtime) readResume(ctx context.Context, current *session, block string) {
	r.resumes.Lock()
	defer r.resumes.Unlock()
	var held struct {
		Records []struct {
			Trusted bool `json:"trusted"`
		} `json:"records"`
	}
	var raw json.RawMessage
	if err := current.ctl.terminalMethod(ctx, current.id, block, "program_resume_records", nil, &raw); err != nil {
		slog.Debug("read a block's resume records", "block", block, "error", err)
		return
	}
	if err := json.Unmarshal(raw, &held); err != nil {
		slog.Warn("decode a block's resume records", "block", block, "error", err)
		return
	}
	trusted := false
	for _, record := range held.Records {
		trusted = trusted || record.Trusted
	}
	r.cfg.Runs.ResumeRecords(ctx, block, trusted)
}
