package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// A machine's power is its engine's: a start boots it and places what its
// agent boots on, a stop shuts it down in order, and its state is read from
// the driver (ADR 26-10-09-106 §2, now the pool's engine). Every operation
// for one sandbox holds its power lock, as a container's does (power.go).
//
// A confirmed sleep and a suspend freeze the machine whole where its driver
// reports Capabilities.Pause, as a container is paused (ADR 26-11-21-395 §3):
// the pool records the freeze before it asks (machineRecord.Frozen), so a
// pause it did not make is never read as a sleep (§4), and every start thaws
// it with engine.Start, the one way disco-vm resumes a paused machine (§5).

const (
	// machineStartTimeout bounds a machine's boot until its guest answers.
	machineStartTimeout = 10 * time.Minute
	// machineStopTimeout is how long a machine gets to power off in order
	// before it is forced off.
	machineStopTimeout = time.Minute
)

// machineStateReadTimeout bounds every read of a machine's power state the
// pool makes under a sandbox's power lock to judge what a failed pause or
// resume left, or to settle a freeze: a driver that does not answer holds
// that lock, and every power operation on the sandbox, until the read gives
// up. disco-vm caps a read at a minute (engine.State); this holds it to less.
// A read that times out is the state unknown. A variable so tests can shorten
// it.
var machineStateReadTimeout = 30 * time.Second

// StartSandbox runs a start as an operation the agent owns once it accepts it
// (ADR 26-12-12-825): it goes on to its end whether or not the caller still
// waits, and a retry of the same admission joins it or reads its failure.
func (r *MachineSandboxRuntime) StartSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error {
	_, err := runOp(ctx, &r.sandboxCore, opRun[struct{}]{
		id: sandboxID, kind: opStart, admission: startAdmission(req),
		lock:      func(ctx context.Context) (func(), error) { return r.lockPower(ctx, sandboxID, "start") },
		fence:     func(ctx context.Context) error { return r.authorizeExplicitStart(ctx, sandboxID, req) },
		joinFence: r.joinFence(sandboxID, req),
		body: func(ctx context.Context) (struct{}, error) {
			return struct{}{}, r.startLocked(ctx, sandboxID, startWake(req), false)
		},
	})
	return err
}

func (r *MachineSandboxRuntime) StopSandbox(ctx context.Context, sandboxID string, _ *workerapimodel.PoolSandboxOperationRequest) error {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "stop")
	if err != nil {
		return err
	}
	defer unlock()
	return r.stopLocked(ctx, sandboxID)
}

func (r *MachineSandboxRuntime) RestartSandbox(ctx context.Context, sandboxID string, _ *workerapimodel.PoolSandboxOperationRequest) error {
	_, err := runOp(ctx, &r.sandboxCore, opRun[struct{}]{
		id: sandboxID, kind: opRestart,
		lock: func(ctx context.Context) (func(), error) { return r.lockPower(ctx, sandboxID, "restart") },
		body: func(ctx context.Context) (struct{}, error) {
			record, ok, err := r.readMachineRecord(sandboxID)
			if err != nil {
				return struct{}{}, err
			}
			if ok {
				if err := startRefusal(sandboxID, record); err != nil {
					return struct{}{}, err
				}
			}
			stepCtx, endStep := requestBound(ctx)
			defer endStep()
			if err := r.stopLocked(stepCtx, sandboxID); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, r.startLocked(ctx, sandboxID, time.Time{}, false)
		},
	})
	return err
}

// SuspendSandbox freezes a running sandbox's machine whole, under its power
// lock, where its driver can (ADR 26-11-21-395 §3), as a container is paused
// (ADR 26-10-16-420 §3). A driver that cannot is refused, and a freeze that
// fails is returned: a person asked to keep what it holds, so a suspend is
// never turned into a stop.
//
// A sandbox still booting is refused like a stopped one: its boot waits for an
// agent the freeze would keep from ever answering.
func (r *MachineSandboxRuntime) SuspendSandbox(ctx context.Context, sandboxID string, req *workerapimodel.PoolSandboxOperationRequest) error {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "suspend")
	if err != nil {
		return err
	}
	defer unlock()
	if err := r.finishSuspend(ctx, sandboxID); err != nil {
		return err
	}
	sb, err := r.powerTarget(ctx, sandboxID)
	if err != nil {
		return err
	}
	// A machine its provider paused reads suspended on the wire, so a
	// suspend of it is taken as asked: the freeze is recorded (engine.Pause
	// leaves a paused machine as it is), and the state poll no longer
	// resumes it.
	switch {
	case sb.Status == StatusSuspended:
		return r.suspendWithCompletion(ctx, sandboxID, req, func() error { return nil })
	case sb.Status != StatusRunning && sb.Status != StatusPaused:
		return ErrNotRunning
	case sb.Status == StatusRunning && r.SandboxBooting(sandboxID):
		return fmt.Errorf("%w: it is still starting", ErrNotRunning)
	case !r.engine.Driver.Capabilities().Pause:
		return fmt.Errorf("%w: the %s driver cannot freeze a machine whole", ErrUnsupported, r.engine.Driver.Name())
	}
	return r.suspendWithCompletion(ctx, sandboxID, req, func() error { return r.freezeLocked(ctx, sandboxID) })
}

