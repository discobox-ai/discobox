package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// SandboxPowerResourceType is the reconcile-engine resource type that powers a
// sandbox down on its own request and starts it at the wake it asked for
// (ADR 26-10-16-337 §§5–6).
//
// It is its own resource, beside the sandbox's, for two reasons. The sandbox
// reconcile ensures the container on every run, which is no work to repeat on
// every status a sandbox reports while idle. And the wake is a timer
// (Result.RequeueAt) on this resource's dirty row alone, so no other reconcile
// of the sandbox — a spec edit, a secret rebind — returns and drops it.
const SandboxPowerResourceType = "sandboxPower"

// sandboxPowerReconciler carries out what the sandbox reported and what it
// asked for. It decides nothing: the sandbox decides it is idle or asleep, the
// runtime confirms it with the sandbox under its power lock and decides what
// powering down is, and the wake is the sandbox's own.
type sandboxPowerReconciler struct {
	store     *store.Store
	providers *ProviderManager
	now       func() time.Time
}

func (r *sandboxPowerReconciler) Reconcile(ctx context.Context, id string) (reconcile.Result, error) {
	projectID, sandboxID, err := splitSandboxDirtyID(id)
	if err != nil {
		return reconcile.Result{}, err
	}
	// From the primary: the pool's ready report marks this reconcile, and a
	// replica that has not caught up would read the pool as not ready yet.
	sb, err := r.store.GetSandbox(ctx, projectID, sandboxID, store.SandboxFromPrimary())
	if errors.Is(err, store.ErrNotFound) {
		return reconcile.Result{}, nil
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	// An archive clears the wake as it lands (outside instructions do); an
	// archived or deleted sandbox has nothing to power either way.
	if sb.DesiredState != model.DesiredStatePresent {
		return reconcile.Result{}, nil
	}
	if err := r.wakeAnswered(ctx, sb); err != nil {
		return reconcile.Result{}, err
	}
	if sb.WakeAt != nil && !r.now().Before(*sb.WakeAt) {
		result, wakeErr := r.wake(ctx, sb)
		if wakeErr == nil {
			return result, nil
		}
		// A wake its pool did not take is kept and fails the reconcile, but it
		// does not hold the sandbox up: a sandbox started by use that asks to
		// power down is still powered down, and the kept wake starts it again
		// once its pool takes the start.
		kept := *sb.WakeAt
		if reason, ok := reportedPowerDown(sb); ok {
			if err := r.powerDown(ctx, sb, reason); err != nil {
				return reconcile.Result{}, errors.Join(wakeErr, err)
			}
		}
		// The power-down's confirmation is the sandbox's own account of its
		// wakes, read now: one its boot already handed over is no longer
		// pending, and is not sent again.
		if sb.WakeAt == nil || !sb.WakeAt.Equal(kept) {
			slog.Default().Info("a kept wake was replaced by the sandbox's confirmation", "sandboxId", sb.ID, "kept", kept)
			if sb.WakeAt != nil {
				return reconcile.RequeueAt(*sb.WakeAt), nil
			}
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, wakeErr
	}
	if reason, ok := reportedPowerDown(sb); ok {
		if err := r.powerDown(ctx, sb, reason); err != nil {
			return reconcile.Result{}, err
		}
		if err := r.wakeAnswered(ctx, sb); err != nil {
			return reconcile.Result{}, err
		}
	}
	if sb.WakeAt != nil {
		return reconcile.RequeueAt(*sb.WakeAt), nil
	}
	return reconcile.Result{}, nil
}

// powerDown sends the runtime a power-down for what the sandbox last reported,
// and records why with the wake its confirmation carried, or that it carried none: the
// confirmation is read from the sandbox's wake files at that moment, so a
// wake already handed to a boot, or removed, is cleared from the row rather
// than left to start the sandbox again. The stored status is a poll
// and a push old, and stays stored after the sandbox stops, so it is never
// acted on as it stands: the runtime asks the sandbox first, and a refusal —
// it attached a client, consumed its request, or is not running — is the
// instruction having nothing to do. So is ErrNotFound, which says no pool
// holds anything by the sandbox's id to power down: its pool answered so, or
// the row is bound to no pool yet. A row with no runtime state is still asked
// of the pool it was placed in, which is the pool its reports come through
// when a create made it but never recorded its answer (#2251). The row's
// runtime state is not this reconcile's to correct (ADR 0034 §2): the pool's
// next complete sync omits a sandbox it no longer holds, which marks it
// stopped and hands it to existence reconciliation. A sandbox whose binding a
// create has not recorded yet is marked again by the next status it reports.
func (r *sandboxPowerReconciler) powerDown(ctx context.Context, sb *model.Sandbox, reason PowerDownReason) error {
	provider, err := r.providers.ResolveForSandbox(ctx, sb)
	if err != nil {
		return err
	}
	secretState, err := r.store.OpenSandboxSecretState(ctx, sb)
	if err != nil {
		return err
	}
	// The epoch is read before the power-down is sent: an outside instruction
	// that lands while it is in flight moves it, and the wake below is then
	// not written over the cancellation.
	epoch := sb.WakeEpoch
	wake, rotated, err := provider.PowerDown(ctx, sandboxRefFromSandbox(sb), secretState, reason)
	if errors.Is(err, ErrPowerDownRefused) {
		return nil
	}
	if errors.Is(err, ErrNotFound) {
		slog.Default().Info("nothing to power down: no pool holds the sandbox", "sandboxId", sb.ID, "reason", reason)
		return nil
	}
	if err != nil {
		return err
	}
	if len(rotated) > 0 || secretState != nil {
		if err := r.store.UpdateSandboxSecretState(ctx, sb.ProjectID, sb.ID, rotated); err != nil {
			return err
		}
	}
	// A power-down carried out unconfirmed, the sandbox's agent unreachable,
	// carries no wake: the sandbox's is the earliest of the one already held
	// and the one its last status advertised (ADR 26-12-09-943 §5).
	var at *time.Time
	if wake.Unconfirmed {
		at = sb.WakeAt
		if advertised := advertisedWake(sb.AgentStatus); advertised != nil && (at == nil || advertised.Before(*at)) {
			at = advertised
		}
	} else if !wake.At.IsZero() {
		confirmed := wake.At.UTC()
		at = &confirmed
	}
	if at != nil {
		slog.Default().Info("sandbox powered down on its own request", "sandboxId", sb.ID, "reason", reason, "unconfirmed", wake.Unconfirmed, "wakeAt", *at)
	} else {
		slog.Default().Info("sandbox powered down on its own request", "sandboxId", sb.ID, "reason", reason, "unconfirmed", wake.Unconfirmed)
	}
	// Why it went down is recorded with the wake, so a listing and the event
	// stream can tell this stop from a person's or a crash.
	powerDown := model.SandboxPowerDown{Reason: string(reason), At: r.now().UTC()}
	written, err := r.store.RecordSandboxPowerDownIfEpoch(ctx, sb.ProjectID, sb.ID, epoch, powerDown, at)
	if err != nil {
		return err
	}
	if written {
		sb.WakeAt = at
		sb.PowerDown = &powerDown
	}
	return nil
}

// blockedAnswerLookback is how long before a blocked power-down an answer to
// one of the sandbox's requests still wakes it (ADR 26-12-02-054 §4). The
// sandbox confirms blocked on what it last saw: a waiting client's poll every
// 2 seconds, or a pending answer up to a minute old when nothing polls
// (approvalwait.Freshness). An answer that came that long before the
// confirmation may not have reached it yet, and the reconcile that answer
// marked may have run before the power-down was recorded. The answer's own
// date may be another replica's clock, too. Waking for an answer the sandbox
// had already seen costs one thaw; missing one leaves it down.
const blockedAnswerLookback = 2 * time.Minute

// wakeAnswered schedules a start, now, for a sandbox down for blocked whose
// request has been answered since shortly before it went down (ADR
// 26-12-02-054 §4): an answer marks this reconcile in its own transaction
// (MarkRequestAnsweredTx), so a wake is never lost to a crash after the
// answer commits, and the reconcile that recorded the power-down asks too, for
// an answer that came while it was under way. The wake is written as the
// power-down's own (RecordSandboxPowerDownIfEpoch), on the epoch read with
// the row, so an outside instruction since cancels it as it cancels any.
func (r *sandboxPowerReconciler) wakeAnswered(ctx context.Context, sb *model.Sandbox) error {
	powerDown := sb.PowerDown
	if powerDown == nil || powerDown.Reason != model.SandboxPowerDownBlocked {
		return nil
	}
	now := r.now().UTC()
	if sb.WakeAt != nil && !sb.WakeAt.After(now) {
		return nil
	}
	answered, err := r.store.SandboxRequestAnsweredSince(ctx, sb.ProjectID, sb.ID, powerDown.At.Add(-blockedAnswerLookback))
	if err != nil || !answered {
		return err
	}
	written, err := r.store.RecordSandboxPowerDownIfEpoch(ctx, sb.ProjectID, sb.ID, sb.WakeEpoch, *powerDown, &now)
	if err != nil || !written {
		return err
	}
	slog.Default().Info("a request of a sandbox down waiting on a person was answered; waking it", "sandboxId", sb.ID)
	sb.WakeAt = &now
	return nil
}

// MarkRequestAnsweredTx marks the power reconcile of the sandbox that made a
// request, in the transaction that answers it: a sandbox down for blocked is
// woken by it (wakeAnswered, ADR 26-12-02-054 §4), and any other reads as
// nothing to do. Intent, not drift: an answer is a write, and once per
// request.
func (s *Service) MarkRequestAnsweredTx(ctx context.Context, _ *store.Store, txDB *gorm.DB, projectID, sandboxID string) error {
	if sandboxID == "" || s.engine == nil {
		return nil
	}
	return s.engine.MarkDirtyTx(ctx, txDB, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID))
}

// wakePoolWait is how long a due wake whose pool is not active and ready
// waits before the power reconcile looks again (ADR 26-11-15-829 §2). It is a
// backstop: a ready report from the pool marks its due wakes at once
// (MarkPoolDueWakesTx). A wait is not a failure, so it is a requeue, which
// accrues no backoff and holds no reconcile slot.
const wakePoolWait = time.Minute

// wake sends the sandbox's scheduled start, and spends the wake only once the
// pool has taken it (ADR 26-11-15-829 §1). The pool took it when it answered:
// accepted it, or refused it with an answer of its own, which is recorded as
// any failed start is and never retried (ADR 26-10-12-711). Every other
// outcome — the pool not reachable, an old agent without the fenced route, the
// reconcile's context ending as the server stops, anything failing before the
// send — keeps the wake and fails the reconcile, so the engine's backoff sends
// it again. A crash anywhere in between leaves it recorded.
//
// The start is fenced at the pool on the epoch read with the wake (§3): an
// outside instruction moves the epoch, so a start not yet executed, or one
// whose answer was lost and is sent again, is refused after a person's stop.
// The wake's own start does not move the epoch.
//
// It is not sent while the sandbox's pool is not active and ready (§2):
// every pool's agent is away for a while after a server start.
//
// The start is sent whatever the row says the sandbox is doing. The row is
// the pool's last report, and it lags the power-down this reconcile itself
// just sent: a wake already due when the sandbox powered down is requeued for
// now and runs before the pool reports `stopped`. Deciding on the row there
// would spend the wake on a sandbox that is going down. A sandbox that really
// is running takes the start as the no-op it is, and a wake still due inside
// it comes back at its next power-down.
func (r *sandboxPowerReconciler) wake(ctx context.Context, sb *model.Sandbox) (reconcile.Result, error) {
	if !poolTakesWakes(sb.Pool, r.now()) {
		return reconcile.RequeueAt(r.now().Add(wakePoolWait)), nil
	}
	epoch, at := sb.WakeEpoch, *sb.WakeAt
	provider, err := r.providers.ResolveForSandbox(ctx, sb)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("wake sandbox %s: %w", sb.ID, err)
	}
	slog.Default().Info("waking sandbox at the time it asked for", "sandboxId", sb.ID, "wakeAt", at)
	// The start names the wake, so a sandbox whose clock runs behind this
	// one's still sets it aside (ADR 26-12-05-903 §1).
	startErr := instructSandbox(ctx, r.store, provider, sb, sandboxStart, &epoch, &at, "")
	if startNotTaken(ctx, startErr) {
		return reconcile.Result{}, fmt.Errorf("wake sandbox %s: the pool did not take the start, so the wake is kept: %w", sb.ID, startErr)
	}
	// The pool took it. Spent on the epoch and the wake this reconcile read,
	// so neither a cancellation nor a later wake is cleared.
	if _, err := r.store.SpendSandboxWake(ctx, sb.ProjectID, sb.ID, epoch, at); err != nil {
		return reconcile.Result{}, err
	}
	if startErr != nil {
		slog.Default().Warn("wake sandbox", "sandboxId", sb.ID, "error", loggedFailure(startErr))
	}
	return reconcile.Result{Failure: startErr}, nil
}

