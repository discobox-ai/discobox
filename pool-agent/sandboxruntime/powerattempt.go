package sandboxruntime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// The kinds of power operation a diagnostic snapshot names
// (ADR 26-12-12-243 §1), beside those runOp accepts (opKind).
const (
	powerStop      = "stop"
	powerSuspend   = "suspend"
	powerPowerDown = "power-down"
	powerArchive   = "archive"
	powerRemoval   = "removal"
)

// The steps of a power operation that are no phase of its progress
// (publishSandboxPhase), as a diagnostic snapshot names them.
const (
	stepFreezing      = "freezing"
	stepResuming      = "resuming"
	stepPlacingAgent  = "placing_agent"
	stepRestartingBox = "restarting_container"
	stepStopping      = "stopping_container"
	stepRemoving      = "removing_container"
	// stepCleaningUp is what follows once the container or machine is down:
	// the pool's own records and files of the sandbox.
	stepCleaningUp = "cleaning_up"
)

// Trigger is what a power operation was made for (ADR 26-12-12-243 §3).
type Trigger string

const (
	// TriggerReconcile is the control plane converging the sandbox: a create,
	// an archive or a removal.
	TriggerReconcile Trigger = "reconcile"
	// TriggerInstruction is an explicit start, stop, restart or suspend.
	TriggerInstruction Trigger = "instruction"
	// TriggerUse is the control plane needing the sandbox up for an action.
	TriggerUse Trigger = "use"
	// TriggerWake is a start made for a wake the sandbox asked for.
	TriggerWake Trigger = "wake"
	// TriggerPowerDown is the sandbox's own request to go down.
	TriggerPowerDown Trigger = "power-down"
	// TriggerStartOnUse is a request to a stopped sandbox starting it.
	TriggerStartOnUse Trigger = "start-on-use"
	// triggerProviderPause is the state poll resuming a machine its provider
	// paused.
	triggerProviderPause Trigger = "provider-pause"
	// triggerReaper is the pool removing a sandbox the control plane no
	// longer holds.
	triggerReaper Trigger = "reaper"
)

type triggerKey struct{}

// WithTrigger is ctx for a power operation made for trigger, in place of the
// one its kind has by default.
func WithTrigger(ctx context.Context, trigger Trigger) context.Context {
	return context.WithValue(ctx, triggerKey{}, trigger)
}

func triggerOf(ctx context.Context, otherwise Trigger) Trigger {
	if trigger, ok := ctx.Value(triggerKey{}).(Trigger); ok {
		return trigger
	}
	return otherwise
}

// removalTrigger is what a removal was made for: a delete, which purges the
// sandbox's audit trail, or a reaper.
func removalTrigger(purge bool) Trigger {
	if purge {
		return TriggerReconcile
	}
	return triggerReaper
}

// startTrigger is what an explicit start was made for.
func startTrigger(req *workerapimodel.PoolSandboxOperationRequest) Trigger {
	if !startWake(req).IsZero() {
		return TriggerWake
	}
	return TriggerInstruction
}

// powerAttempt is one power operation, from taking its sandbox's power lock to
// its outcome: what a diagnostic snapshot of it is made from. It is carried by
// the operation's context (attemptFrom), so each step notes itself where it
// runs. Its methods are safe on nil, which is what a holder of the power lock
// that is no power operation has.
type powerAttempt struct {
	core      *sandboxCore
	sandboxID string
	kind      string
	trigger   Trigger
	hold      *powerHold
	began     time.Time
	// ctx is the operation's, for its values alone.
	ctx context.Context
	// running is the context the operation's steps run under: its request's, or
	// the agent's own for one runOp accepted. That it ended says the operation
	// may have been cut (classify).
	running context.Context

	// id is the operation's ID. It is for diagnosis alone: nothing is keyed
	// on it.
	id string

	mu    sync.Mutex
	steps []sandboxdiagnostic.Step
	// failedStep is the step the operation failed at, set by a failure that
	// goes on to clean up in steps of its own.
	failedStep string
	// broughtUp is that the operation booted or resumed the sandbox.
	broughtUp bool
	// stopping is that a power-down went on to its stop, whose outcome is
	// then the power-down's.
	stopping bool
	// abandoned are the driver calls the operation stopped waiting for.
	abandoned []*abandonedCall
	// refusesStartsAfter is that the operation recorded what refuses every
	// later start: the guest needing a repair (recordGuestInitFailure), or
	// the root lost (recordRootLost).
	refusesStartsAfter bool
	// keepsRefusal is that the operation's snapshot is kept with that
	// record: set with refusesStartsAfter, and by a start refused for a
	// record that has no snapshot to name (startRefusal).
	keepsRefusal bool
}

type attemptKey struct{}

// attemptFrom is the power operation ctx belongs to, or nil.
func attemptFrom(ctx context.Context) *powerAttempt {
	attempt, _ := ctx.Value(attemptKey{}).(*powerAttempt)
	return attempt
}

// withoutAttempt is ctx for work that runs beside the operation ctx belongs to,
// whose progress is not one of its steps.
func withoutAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, attemptKey{}, (*powerAttempt)(nil))
}