// PowerDownSandbox carries out a power-down the sandbox confirms under the
// power lock (ADR 26-10-16-337 §5). A confirmed sleep or blocked freezes the
// machine where its driver can (ADR 26-11-21-395 §3, ADR 26-12-02-054 §3), and
// stops it where the driver cannot or the freeze fails, as a container is
// stopped when its pause fails: the sandbox asked to go down, and a stop is
// the power-down every runtime has. An idle or an exit stops it, and so does
// any power-down carried out unconfirmed, its agent unreachable (ADR
// 26-12-09-943 §4): a thaw would bring back the same guest.
func (r *MachineSandboxRuntime) PowerDownSandbox(ctx context.Context, sandboxID string, reason PowerDownReason) (Wake, error) {
	unlock, err := r.lockPowerOp(ctx, sandboxID, "power-down")
	if err != nil {
		return Wake{}, err
	}
	defer unlock()
	if err := r.finishSuspend(ctx, sandboxID); err != nil {
		return Wake{}, err
	}
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return Wake{}, err
	}
	if sb.Status != StatusRunning {
		return Wake{}, ErrPowerDownRefused
	}
	wake, err := r.confirmPowerDown(ctx, sandboxID, reason)
	if err != nil {
		return Wake{}, err
	}
	slog.Default().Info("powering sandbox down on its own request", "sandboxId", sandboxID, "reason", reason, "unconfirmed", wake.Unconfirmed, "wakeAt", wake.At)
	// Recorded before the driver is asked, so whatever the freeze or the
	// stop leaves, the next start hands over the wakes (PoweredDown). Not
	// for a power-down carried out unconfirmed: its agent did not answer,
	// and has nothing to be handed.
	marked := false
	if !wake.Unconfirmed {
		if marked, err = r.markPoweredDown(sandboxID); err != nil {
			return Wake{}, err
		}
	}
	if reason.Freezes() && !wake.Unconfirmed && r.engine.Driver.Capabilities().Pause {
		err := r.freezeLocked(ctx, sandboxID)
		if err == nil {
			return wake, nil
		}
		slog.Default().Warn("could not freeze a sandbox's machine; stopping it", "sandboxId", sandboxID, "reason", reason, "error", err)
	}
	if err := r.stopLocked(ctx, sandboxID); err != nil {
		slog.Default().Warn("a sandbox's power-down on its own request ended in neither a freeze nor a stop", "sandboxId", sandboxID, "reason", reason, "error", err)
		// One that reads running after both never froze as far as the pool
		// can tell, and the control plane, told the power-down failed, makes
		// no wake start for it: a start that told its guest it resumed would
		// set aside wakes its running harness never sees, where left pending
		// they cost one sleep at most. One that reads anything else keeps the
		// record, owed the after-thaw steps if it froze. Only a record this
		// power-down wrote is cleared: one an earlier power-down left (its
		// sleep resumed early by the state poll, pausedSleep) still owes the
		// wake start the control plane holds for it.
		if marked && r.readsRunning(ctx, sandboxID) {
			if clearErr := r.clearPoweredDown(sandboxID); clearErr != nil {
				slog.Default().Warn("clear the record of a power-down that left the machine running", "sandboxId", sandboxID, "error", clearErr)
			}
		}
		return Wake{}, err
	}
	slog.Default().Info("stopped sandbox on its own request", "sandboxId", sandboxID, "reason", reason)
	return wake, nil
}

// markPoweredDown records that the pool is powering the sandbox's machine down
// on its own request (machineRecord.PoweredDown), and reports whether it
// wrote the record: false when an earlier power-down's record still stands.
// The caller holds the sandbox's power lock.
func (r *MachineSandboxRuntime) markPoweredDown(sandboxID string) (bool, error) {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrNoContainer
	}
	if record.PoweredDown {
		return false, nil
	}
	record.PoweredDown = true
	return true, r.writeMachineRecord(sandboxID, record)
}

// readsRunning reports whether the sandbox's machine reads running now, by a
// read bounded on its own and outliving the caller's context.
func (r *MachineSandboxRuntime) readsRunning(ctx context.Context, sandboxID string) bool {
	ctx = context.WithoutCancel(ctx)
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return false
	}
	stateCtx, cancel := context.WithTimeout(ctx, machineStateReadTimeout)
	defer cancel()
	return r.engine.State(stateCtx, inst) == engine.Running
}

// clearPoweredDown clears the record that the pool powered the sandbox's
// machine down on its own request: once a start has handed over its wakes or
// booted the machine, or once the power-down that wrote it failed with the
// machine running (PowerDownSandbox). The caller holds the sandbox's power
// lock.
func (r *MachineSandboxRuntime) clearPoweredDown(sandboxID string) error {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok || !record.PoweredDown {
		return err
	}
	record.PoweredDown = false
	return r.writeMachineRecord(sandboxID, record)
}

// machineFreezeTimeout bounds a freeze, which runs detached from its caller:
// one that went away part way would leave the machine paused or running with
// no saying which, and the record would be wrong whichever it guessed.
const machineFreezeTimeout = machineStopTimeout

// freezeLocked pauses the sandbox's machine whole (engine.Pause), recording
// first that the pool froze it, so its paused state reads suspended rather
// than as a pause its provider made (ADR 26-11-21-395 §4). A freeze the driver
// reports failed is judged by what the machine is then, since a pause that
// timed out may have taken effect: paused is frozen, and succeeds; running or
// stopped is a failure, and clears the record; a state that cannot be read
// keeps the record, and fails. Kept on a machine that runs, the record is
// settled (settleFrozen: the after-thaw steps, then cleared); cleared on one
// that paused, it would read as its provider's pause, which the state poll
// resumes, undoing the freeze. The caller holds the sandbox's power lock.
func (r *MachineSandboxRuntime) freezeLocked(ctx context.Context, sandboxID string) error {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoContainer
	}
	if err := r.awaitSandboxMachine(ctx, sandboxID); err != nil {
		return err
	}
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return err
	}
	record.Frozen = true
	if err := r.writeMachineRecord(sandboxID, record); err != nil {
		return err
	}
	pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineFreezeTimeout)
	defer cancel()
	if err := r.engine.Pause(pauseCtx, inst); err != nil {
		err = fmt.Errorf("freeze sandbox %s's machine: %w", sandboxID, err)
		stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineStateReadTimeout)
		defer cancel()
		switch r.engine.State(stateCtx, inst) {
		case engine.Paused:
			slog.WarnContext(ctx, "a sandbox machine's freeze reported a failure, but the machine is paused; it is frozen", "sandboxId", sandboxID, "error", err)
		case engine.Running, engine.Stopped:
			record.Frozen = false
			return errors.Join(err, r.writeMachineRecord(sandboxID, record))
		default:
			// Seen suspended until the driver answers: what status falls
			// back to while it cannot be asked, so nothing acts on the
			// running it was seen before the freeze.
			r.endpoints.Delete(sandboxID)
			r.observe(sandboxID, StatusSuspended)
			return err
		}
	}
	slog.InfoContext(ctx, "froze sandbox machine", "sandboxId", sandboxID)
	r.endpoints.Delete(sandboxID)
	r.observe(sandboxID, StatusSuspended)
	r.publishSandboxState(ctx, sandboxID, StateSuspended, record.startedFrom())
	return nil
}