// startNotTaken is whether a wake's start failed without the pool's own
// answer to it (ADR 26-11-15-829 §1): it was never sent, the pool was not
// reachable or its agent has no fenced route, the reconcile's context ended,
// or the pool's fence could not authorize it. A start the pool answered
// stalled (sandbox.ErrPoolOperationStalled) was taken, and spends the wake:
// the stall is the pool's to report, and the box's next use starts it, where
// keeping the wake would retry a start that stalls every time, for ever (ADR
// 26-12-12-853 §3). A fence refusal is kept too: an
// outside instruction that moved the epoch cleared the wake in the same
// write, so a refusal that finds the wake still recorded is the
// authorization callback failing, not the wake being superseded.
func startNotTaken(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	return ctx.Err() != nil ||
		errors.Is(err, errInstructionNotSent) ||
		errors.Is(err, sandbox.ErrPoolNotReachable) ||
		// The pool is going on with the start, and the next attempt carries the
		// same epoch and wake time, which joins it or reads its outcome (ADR
		// 26-12-12-825 §3).
		errors.Is(err, sandbox.ErrPoolOperationRunning) ||
		errors.Is(err, sandbox.ErrStartNotAuthorized)
}

// poolTakesWakes is whether a sandbox's pool can be sent its wake: active,
// and ready on a heartbeat from this server run (ADR 26-11-15-829 §2).
func poolTakesWakes(pool *model.Pool, now time.Time) bool {
	return pool != nil && pool.State == model.PoolStateActive && pool.Health(now) == model.PoolHealthReady
}