// beginPower waits, until ctx ends, to hold sandboxID's power lock for a power
// operation that runs on its request's context (a stop, archive, removal,
// suspend or power-down), and returns the operation and the context its steps
// run under. Its caller ends it (end) whatever happens, which lets go of the
// lock. The other power operations are accepted by runOp.
func (r *sandboxCore) beginPower(ctx context.Context, sandboxID, kind string, trigger Trigger) (context.Context, *powerAttempt, error) {
	hold, err := r.takePowerOp(ctx, sandboxID, kind)
	if err != nil {
		return nil, nil, err
	}
	ctx, attempt := r.newAttempt(ctx, hold, kind, trigger)
	return ctx, attempt, nil
}

// newAttempt is the power operation that begins as hold's holder is accepted,
// and the context its steps run under. The lock's holder record names it from
// here on. trigger is what operations of its kind are made for unless ctx
// says otherwise (WithTrigger).
func (r *sandboxCore) newAttempt(ctx context.Context, hold *powerHold, kind string, trigger Trigger) (context.Context, *powerAttempt) {
	began := time.Now()
	attempt := &powerAttempt{
		core: r, sandboxID: hold.sandboxID, kind: kind, trigger: triggerOf(ctx, trigger), hold: hold, began: began,
		ctx: detach(ctx), running: ctx, id: sandboxdiagnostic.NewID(began),
	}
	hold.note(attempt.id)
	return context.WithValue(ctx, attemptKey{}, attempt), attempt
}

// step notes that the operation went on to the step named name, which ends the
// one before it. The step it is already on is the same step restated. window
// bounds it when it is not zero.
func (a *powerAttempt) step(name string, window time.Duration) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UTC()
	if last := len(a.steps) - 1; last >= 0 {
		if a.steps[last].Name == name && a.steps[last].Ended == nil {
			if window > 0 {
				a.steps[last].Window, a.steps[last].WindowSeconds = sandboxdiagnostic.WindowFixed, int64(window/time.Second)
			}
			return
		}
		a.endStep(now)
	}
	step := sandboxdiagnostic.Step{Name: name, Began: now}
	if window > 0 {
		step.Window, step.WindowSeconds = sandboxdiagnostic.WindowFixed, int64(window/time.Second)
	}
	a.steps = append(a.steps, step)
}

// endStep ends the step the operation is on. The caller holds mu.
func (a *powerAttempt) endStep(at time.Time) {
	if last := len(a.steps) - 1; last >= 0 && a.steps[last].Ended == nil {
		a.steps[last].Ended = &at
	}
}

// heard notes what a step is watched by: its activity, which ends the step
// once it is silent for silence, and the ceiling nothing extends.
func (a *powerAttempt) heard(silence, ceiling time.Duration, said activitySeen) {
	if a == nil || !said.judged {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	last := len(a.steps) - 1
	if last < 0 {
		return
	}
	moved := said.last.UTC()
	step := &a.steps[last]
	step.Window, step.WindowSeconds, step.CeilingSeconds = sandboxdiagnostic.WindowSilence, int64(silence/time.Second), int64(ceiling/time.Second)
	step.Signals = []sandboxdiagnostic.Signal{{Name: "output", Value: said.line, MovedAt: &moved}}
}

// failed keeps the step the operation is on as the one it failed at, whatever
// steps its cleanup goes through.
func (a *powerAttempt) failed() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failedStep == "" && len(a.steps) > 0 {
		a.failedStep = a.steps[len(a.steps)-1].Name
	}
}

// cameUp notes that the operation booted or resumed the sandbox.
func (a *powerAttempt) cameUp() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.broughtUp = true
}

// goesToStop notes that a power-down goes on to its stop.
func (a *powerAttempt) goesToStop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopping = true
}

// abandons notes a driver call the operation stopped waiting for, which is
// told the operation's snapshot once it has one.
func (a *powerAttempt) abandons(call *abandonedCall) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.abandoned = append(a.abandoned, call)
}

// refusesStarts notes that the operation recorded what refuses every later
// start of the sandbox.
func (a *powerAttempt) refusesStarts() {
	a.keepRefusalSnapshot()
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refusesStartsAfter = true
}

// keepRefusalSnapshot notes that the operation's snapshot is kept with the
// record that refuses the sandbox's starts.
func (a *powerAttempt) keepRefusalSnapshot() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.keepsRefusal = true
}

// end is the operation's outcome: settle, and the power lock let go of.
func (a *powerAttempt) end(err error) error {
	letGo, err := a.settle(err)
	letGo()
	return err
}

// settle decides what an operation that ended with err leaves (ADR
// 26-12-12-243 §1): a diagnostic snapshot of a failure or a stall, an earlier
// one it names, or neither. It returns what lets go of the power lock, at once
// or once the snapshot is taken, and err naming the snapshot. The caller calls
// letGo whatever happens, after it has recorded the outcome (runOp).
func (a *powerAttempt) settle(err error) (letGo func(), _ error) {
	if err == nil {
		a.mu.Lock()
		broughtUp := a.broughtUp
		a.mu.Unlock()
		if broughtUp {
			a.core.closeStreak(a.sandboxID)
		}
		return a.hold.release, nil
	}
	err = a.classify(err)
	outcome, snapshot := a.outcomeOf(err)
	if !snapshot {
		return a.hold.release, withDiagnostic(err, earlierDiagnostic(err))
	}
	id, letGo := a.core.diagnose(a, err, outcome)
	return letGo, withDiagnostic(err, id)
}