// thawedLocked runs the after-thaw steps of a machine the pool froze that runs
// again, whoever resumed it (ADR 26-11-21-395 §§4–5, ADR 26-10-16-420 §4,
// afterThaw), then clears the record of the freeze, and of the power-down it
// handed the wakes of (machineRecord.PoweredDown): a pool agent gone part way
// runs them again at its next look, and each is safe to run twice. The caller
// holds the sandbox's power lock.
func (r *MachineSandboxRuntime) thawedLocked(ctx context.Context, sandboxID string, record *machineRecord, wake time.Time) error {
	r.observe(sandboxID, StatusRunning)
	r.publishSandboxState(ctx, sandboxID, StateRunning, record.startedFrom())
	r.afterThaw(ctx, sandboxID, wake)
	record.Frozen = false
	record.PoweredDown = false
	return r.writeMachineRecord(sandboxID, *record)
}

// settleFrozenInBackground settles, off the state poll, a sandbox whose machine
// the pool froze and that no longer reads paused (settleFrozen), unless
// something is already acting on it for the poll.
func (r *MachineSandboxRuntime) settleFrozenInBackground(ctx context.Context, logger *slog.Logger, sandboxID string) {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok || !record.Frozen {
		return
	}
	if _, busy := r.resuming.LoadOrStore(sandboxID, struct{}{}); busy {
		return
	}
	go func() {
		defer r.resuming.Delete(sandboxID)
		if err := r.settleFrozen(ctx, sandboxID); err != nil && ctx.Err() == nil {
			logger.Warn("settle a sandbox machine the pool froze", "sandboxId", sandboxID, "error", err)
		}
	}()
}

// settleFrozen settles, under the power lock, a machine the pool froze that
// something else changed (ADR 26-11-21-395 §4): one running again was thawed
// outside the pool (Archil resumes a paused sandbox for a request carrying its
// port token), and gets the after-thaw steps; one stopped is no longer
// frozen. One still paused is left suspended. It acts only on what the
// driver answers now, never on the state last seen, which is what a driver
// that cannot be asked leaves: settling a machine whose pause took effect
// while the driver did not answer would make it its provider's pause, which
// the state poll resumes.
func (r *MachineSandboxRuntime) settleFrozen(ctx context.Context, sandboxID string) error {
	unlock, err := r.lockPower(ctx, sandboxID, "freeze settle")
	if err != nil {
		return err
	}
	defer unlock()
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok || !record.Frozen {
		return err
	}
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return err
	}
	stateCtx, cancel := context.WithTimeout(ctx, machineStateReadTimeout)
	state := r.engine.State(stateCtx, inst)
	cancel()
	switch state {
	case engine.Running:
		slog.InfoContext(ctx, "a sandbox machine the pool froze runs again; running its after-thaw steps", "sandboxId", sandboxID)
		return r.thawedLocked(ctx, sandboxID, &record, time.Time{})
	case engine.Stopped:
		// Logged, since this trusts a stopped read from every driver, and
		// archil reads a sandbox it is resuming as stopped too: one cleared
		// here may run again in the boot it slept in, with no after-thaw
		// steps. After a confirmed power-down machineRecord.PoweredDown still
		// stands, and the start made for its wake hands the wake over
		// (#2518's third occurrence). After a suspend nothing makes those
		// steps up; what a settle should do with archil's read is #2618's.
		slog.InfoContext(ctx, "a sandbox machine the pool froze reads stopped; it is no longer frozen", "sandboxId", sandboxID)
		record.Frozen = false
		return r.writeMachineRecord(sandboxID, record)
	}
	return nil
}

// EnsureSandboxRunning starts a stopped sandbox on demand and returns once its
// agent answers; one running on a boot under way waits that boot out (ADR
// 0017 §12, ADR 26-10-12-711 §2).
//
// A sandbox the runtime last saw running, on no boot under way, whose machine
// the pool's own record says holds what it boots on now, is answered from
// that, with no power lock and no call to the driver: every request to a
// sandbox comes through here, and must not wait behind a create or a stop of
// it, nor on the driver's API (pool-agent/REVIEW.md, "Running is not
// ready"). Being seen running is a power state, which any poll sets, so it is
// never enough alone: a machine running with nothing placed in it is placed
// by the start below.
func (r *MachineSandboxRuntime) EnsureSandboxRunning(ctx context.Context, sandboxID string) error {
	if r.answersRunning(ctx, sandboxID) {
		return nil
	}
	for {
		booting, err := r.startUnlessRunning(ctx, sandboxID)
		if err != nil || !booting {
			return err
		}
		// Waited out with the lock released, then looked at again: a boot
		// can end without the sandbox up.
		if _, err := r.awaitBoot(ctx, sandboxID); err != nil {
			return err
		}
	}
}

// answersRunning reports whether a sandbox can be answered as running from
// what this runtime holds, the pool's records and what it last saw, with no
// lock and no call to the driver.
func (r *MachineSandboxRuntime) answersRunning(ctx context.Context, sandboxID string) bool {
	if status, ok := r.lastObserved(sandboxID); !ok || status != StatusRunning || r.SandboxBooting(sandboxID) || !r.hostsSandbox(sandboxID) || r.isArchived(sandboxID) {
		return false
	}
	// A lost root (RootLost) is no box, whatever its provider says of the
	// machine: archil can leave one running when the stop after its failed
	// start does not finish. The start below refuses it with ErrRootLost.
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil || !ok || record.Frozen || record.PoweredDown || record.RootLost {
		return false
	}
	// A create cut short may have left a machine running by the name that
	// is not the one the record names: a start settles it first (ADR
	// 26-12-09-772 §3), so a mark standing, or one that cannot be read, is
	// not answered from here.
	if begun, err := r.createBegun(sandboxID); err != nil || begun {
		return false
	}
	current, err := r.placementCurrent(ctx, sandboxID, record.Instance)
	return err == nil && current
}