// MarkPoolDueWakesTx marks the power reconcile of every present sandbox on a
// pool whose wake is due, in the transaction that writes the pool, when that
// write turns the pool from one that cannot take wakes into one that can (ADR
// 26-11-15-829 §2): before is the pool as the writer found it, after as it
// leaves it. Both writers of what the gate reads hand it over: the pool's
// status report, which turns it ready, and the pool reconcile, which turns a
// pool back from `offline` active after the report that earned it — no report
// sees that turn. A wake that fell due while the server or the pool was down
// then fires within a reconcile of the pool coming back.
//
// The mark is intent, unlike the drift marks other pool observations earn
// (REVIEW.md, "Marks a pool observation earns"): §2 has it pull the row
// forward from its failure backoff as well as its backstop, and a pool turns
// able to take wakes once per return, not at every report, so it cannot
// become the retry at every poll that rule guards against.
func (s *Service) MarkPoolDueWakesTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, before, after *model.Pool) error {
	now := time.Now()
	if s.engine == nil || poolTakesWakes(before, now) || !poolTakesWakes(after, now) {
		return nil
	}
	ids, err := txStore.ListSandboxIDsWithDueWake(ctx, after.ProjectID, after.ID, now)
	if err != nil {
		return err
	}
	for _, sandboxID := range ids {
		if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxPowerResourceType, SandboxDirtyID(after.ProjectID, sandboxID)); err != nil {
			return err
		}
	}
	return nil
}