// classify is err as PowerOutcome has it, and stalled too when the context the
// operation ran under ended, unless err answers the operation: its request
// going away, or the agent's exit, leaves its outcome unknown (ADR
// 26-12-12-853 §1, 825 §4). A suspend, and a power-down before its stop, have
// no such outcome and are left as they are (853 §2).
func (a *powerAttempt) classify(err error) error {
	a.mu.Lock()
	stopping := a.stopping
	a.mu.Unlock()
	if a.kind == powerSuspend || a.kind == powerPowerDown && !stopping {
		return err
	}
	err = PowerOutcome(err)
	if a.running.Err() != nil && !errors.Is(err, ErrStalled) && !definiteOutcome(err) {
		return &stalledError{err: err}
	}
	return err
}

// outcomeOf is the outcome a snapshot of err, classified, records, and whether one is
// taken: not of a refusal, which says what the sandbox is, nor of a stall
// behind a driver call an earlier operation abandoned.
func (a *powerAttempt) outcomeOf(err error) (string, bool) {
	a.mu.Lock()
	stopping, abandoned := a.stopping, len(a.abandoned) > 0
	a.mu.Unlock()
	if powerRefusal(err) {
		return "", false
	}
	// The operation that abandons a call is the one that failed or stalled,
	// whatever else it waited for.
	if earlier := (*earlierError)(nil); !abandoned && errors.As(err, &earlier) {
		return "", false
	}
	// A suspend and a power-down's freeze fail only by the freeze itself
	// (ADR 26-12-12-243 §1). A power-down that went on to its stop ended as
	// that stop did.
	if a.kind == powerSuspend || a.kind == powerPowerDown && !stopping {
		var freeze *freezeError
		return sandboxdiagnostic.OutcomeFailed, errors.As(err, &freeze)
	}
	if errors.Is(err, ErrStalled) {
		return sandboxdiagnostic.OutcomeStalled, true
	}
	return sandboxdiagnostic.OutcomeFailed, true
}

// powerRefusal reports whether err answers what the sandbox is, or that the
// operation was not one to do: nothing was attempted, so there is nothing to
// take a snapshot of.
func powerRefusal(err error) bool {
	for _, refusal := range []error{
		ErrNotFound, ErrNoContainer, ErrArchived, ErrAlreadyExists, ErrImageUnavailable,
		ErrHarnessChangeRefused, ErrStartNotAuthorized, ErrSnapshotPending, ErrPowerDownRefused,
		ErrNotRunning, ErrUnsupported,
	} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// earlierError is an operation refused or stalled for what an earlier one
// left: it names that one's snapshot rather than take its own.
type earlierError struct {
	err error
	// diagnostic is the earlier operation's snapshot, empty when it has none.
	diagnostic string
}

func (e *earlierError) Error() string { return e.err.Error() }
func (e *earlierError) Unwrap() error { return e.err }

func earlierDiagnostic(err error) string {
	if earlier := (*earlierError)(nil); errors.As(err, &earlier) {
		return earlier.diagnostic
	}
	return ""
}

// freezeError is a freeze its driver failed, or that ran out its time.
type freezeError struct{ err error }

func (e *freezeError) Error() string { return e.err.Error() }
func (e *freezeError) Unwrap() error { return e.err }

// diagnosedError is an operation's error naming the diagnostic snapshot that
// says what happened. The name is in its text, since every reader of the
// pool's message, whatever its version, keeps the text.
type diagnosedError struct {
	err        error
	diagnostic string
}

func (e *diagnosedError) Error() string { return e.err.Error() + " (diagnostic " + e.diagnostic + ")" }
func (e *diagnosedError) Unwrap() error { return e.err }

func withDiagnostic(err error, id string) error {
	if id == "" {
		return err
	}
	return &diagnosedError{err: err, diagnostic: id}
}

// logUnheld logs, once, a request that gave up waiting for sandboxID's power
// lock, with what held it: the caller of the request is told only that it was
// not answered.
func (r *sandboxCore) logUnheld(ctx context.Context, sandboxID, op string, waited time.Duration, err error) {
	attrs := []any{"sandboxId", sandboxID, "operation", op, "waited", waited.Round(time.Millisecond), "error", err}
	if holder, ok := r.powerHolder(sandboxID); ok {
		attrs = append(attrs, "holder", holder.Operation, "heldFor", time.Since(holder.Began).Round(time.Second))
		if holder.OperationID != "" {
			attrs = append(attrs, "holderOperationId", holder.OperationID)
		}
	}
	slog.WarnContext(ctx, "gave up waiting for a sandbox's power lock", attrs...)
}