// startUnlessRunning starts the sandbox unless it runs, under its power lock,
// and reports a run on a boot still under way.
func (r *MachineSandboxRuntime) startUnlessRunning(ctx context.Context, sandboxID string) (bool, error) {
	return runOp(ctx, &r.sandboxCore, opRun[bool]{
		id: sandboxID, kind: opEnsure,
		lock: func(ctx context.Context) (func(), error) { return r.lockPower(ctx, sandboxID, "start") },
		body: func(ctx context.Context) (bool, error) {
			stepCtx, endStep := requestBound(ctx)
			defer endStep()
			sb, err := r.powerTarget(stepCtx, sandboxID)
			if err != nil {
				return false, err
			}
			if sb.Status == StatusRunning {
				if r.SandboxBooting(sandboxID) {
					return true, nil
				}
				// One the pool froze, thawed outside it, is owed its after-thaw
				// steps, which the start below runs, and so is one the pool powered
				// down that runs in the boot it slept in (PoweredDown). One whose
				// root is lost runs no box, and the start refuses it
				// (startRefusal) rather than forwarding into a guest with no
				// init (#2613).
				record, _, err := r.readMachineRecord(sandboxID)
				if err != nil {
					return false, err
				}
				if !record.Frozen && !record.PoweredDown && !record.RootLost {
					if current, err := r.placementCurrent(stepCtx, sandboxID, sb.ID); err != nil || current {
						return false, err
					}
				}
			}
			return false, r.startLocked(ctx, sandboxID, time.Time{}, false)
		},
	})
}

// powerTarget is the machine a power operation acts on, and says why there is
// none: an archived sandbox, one whose tree is here and whose machine is not,
// or one this pool has never held.
func (r *MachineSandboxRuntime) powerTarget(ctx context.Context, sandboxID string) (*Sandbox, error) {
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return sb, err
	}
	switch {
	case r.isArchived(sandboxID):
		return nil, ErrArchived
	case r.hostsSandbox(sandboxID):
		return nil, ErrNoContainer
	}
	return nil, err
}