// reportedPowerDown is the power-down a running sandbox's last status asked
// for (powerDownAsked). A status sampled in an earlier run asks for none (ADR
// 26-12-09-943 §3): its pool may carry out what it is sent without the
// sandbox's confirmation, so what it is sent is only what this run asked.
func reportedPowerDown(sb *model.Sandbox) (PowerDownReason, bool) {
	if sb.RuntimeState != model.SandboxRuntimeStateRunning || sb.AgentStatusEarlierRun {
		return "", false
	}
	return powerDownAsked(sb.AgentStatus)
}

// advertisedWake is the earliest pending wake a sandbox status advertised
// (autostop.wakeAt), nil when it advertised none.
func advertisedWake(agentStatus []byte) *time.Time {
	var status struct {
		Autostop *struct {
			WakeAt *time.Time `json:"wakeAt"`
		} `json:"autostop"`
	}
	if json.Unmarshal(agentStatus, &status) != nil || status.Autostop == nil || status.Autostop.WakeAt == nil {
		return nil
	}
	at := status.Autostop.WakeAt.UTC()
	return &at
}

// powerDownAsked reads the power-down a sandbox status asks for: exit when its
// primary terminal's shell has exited, which wins over every other (ADR
// 26-11-16-372 §2), then sleep when a sleep request is pending, blocked when
// the sandbox reports itself idle while waiting on a person (ADR 26-12-02-054
// §2), and idle when it reports itself idle. A sandbox whose power the control
// plane does not hold reports none of them.
func powerDownAsked(agentStatus []byte) (PowerDownReason, bool) {
	if len(agentStatus) == 0 {
		return "", false
	}
	var status struct {
		Autostop *struct {
			Idle            bool            `json:"idle"`
			Blocked         bool            `json:"blocked"`
			Sleep           json.RawMessage `json:"sleep"`
			PrimaryExitedAt json.RawMessage `json:"primaryExitedAt"`
		} `json:"autostop"`
	}
	if err := json.Unmarshal(agentStatus, &status); err != nil || status.Autostop == nil {
		return "", false
	}
	switch {
	case len(status.Autostop.PrimaryExitedAt) > 0 && string(status.Autostop.PrimaryExitedAt) != "null":
		return PowerDownExit, true
	case len(status.Autostop.Sleep) > 0 && string(status.Autostop.Sleep) != "null":
		return PowerDownSleep, true
	case status.Autostop.Idle && status.Autostop.Blocked:
		return PowerDownBlocked, true
	case status.Autostop.Idle:
		return PowerDownIdle, true
	}
	return "", false
}