// startLocked boots the sandbox's machine, places what its agent boots on and
// starts the agent, wiring the running machine in place where it had booted
// on something else or on nothing placed (ADR 26-11-23-458) -- restarting it
// only where the agent placed cannot (place) -- then waits for the agent and
// delivers its runtime-config document
// (finishBoot). A machine the pool froze is thawed rather than booted (ADR
// 26-11-21-395 §5), and is then a running machine like any other: started
// already once what it boots on is placed. The caller holds the sandbox's
// power lock.
// wake is the scheduled wake's time, or zero for other starts. pollResume is
// the state poll's resume of a provider's pause (resumePaused), the one start
// nobody asked for: it is no use of the sandbox (pausedSleep).
func (r *MachineSandboxRuntime) startLocked(ctx context.Context, sandboxID string, wake time.Time, pollResume bool) (err error) {
	// Every way a start fails is logged here, its one exit, so a start never
	// fails unseen (#2276).
	defer func() {
		if err != nil {
			slog.WarnContext(ctx, "a sandbox machine's start failed", "sandboxId", sandboxID, "error", err)
		}
	}()
	// Every start that finishes has handed the sandbox its wakes: its boot,
	// a thaw's after-thaw steps, or the resumed call to an agent restarted
	// in place. One that fails leaves the record for the next start, and so
	// does the state poll's resume of it, paused with no freeze recorded,
	// that did not restart it (pausedSleep, keepPoweredDown). A start that
	// booted the machine clears it however it ends: the boot hands over the
	// wakes due itself, its handover going on detached when the start's
	// caller leaves (finishBoot), and the next start would otherwise tell
	// that boot it resumed.
	keepPoweredDown, booted := false, false
	defer func() {
		if booted || err == nil && !keepPoweredDown {
			if clearErr := r.clearPoweredDown(sandboxID); clearErr != nil {
				slog.WarnContext(ctx, "clear a started sandbox machine's record of its power-down", "sandboxId", sandboxID, "error", clearErr)
			}
		}
	}()
	// The steps before the boot are bound by the request that began an accepted
	// operation, as they were on its own context (ADR 26-12-12-825 §4).
	stepCtx, endStep := requestBound(ctx)
	defer endStep()
	if err := r.awaitSandboxMachine(stepCtx, sandboxID); err != nil {
		return err
	}
	// What a create cut short left by the machine's name is not this
	// sandbox's machine: it is made again before anything reads it (ADR
	// 26-12-09-772 §3). A sandbox with no record is left with none, and
	// answers ErrNoContainer below.
	if err := r.settleCutShortCreate(stepCtx, sandboxID); err != nil {
		return err
	}
	if err := r.finishSuspend(stepCtx, sandboxID); err != nil {
		return err
	}
	if err := r.harnessStartAllowed(sandboxID); err != nil {
		return err
	}
	if r.isArchived(sandboxID) {
		return ErrArchived
	}
	sb, err := r.powerTarget(stepCtx, sandboxID)
	if err != nil {
		return err
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoContainer
	}
	if err := startRefusal(sandboxID, record); err != nil {
		return err
	}
	// Kept for a machine that reads stopped here and is then found running
	// (bootMachine): the record's own is cleared below.
	wasFrozen := record.Frozen
	// What the start finds says what it does: boots a stopped machine,
	// resumes a paused or frozen one, or places what a running one boots on.
	// Logged before any of it, so a start that then fails says what it did.
	slog.InfoContext(ctx, "starting sandbox machine", "sandboxId", sandboxID, "status", sb.Status, "frozen", record.Frozen, "poweredDown", record.PoweredDown)
	// One the pool froze that runs again was thawed outside it, and is owed
	// its after-thaw steps; one stopped since is no longer frozen. One still
	// frozen is resumed below, as one its provider paused is.
	switch {
	case record.Frozen && sb.Status == StatusRunning:
		if err := r.thawedLocked(ctx, sandboxID, &record, wake); err != nil {
			return err
		}
	case record.Frozen && sb.Status != StatusSuspended:
		record.Frozen = false
		if err := r.writeMachineRecord(sandboxID, record); err != nil {
			return err
		}
	}
	// A running machine is started already only once what it boots on is
	// placed in it: one its create made running (ensureInstance), or one
	// whose start stopped short of that — the pool agent gone mid-start, or
	// the stop after a failed placement failing too — runs with no agent,
	// and is placed now. A paused machine, one its provider paused (StatusPaused) or
	// one the pool froze (StatusSuspended, ADR 26-11-21-395 §5), is resumed
	// (resumeLocked), and is then a running one.
	running := sb.Status == StatusRunning
	resumed := false
	// thawed is a machine the pool froze, resumed here onto a placement
	// that moved while it was frozen: its agent is told it resumed once it
	// answers on what was placed (below).
	thawed := false
	if sb.Status == StatusPaused || sb.Status == StatusSuspended {
		if err := r.resumeLocked(stepCtx, sandboxID, record); err != nil {
			// A resume that found the root lost has recorded it: booting the
			// same root again would wait out another launch, and writing back
			// the record read before the resume would clear RootLost (#2613).
			if errors.Is(err, ErrRootLost) {
				return err
			}
			// A resume that left the machine stopped (its host restarted,
			// its provider expired the pause, or the engine stopped what it
			// could not finish resuming) has lost what the pause kept: it
			// boots fresh, as a slept machine did before a sleep froze one.
			// One still paused stays so, its memory kept for a start that
			// resumes it: disco-vm cannot stop a paused machine it cannot
			// resume (disco-vm ADR 26-11-21-438 §6).
			inst, instErr := r.instance(stepCtx, sandboxID)
			if instErr != nil {
				return err
			}
			stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineStateReadTimeout)
			state := r.engine.State(stateCtx, inst)
			cancel()
			if state != engine.Stopped {
				return err
			}
			slog.WarnContext(ctx, "a paused sandbox machine did not resume and is stopped; booting it fresh", "sandboxId", sandboxID, "error", err)
			if record.Frozen {
				record.Frozen = false
				if err := r.writeMachineRecord(sandboxID, record); err != nil {
					return err
				}
			}
		} else {
			running, resumed = true, true
		}
	}
	// A paused machine the pool powered down with no freeze recorded reads
	// as its provider's pause (StatusPaused): its freeze timed out, or the
	// state poll cleared it on a stopped read, and the pause took effect
	// after. The state poll resumes it (resumePaused, #2585), and that
	// resume, which nobody asked for, gets its document alone, as a
	// provider's pause does (ADR 26-11-21-395 §4): nothing tells its guest
	// it resumed, the record stays, and the start made for its wake hands
	// the wake over (#2518's fourth and fifth occurrences). Told then, with
	// no wake, the guest would set aside only the wakes due by then, and the
	// wake's start would find nothing owed. A use is a start like any other,
	// which ends the sleep (ADR 26-10-16-337 §7).
	pausedSleep := pollResume && resumed && record.PoweredDown && !record.Frozen
	if running {
		current, err := r.placementCurrent(context.WithoutCancel(ctx), sandboxID, sb.ID)
		if err != nil || current {
			// Running on its placement, the machine holds any imported tree
			// placed in it, whose start may have ended before settling it.
			if err == nil {
				if err := r.settleImportedTree(sandboxID); err != nil {
					slog.WarnContext(ctx, "settle a sandbox's imported tree placed in its machine", "sandboxId", sandboxID, "error", err)
				}
			}
			if err != nil {
				return err
			}
			// The pool's own freeze is thawed with the after-thaw steps
			// (afterThaw), and so is a paused machine the pool powered
			// down, whose freeze the pool did not record, unless the state
			// poll resumed it, which holds it for its wake (pausedSleep). One it powered
			// down that this start finds running was left in the boot it
			// slept in by its freeze or its stop, and this start is its
			// wake (PoweredDown): it is told it resumed, but no run of this
			// pool's begins, so it is not recorded as one (tellThawed). A
			// provider's pause gets its document alone.
			switch {
			case pausedSleep:
				keepPoweredDown = true
				r.deliverAfterResume(ctx, sandboxID)
			case resumed && (record.Frozen || record.PoweredDown):
				return r.thawedLocked(ctx, sandboxID, &record, wake)
			case record.PoweredDown:
				r.tellThawed(ctx, sandboxID, wake)
			case resumed:
				r.deliverAfterResume(ctx, sandboxID)
			}
			return nil
		}
		// Placed onto what moved, a frozen machine is no longer frozen: its
		// agent is restarted onto the placement in place (ADR 26-11-23-458
		// §4), and told it resumed once it answers, which hands over the
		// wakes due as the thaw would have. So is one the pool powered down
		// that runs in the boot it slept in (PoweredDown). On §6's path the
		// machine is restarted instead, and its boot hands them over.
		if record.Frozen {
			record.Frozen = false
			if err := r.writeMachineRecord(sandboxID, record); err != nil {
				return err
			}
			thawed = true
		}
		if record.PoweredDown && !pausedSleep {
			thawed = true
		}
		if record.Started {
			slog.InfoContext(ctx, "placing what a running sandbox machine boots on, which its start did not finish", "sandboxId", sandboxID)
		} else {
			// Made running by its create (ensureInstance), and placed now.
			slog.DebugContext(ctx, "placing what a sandbox machine made running boots on", "sandboxId", sandboxID)
		}
	}
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return err
	}
	r.publishSandboxState(ctx, sandboxID, StateStarting, record.startedFrom())
	r.endpoints.Delete(sandboxID)
	boot := r.beginBoot(sandboxID)
	started := running
	fail := func(err error) error {
		// Not answered running from what was seen until a start finishes.
		r.observed.Delete(sandboxID)
		// A machine left running with nothing placed, or a placement cut
		// short, would read as running to every start after, which places
		// nothing in a running machine: it is stopped, so the next start
		// places it again. Detached, since the caller going away is one way
		// to get here.
		if started {
			stopCtx, cancel := context.WithTimeout(detach(ctx), machineStopTimeout+time.Minute)
			if stopErr := r.stopMachine(stopCtx, sandboxID); stopErr != nil {
				slog.WarnContext(stopCtx, "stop a sandbox machine whose start failed", "sandboxId", sandboxID, "error", stopErr)
			}
			cancel()
		}
		// A machine still paused is reported as such, not stopped
		// (StatusPaused).
		state := StateStopped
		if r.engine.State(context.WithoutCancel(ctx), inst) == engine.Paused {
			state = stateFromStatus(StatusPaused)
		}
		r.publishSandboxState(ctx, sandboxID, state, record.startedFrom())
		r.endBoot(sandboxID, boot, err)
		return err
	}
	// A machine made from a snapshot whose agent does not come up on its
	// first start blames the snapshot (ADR 26-11-03-986 §6): one never
	// started before this start, whose agent has never answered. A machine
	// started before may have answered unseen (its start cut short after the
	// boot, the pool agent gone), and then holds the sandbox's work on its
	// root.
	fromSnapshot := record.Snapshot != "" && !r.snapshotProven(sandboxID)
	firstFromSnapshot := fromSnapshot && !record.Started
	r.publishSandboxPhase(ctx, sandboxID, PhaseStartingContainer)
	if !running {
		foundRunning, err := r.bootMachine(ctx, inst)
		if err != nil {
			// A start that fails part way may leave the machine up, in a
			// boot of its own.
			started = r.engine.State(context.WithoutCancel(ctx), inst) == engine.Running
			booted = started
			return fail(r.machineStartFailed(ctx, sandboxID, fmt.Errorf("start sandbox %s's machine: %w", sandboxID, err)))
		}
		started, booted = true, !foundRunning
		if foundRunning {
			// The machine read stopped above but is running, in the boot it
			// had before this start. It is treated as if it had read running
			// from the beginning: it is placed, and its agent is told it
			// resumed if the pool froze it or powered it down. The state
			// poll's start is the exception, as above: a power-down with no
			// freeze recorded is kept for the start made for its wake.
			slog.InfoContext(ctx, "a sandbox machine that read stopped is running; placing what it boots on", "sandboxId", sandboxID)
			running = true
			pausedSleep = pollResume && record.PoweredDown && !wasFrozen
			thawed = wasFrozen || record.PoweredDown && !pausedSleep
		}
	}
	if !record.Started {
		record.Started = true
		if err := r.writeMachineRecord(sandboxID, record); err != nil {
			return fail(err)
		}
	}
	r.observe(sandboxID, StatusRunning)
	var pending *placedRecord
	moved, _, err := r.place(ctx, sandboxID, inst, record, notRestarted)
	if err != nil {
		return fail(err)
	}
	if moved {
		// The agent placed cannot wire the running machine in place (ADR
		// 26-11-23-458 §6): restarted, it boots on what was placed now, its
		// volumes wired before anything else starts, as a container placed
		// before its start does (ADR 26-11-02-023 §3).
		slog.InfoContext(ctx, "restarting a sandbox machine onto what was placed in it", "sandboxId", sandboxID)
		after := restartedInOrder
		forced, err := r.powerOff(ctx, sandboxID, inst)
		if err != nil {
			return fail(fmt.Errorf("restart sandbox %s's machine: %w", sandboxID, err))
		}
		if forced {
			after = restartedForced
		}
		foundRunning, err := r.bootMachine(ctx, inst)
		if err != nil {
			started = r.engine.State(context.WithoutCancel(ctx), inst) == engine.Running
			booted = started
			return fail(r.machineStartFailed(ctx, sandboxID, fmt.Errorf("restart sandbox %s's machine: %w", sandboxID, err)))
		}
		if foundRunning {
			// Its stop never took, so it has not booted on what was placed,
			// which this agent cannot wire in place: nothing to carry on to.
			return fail(outcomeUnknown(fmt.Errorf("restart sandbox %s's machine: its stop was reported done, but it is still running", sandboxID)))
		}
		booted = true
		r.endpoints.Delete(sandboxID)
		if _, pending, err = r.place(ctx, sandboxID, inst, record, after); err != nil {
			return fail(err)
		}
	}
	// Restarted, it boots, and its boot hands over the wakes due.
	keepPoweredDown = pausedSleep && !moved
	r.publishSandboxPhase(ctx, sandboxID, PhaseWaitingForAgent)
	// A machine that was running and placed in place, not restarted, was not
	// booted: its agent restarted under a harness that kept running, which
	// takes no handover, so it is not told it was woken. A frozen one is told
	// it resumed instead (below).
	bootWake := wake
	if running && !moved {
		bootWake = time.Time{}
	}
	if err := r.finishBoot(ctx, sandboxID, boot, bootWake); err != nil {
		if ctx.Err() == nil && errors.Is(err, errAgentNeverUp) {
			if firstFromSnapshot {
				return r.remakeFresh(ctx, sandboxID, record.Snapshot, err, wake)
			}
		}
		return err
	}
	if pending != nil {
		if err := r.recordForcedPlacement(ctx, sandboxID, *pending); err != nil {
			return err
		}
	}
	// Its agent answered on an imported tree placed in it: the pool's copy
	// goes. Not the start's to fail: the staged copy stays, and the next
	// start settles it.
	if err := r.settleImportedTree(sandboxID); err != nil {
		slog.WarnContext(ctx, "settle a sandbox's imported tree placed in its machine", "sandboxId", sandboxID, "error", err)
	}
	if thawed && !moved {
		// A restarted agent hands over nothing within a boot (its handover
		// marker is this boot's); the thaw's news does. Detached, and not the
		// start's to fail, as afterThaw's is not.
		if err := r.tellResumed(context.WithoutCancel(ctx), sandboxID, wake); err != nil {
			slog.WarnContext(ctx, "tell a thawed sandbox placed in place that it resumed", "sandboxId", sandboxID, "error", err)
		}
	}
	return nil
}

// resumeLocked resumes a paused machine, one its provider paused
// (StatusPaused; Archil at a sandbox's session limit) or one the pool froze
// (StatusSuspended), through the engine's Start, which boots nothing: its
// guest, its memory and its agent carry on as they were (disco-vm ADR
// 26-11-21-438 §5). It is the one resume. The caller, startLocked, then runs
// what the pause owes where the machine holds what it boots on now (a
// provider's pause its runtime-config document, deliverAfterResume; the
// pool's freeze its after-thaw steps, thawedLocked), and otherwise places it
// as a running machine, its agent restarted onto what moved while it was
// paused (ADR 26-11-23-458 §4). A
// resume that fails reports the machine as the driver has it, unless the
// machine runs: then something else resumed it in between (Archil, for a
// request with its port token), and it is resumed. The caller holds the
// sandbox's power lock.
func (r *MachineSandboxRuntime) resumeLocked(ctx context.Context, sandboxID string, record machineRecord) error {
	if err := r.awaitSandboxMachine(ctx, sandboxID); err != nil {
		return err
	}
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return err
	}
	r.publishSandboxState(ctx, sandboxID, StateStarting, record.startedFrom())
	r.endpoints.Delete(sandboxID)
	// Detached, bounded by the start's own timeout: a resume cut short by its
	// caller leaving (a request's context on use) is stopped by the engine,
	// losing the memory the pause kept.
	if err := r.engine.Start(context.WithoutCancel(ctx), inst, engine.StartOptions{Timeout: machineStartTimeout}); err != nil {
		// A guest with no service to run its init is a lost root whatever
		// the machine reads after: archil can leave it running when the stop
		// after its failed check does not finish, and read as resumed by
		// something else, nothing would record it (#2613).
		initMissing := errors.Is(err, machine.ErrGuestInitMissing)
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineStateReadTimeout)
		status, statusErr := r.status(statusCtx, sandboxID, inst, record)
		cancel()
		if !initMissing && statusErr == nil && status == StatusRunning {
			slog.InfoContext(ctx, "a paused sandbox machine was resumed by something else as the pool resumed it", "sandboxId", sandboxID, "error", err)
			r.publishSandboxState(ctx, sandboxID, StateRunning, record.startedFrom())
			return nil
		}
		if statusErr == nil {
			r.publishSandboxState(ctx, sandboxID, stateFromStatus(status), record.startedFrom())
		}
		return r.machineStartFailed(ctx, sandboxID, fmt.Errorf("resume sandbox %s's machine: %w", sandboxID, err))
	}
	r.observe(sandboxID, StatusRunning)
	r.publishSandboxState(ctx, sandboxID, StateRunning, record.startedFrom())
	return nil
}