// SandboxAgentStatusReported marks the sandbox's power reconcile when the
// status just recorded asks for a power-down. The reconcile reads that status
// back and has the runtime confirm it before anything is powered down.
func (s *Service) SandboxAgentStatusReported(ctx context.Context, projectID, sandboxID string, status json.RawMessage) error {
	if _, ok := powerDownAsked(status); !ok || s.engine == nil {
		return nil
	}
	// Drift, not intent: this fires on every status an idle sandbox reports,
	// and an intent mark would cancel the backoff of a power-down that keeps
	// failing and retry it at every poll.
	return s.engine.MarkDirtyDrift(ctx, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID))
}

// SandboxAgentUnreachableReported marks the sandbox's power reconcile, as
// drift, while its pool reports the agent unreachable and the status still
// stored asks for a power-down of this run (reportedPowerDown). A request the
// live agent refused before it died ended its reconcile with nothing to retry,
// and no new status will come to mark it; the pool may now carry it out
// unconfirmed (ADR 26-12-09-943 §1). The report leaves the stored status and
// the runtime state as they were, so the row is read after it.
func (s *Service) SandboxAgentUnreachableReported(ctx context.Context, projectID, sandboxID string) error {
	if s.engine == nil {
		return nil
	}
	sb, err := s.store.OnCurrentRead().SandboxPowerStatus(ctx, projectID, sandboxID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := reportedPowerDown(sb); !ok {
		return nil
	}
	return s.engine.MarkDirtyDrift(ctx, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID))
}

// cancelSandboxWake is what every power instruction from outside does to the
// sandbox's scheduled start: cancels it, and moves the epoch whether or not
// one was set, so a power reconcile in flight cannot write one back
// (ADR 26-10-16-337 §6). The mark has the power reconcile drop its timer.
//
// With expected, it refuses with errStartSuperseded, and changes nothing, once
// the epoch is no longer that value. That check comes first, so a superseded
// start does not take back the stop that superseded it.
//
// A sandbox that has yet to run also records whether the instruction was a
// stop, in the same transaction: the create still converging it starts it
// unless it was (startsOnCreate).
//
// It returns the sandbox as the transaction left it, whose epoch admits the
// instruction.
func (s *Service) cancelSandboxWake(ctx context.Context, projectID, sandboxID string, instruction sandboxInstruction, expected *int64) (*model.Sandbox, error) {
	var admitted *model.Sandbox
	err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		moved, err := txStore.CancelSandboxWakeTx(ctx, txDB, projectID, sandboxID, expected)
		if err != nil {
			return err
		}
		if !moved && expected != nil {
			return errStartSuperseded
		}
		stopChanged, err := txStore.SetSandboxStoppedBeforeRunTx(ctx, txDB, projectID, sandboxID, instruction == sandboxStop)
		if err != nil {
			return err
		}
		if admitted, err = txStore.GetSandbox(ctx, projectID, sandboxID); err != nil {
			return err
		}
		if s.engine == nil {
			return nil
		}
		// An instruction that takes back a stop made before the first create
		// converged counts on that create to start the sandbox. The create may
		// be backing off after a failure, for up to the engine's longest
		// backoff, so it is made due now.
		if stopChanged && instruction != sandboxStop {
			if err := s.engine.MarkDirtyTx(ctx, txDB, SandboxResourceType, SandboxDirtyID(projectID, sandboxID)); err != nil {
				return err
			}
		}
		return s.engine.MarkDirtyTx(ctx, txDB, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID))
	})
	return admitted, err
}

// CompleteSandboxSuspend records successful freeze completion, never admission.
// It takes no service lock: a dispatch awaiting the pool's callback holds it.
func (s *Service) CompleteSandboxSuspend(ctx context.Context, projectID, sandboxID, requestID string, epoch int64) error {
	if requestID == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "suspend request ID is required")
	}
	return s.store.Transaction(ctx, func(st *store.Store, tx *gorm.DB) error {
		changed, err := st.CompleteSandboxSuspendTx(ctx, tx, projectID, sandboxID, requestID, epoch)
		if err != nil || !changed || s.engine == nil {
			return err
		}
		return s.engine.MarkDirtyTx(ctx, tx, SandboxPowerResourceType, SandboxDirtyID(projectID, sandboxID))
	})
}