// deliverAfterResume delivers the runtime-config document to a sandbox whose
// machine was resumed from its provider's pause, as a boot's wait does, since
// what the pool holds for it may have moved while it was paused. Its agent is
// not told it resumed (autostop/resumed): that sets aside the wakes now due
// and the next start's notes, which is what a thaw of the pool's own freeze
// means (ADR 26-10-16-420 §4), and a provider's pause was neither a sleep nor
// a start, so a wake due across it is still owed. Detached from the caller;
// a failure is logged, and the next start delivers again.
func (r *MachineSandboxRuntime) deliverAfterResume(ctx context.Context, sandboxID string) {
	ctx = context.WithoutCancel(ctx)
	slog.InfoContext(ctx, "resumed a sandbox machine its provider paused", "sandboxId", sandboxID)
	if err := logRuntimeConfigFailure(ctx, sandboxID, r.deliverRuntimeConfig(ctx, sandboxID, nil)); err != nil {
		slog.WarnContext(ctx, "deliver runtime config to a resumed sandbox machine", "sandboxId", sandboxID, "error", err)
	}
}

// recordForcedPlacement records a placement a machine was forced off on its
// way to booting on, now that its agent has answered, once that agent says it
// runs from the layer placed. The copy of a new layer made before the stop may
// not have reached the machine's disk, and an older agent still on it — the
// layer it held before, or a snapshot's — answers then, naming its own:
// recorded, every later start would skip the layer and start no agent.
// Unrecorded, the running machine's placement is not current
// (answersRunning), so its next request places the layer again and restarts
// it onto it.
//
// An agent that names no layer — one too old to say — or a health read that
// fails says nothing of which agent runs. Where the instance held no other
// layer by the pool's record — a first placement, or a move of its pins or
// bootstrap alone — the answer the boot's wait saw proves the layer anyway,
// since a lost copy would have left no agent to give it, and it is recorded;
// so a machine whose agent is too old to name its layer is not restarted at
// every request. On a move from another layer it proves nothing, and the
// placement is left unrecorded: not knowing costs one restart rather than a
// record that may be false. The caller holds the sandbox's power lock.
func (r *MachineSandboxRuntime) recordForcedPlacement(ctx context.Context, sandboxID string, placement placedRecord) error {
	before, had, err := r.readPlaced(sandboxID)
	if err != nil {
		return err
	}
	moved := had && before.Container == placement.Container && before.Layer != placement.Layer
	dial, err := r.SandboxDialer(ctx, sandboxID, SandboxAgentPort)
	var health agentlayer.Health
	if err == nil {
		health, err = sandboxAgentHealth(ctx, dial)
	}
	switch {
	case err == nil && health.Layer == placement.Layer:
	case err == nil && health.Layer != "":
		slog.WarnContext(ctx, "a sandbox machine forced off on its way to an agent layer runs another; it is placed again at its next request",
			"sandboxId", sandboxID, "placed", placement.Layer, "running", health.Layer)
		return nil
	case moved:
		slog.WarnContext(ctx, "a sandbox machine forced off on its way to a new agent layer does not say which it runs; it is placed again at its next request",
			"sandboxId", sandboxID, "placed", placement.Layer, "error", err)
		return nil
	}
	return r.writePlaced(sandboxID, placement)
}

// remakeFresh makes again, fresh from the driver's base, a sandbox's machine
// made from the snapshot keyed key whose agent never came up on its first
// start, and starts it (ADR 26-11-03-986 §6). The snapshot is dropped first,
// so no create after this one is made from it. The machine held nothing of
// the sandbox's yet: it had never run its agent. The caller holds the
// sandbox's power lock.
func (r *MachineSandboxRuntime) remakeFresh(ctx context.Context, sandboxID, key string, cause error, wake time.Time) error {
	slog.WarnContext(ctx, "a sandbox machine made from a snapshot did not come up; dropping the snapshot and making the machine fresh",
		"sandboxId", sandboxID, "snapshot", snapshotMachineName(key), "error", cause)
	// Its plan is read before the record goes, so the failure reports it.
	var plan *SnapshotPlanName
	if record, ok, err := r.readSnapshotRecord(key); err == nil && ok {
		plan = record.Plan
	}
	if err := r.dropSnapshot(ctx, key); err != nil {
		slog.WarnContext(ctx, "drop a snapshot whose sandbox did not come up", "snapshot", snapshotMachineName(key), "error", err)
	}
	// The plan waits before it is built again, as a failed build's does: a
	// snapshot rebuilt at once would likely fail its next sandbox the same.
	// It is reported as a failed plan, with why (ADR 26-11-17-316 §2).
	reason := fmt.Sprintf("a sandbox machine made from it did not come up: %v", cause)
	if err := r.recordSnapshotFailure(key, time.Now(), reason, plan, nil); err != nil {
		slog.WarnContext(ctx, "record a snapshot whose sandbox did not come up", "snapshot", snapshotMachineName(key), "error", err)
	}
	if err := r.remakeMachine(ctx, sandboxID); err != nil {
		return errors.Join(cause, err)
	}
	return r.startLocked(ctx, sandboxID, wake, false)
}

// stopLocked shuts the sandbox's machine down, a frozen one too, which the
// engine resumes to shut down in order. The caller holds the sandbox's power
// lock.
func (r *MachineSandboxRuntime) stopLocked(ctx context.Context, sandboxID string) error {
	if err := r.finishSuspend(ctx, sandboxID); err != nil {
		return err
	}
	sb, err := r.powerTarget(ctx, sandboxID)
	if err != nil {
		return err
	}
	r.publishSandboxState(ctx, sandboxID, StateStopping, sb.StartedFrom)
	return r.stopMachine(ctx, sandboxID)
}

// powerOff has the driver stop the sandbox's machine. Every stop of a
// sandbox's machine goes through it. It returns nil when the driver reports
// the stop done and the machine does not then read running or paused, or when
// the driver's stop failed and a read proves the machine stopped, which forced
// reports. Any other stop returns an error marked outcomeUnknown (ADR
// 26-12-12-853 §1), except that a stop the driver does not support returns the
// driver's own error.
//
// A nil return is not proof on every driver. Archil answers that a machine is not running while it is still stopping that
// machine, and engine.Stop reports that answer as a finished stop. powerOff
// accepts it too, because the driver does not say whether the machine is
// stopping or stopped. Which answers prove a stop on each driver is #2476's to
// decide. The caller holds the sandbox's power lock.
func (r *MachineSandboxRuntime) powerOff(ctx context.Context, sandboxID string, inst machine.Instance) (forced bool, err error) {
	err = r.driveDown(ctx, inst.Name, "stop", func(ctx context.Context) error {
		return r.engine.Stop(ctx, inst, machineStopTimeout)
	})
	switch {
	case err == nil:
		return false, r.stopContradicted(ctx, sandboxID, inst)
	case r.stopConfirmed(ctx, inst):
		return true, nil
	case errors.Is(err, machine.ErrUnsupported):
		return false, err
	}
	// A driver's stop that failed leaves the machine as it was when it gave
	// up, which may yet be off.
	return false, outcomeUnknown(err)
}

// startWatch is a driver that notes whether it was asked to start a machine.
type startWatch struct {
	machine.Driver
	asked bool
}

func (d *startWatch) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	d.asked = true
	return d.Driver.Start(ctx, inst, opts)
}

// bootMachine starts the machine. If the machine is already running, it starts
// nothing and reports foundRunning. engine.Start returns an error with no
// sentinel for a running machine, before it asks the driver to start anything.
// So the machine was already running if the driver was not asked and the machine
// reads running. If the driver was asked, the boot failed, and a machine that
// reads running may be running in that boot. The state alone cannot tell the two
// apart.
func (r *MachineSandboxRuntime) bootMachine(ctx context.Context, inst machine.Instance) (foundRunning bool, err error) {
	watch := &startWatch{Driver: r.engine.Driver}
	watched := *r.engine
	watched.Driver = watch
	err = watched.Start(ctx, inst, engine.StartOptions{Timeout: machineStartTimeout})
	if err == nil || watch.asked {
		return false, err
	}
	stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineStateReadTimeout)
	defer cancel()
	if r.engine.State(stateCtx, inst) != engine.Running {
		return false, err
	}
	slog.InfoContext(ctx, "the engine did not start a machine that is already running", "machine", inst.Name, "error", err)
	return true, nil
}

// stopConfirmed reports whether a machine whose driver's stop returned an
// error is stopped all the same: forced off after its orderly shutdown timed
// out, which disco-vm returns as an error too. Only a read of stopped can say
// so, and only where that read proves it (stoppedReadProves). A stop whose
// caller has gone, abandoned or not, confirms nothing by a read under the
// same context: a driver may answer a canceled read with what it last knew.
func (r *MachineSandboxRuntime) stopConfirmed(ctx context.Context, inst machine.Instance) bool {
	return ctx.Err() == nil && stoppedReadProves(r.engine.Driver.Name()) && r.engine.State(ctx, inst) == engine.Stopped
}

// stopContradicted reads the state of a machine whose driver's stop returned
// no error, and returns an error whose outcome is unknown when the machine
// reads running or paused. engine.Stop returns nil without stopping anything
// when the driver answers that the machine is not running, as archil answered
// for a sandbox whose pause was still pending (#2518), and recorded stopped,
// such a machine would read as one its next start boots. A read that fails
// says nothing against the driver, and the stop stands. On archil, which reads
// a pending sandbox as stopped, this catches only a machine that runs again
// already; the next start's handover (machineRecord.PoweredDown) covers the
// rest.
func (r *MachineSandboxRuntime) stopContradicted(ctx context.Context, sandboxID string, inst machine.Instance) error {
	stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineStateReadTimeout)
	state := r.engine.State(stateCtx, inst)
	cancel()
	if state != engine.Running && state != engine.Paused {
		return nil
	}
	slog.WarnContext(ctx, "a sandbox machine's stop reported success, but the machine is not stopped", "sandboxId", sandboxID, "state", state)
	return outcomeUnknown(fmt.Errorf("the driver reported it stopped, but it reads %s", state))
}

// stoppedReadProves reports whether a driver's read of stopped proves a
// machine whose stop failed is off (ADR 26-12-12-853 §1). Only the drivers
// whose read is the host's own view of the machine's process or container do:
// libkrun, vz, disco-vm's docker and its fake. Any other is not trusted until
// shown to read stopped only for a stopped machine (#2476): archil folds a
// sandbox stuck in stopping, and every status but running and paused, into
// stopped, boxd and hcs are treated the same, and a served driver reports
// whatever name its server gives.
func stoppedReadProves(driver string) bool {
	switch driver {
	case "libkrun", "vz", "docker", "fake":
		return true
	}
	return false
}

// stopMachine shuts the machine down in order, forcing it off after
// machineStopTimeout, and reports it stopped. Forced off is still off. A
// machine the pool froze is frozen no longer. The driver's stop is abandoned
// if ctx ends first (driveDown); one still running from an earlier stop is
// waited for, unless the machine already reads stopped by a read that proves
// it (offUnderAbandoned, ADR 26-12-02-430 §2).
func (r *MachineSandboxRuntime) stopMachine(ctx context.Context, sandboxID string) error {
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return err
	}
	r.endpoints.Delete(sandboxID)
	if !r.offUnderAbandoned(ctx, inst) {
		if _, err := r.powerOff(ctx, sandboxID, inst); err != nil {
			return fmt.Errorf("stop sandbox %s's machine: %w", sandboxID, err)
		}
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if ok && record.Frozen {
		record.Frozen = false
		if err := r.writeMachineRecord(sandboxID, record); err != nil {
			return err
		}
	}
	status := StatusStopped
	if !record.Started {
		status = StatusCreated
	}
	var from *StartedFrom
	if ok {
		from = record.startedFrom()
	}
	r.observe(sandboxID, status)
	r.publishSandboxState(ctx, sandboxID, StateStopped, from)
	return nil
}
