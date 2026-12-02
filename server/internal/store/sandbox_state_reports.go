package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// SandboxStateReport is one runtime observation of one sandbox, as reported by
// the pool agent that hosts it (ADR 0017 §10).
//
// State is a runtime state — one of model.SandboxRuntimeStates. A report says
// nothing about whether the sandbox should exist, and carries no error: why an
// operation failed is the reconciler's verdict, recorded on ErrorMessage, and a
// second writer of that field is what ADR 0034 exists to remove.
type SandboxStateReport struct {
	SandboxID string
	State     string
	// StartedFrom is what the sandbox's current container or machine was made
	// from, in the API's SandboxStartedFrom shape, or nil when the report did
	// not say: the recorded value then stands (ADR 26-11-17-316 §5).
	StartedFrom model.RawJSON
}

// SandboxObservation is one sandbox the caller should look at after a batch.
//
// RuntimeMissing separates the two facts a complete sync can deliver, which the
// recorded state cannot tell apart: a sandbox whose container is gone and one
// that is merely stopped both read `stopped`, but only the first needs its
// container rebuilt.
type SandboxObservation struct {
	Sandbox        model.Sandbox
	RuntimeMissing bool
}

// SandboxStateReportBatch is a single delivery on the state channel.
//
// Complete marks the periodic full sync: the reports are every sandbox the
// agent hosts, so a sandbox the control plane believes is on this pool and that
// the batch omits no longer has a container. A batch that is not complete is a
// transition delta and says nothing about sandboxes it does not mention.
type SandboxStateReportBatch struct {
	PoolID     string
	BootID     string
	Sequence   int64
	ReportedAt time.Time
	Complete   bool
	Reports    []SandboxStateReport
}

// ApplySandboxStateReports records a batch of runtime observations and returns
// the sandboxes the reconciler should take a look at.
//
// Reports are observations, never intent: this writes RuntimeState and the
// report watermark, and touches neither DesiredState, Generation, State, nor
// ErrorMessage. It is the only writer of the runtime axis, and the only place
// that writes those columns at all (ADR 0034 §2).
//
// Two things earn a look. A state that actually changed is the obvious one. The
// other is a sandbox a complete sync omitted: its container is gone, which is a
// different fact from "stopped" even though both record the same state, and it
// is the only signal that existence reconciliation has work to do. Returning it
// only when the state string changed would leave a sandbox that was already
// stopped when its container was reaped invisible forever — reachable in
// listings, and 404 to everything that tried to use it.
func (s *Store) ApplySandboxStateReports(ctx context.Context, batch SandboxStateReportBatch) ([]SandboxObservation, error) {
	var changed []SandboxObservation
	err := s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		changed = nil
		pool, err := txStore.GetPoolByID(ctx, batch.PoolID)
		if err != nil {
			return err
		}
		reported := make(map[string]SandboxStateReport, len(batch.Reports))
		for _, report := range batch.Reports {
			reported[report.SandboxID] = report
		}

		hosted, err := txStore.listSandboxesForPool(ctx, tx, pool.ProjectID, batch.PoolID)
		if err != nil {
			return err
		}
		for i := range hosted {
			sandbox := &hosted[i]
			// An archived sandbox has no container by intent, so every complete
			// sync omits it — the same signal a lost container sends. Left to the
			// logic below it would be recorded as `stopped` and handed to the
			// reconciler as drift to repair, which would rebuild the container the
			// archive just removed and put the sandbox beyond its retention
			// policy. Archived sandboxes are simply not the runtime's to report
			// on (ADR 0022 §5).
			//
			// What a complete sync that omits one does say is that nothing is
			// running for it, so its last observation is put down: the runtime
			// state reads unobserved, as before any pool reported, and not as
			// whatever it was before the archive. That is what an unarchive
			// starts from until the pool reports again, rather than a `running`
			// from days ago (ADR 26-10-29-316). It is not drift: nothing is
			// handed to the reconciler.
			if sandbox.DesiredState == model.DesiredStateArchived {
				if _, still := reported[sandbox.ID]; batch.Complete && !still && sandbox.RuntimeState != "" && acceptSandboxStateReport(sandbox, batch) {
					sandbox.SetRuntimeState("")
					if err := tx.Model(&model.Sandbox{}).
						Where("id = ?", sandbox.ID).
						Select("runtime_state", "runtime_state_changed_at").
						Updates(sandbox).Error; err != nil {
						return err
					}
					txStore.sandboxChanged(sandbox.ID)
				}
				continue
			}
			report, ok := reported[sandbox.ID]
			missing := false
			if !ok {
				if !batch.Complete {
					continue
				}
				missing = true
				// A complete sync that omits a sandbox is reporting that its
				// container is gone. That is a fact about the container, not
				// about whether the sandbox should exist: existence
				// reconciliation rebuilds it if it is still wanted, and it
				// stays stopped until something uses it (ADR 0017 §13).
				//
				// `stopped` rather than unobserved is deliberate: a container
				// that is gone is certainly not running, and reverting to
				// unobserved would report the sandbox as starting.
				report = SandboxStateReport{SandboxID: sandbox.ID, State: model.SandboxRuntimeStateStopped}
			}
			if !acceptSandboxStateReport(sandbox, batch) {
				continue
			}
			previous := sandbox.RuntimeState
			sandbox.SetRuntimeState(report.State)
			if report.StartedFrom != nil {
				sandbox.StartedFrom = report.StartedFrom
			}
			reportedAt := batch.ReportedAt
			sandbox.StateReportedAt = &reportedAt
			sandbox.StateReportBoot = batch.BootID
			sandbox.StateReportSeq = batch.Sequence
			columns := observedSandboxColumns
			// A sandbox seen coming up again is no longer down from the
			// power-down it asked for: cleared on the transition alone, since
			// the power-down is recorded while the row still reads running,
			// and a restamp of that running is not the sandbox coming back.
			if sandbox.PowerDown != nil && previous != sandbox.RuntimeState &&
				(sandbox.RuntimeState == model.SandboxRuntimeStateStarting || sandbox.RuntimeState == model.SandboxRuntimeStateRunning) {
				sandbox.PowerDown = nil
				columns = append(slices.Clip(columns), "power_down")
			}
			if poolRestartOver(sandbox, previous, batch.ReportedAt) {
				sandbox.PoolRestart = nil
				columns = append(slices.Clip(columns), sandboxPoolRestartColumn)
			}
			if err := tx.Model(&model.Sandbox{}).
				Where("id = ?", sandbox.ID).
				Select(columns).
				Updates(sandbox).Error; err != nil {
				return err
			}
			// Every row written is handed to the event record, which compares
			// it with the sandbox's latest event (ADR 26-10-29-316 §2), rather
			// than judging the change here: a write is announced exactly when
			// the row and the event disagree, however they came to, and the
			// restamp a complete sync makes of an unchanged sandbox still
			// records nothing.
			txStore.sandboxChanged(sandbox.ID)
			if missing || previous != sandbox.RuntimeState {
				changed = append(changed, SandboxObservation{Sandbox: *sandbox, RuntimeMissing: missing})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// poolRestartOver reports whether a state report ends the pool restart a
// sandbox records (ADR 26-12-02-200 §3): it observes the sandbox running, and
// was made after the restart began. The restart is recorded when the repair
// returns, which can be after the new agent has already reported the sandbox
// running again, so a report from after it is what counts, not only a
// transition. A transition to running counts too, since nothing comes up
// from a restart that has not happened, and it does not depend on the pool
// host's clock agreeing with the server's.
func poolRestartOver(sandbox *model.Sandbox, previous string, reportedAt time.Time) bool {
	if sandbox.PoolRestart == nil || sandbox.RuntimeState != model.SandboxRuntimeStateRunning {
		return false
	}
	return previous != sandbox.RuntimeState || !reportedAt.Before(sandbox.PoolRestart.At)
}

// acceptSandboxStateReport rejects a report older than the one already
// recorded, so a delayed transition delta cannot overwrite a newer complete
// sync (ADR 0017 §10).
//
// Within one agent boot the sequence is authoritative. Across boots it means
// nothing — a restarted agent counts from zero again — so the report timestamp
// decides, and an agent that has just booted is reporting what it can see now.
func acceptSandboxStateReport(sandbox *model.Sandbox, batch SandboxStateReportBatch) bool {
	if sandbox.StateReportBoot == batch.BootID {
		return batch.Sequence > sandbox.StateReportSeq
	}
	if sandbox.StateReportedAt == nil {
		return true
	}
	return !batch.ReportedAt.Before(*sandbox.StateReportedAt)
}

// listSandboxesForPool reads the pool's sandboxes for a state report, locked.
//
// What the batch decides from these rows has to be what it writes over: the
// report watermark it accepts a report against (acceptSandboxStateReport) and
// the state it calls the previous one, which decides what goes back to the
// reconciler and what the event record is given. Read without a lock, two
// batches for one pool in flight together both read the row as it was before
// either: an older report is accepted over a newer one and puts its state and
// sequence back, and a box that came back up reads as unchanged, so its
// sentinels and proxy policy are never delivered again. Locked, the second
// batch waits and reads what the first wrote. The rows are locked in ID order,
// so two batches take them in the same order, and before the event counter,
// which every transaction takes last (sandbox_events.go). SQLite has one
// writer and takes no row lock.
func (s *Store) listSandboxesForPool(ctx context.Context, tx *gorm.DB, projectID, poolID string) ([]model.Sandbox, error) {
	var sandboxes []model.Sandbox
	// The state sync writes back observed columns only, so the skills'
	// content is not loaded for it (sandboxSkillColumns).
	err := tx.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Omit("skills").
		Where("project_id = ? AND pool_id = ?", projectID, poolID).
		Order("id").
		Find(&sandboxes).Error
	return sandboxes, err
}

// SandboxProgressReport is one report of provisioning progress on one sandbox.
type SandboxProgressReport struct {
	SandboxID string
	Progress  model.RawJSON
}

// ApplySandboxProgressReports records provisioning progress.
//
// It is deliberately not part of ApplySandboxStateReports: progress carries no
// observed state, takes no part in the complete-sync rule that a sandbox
// omitted from a batch has lost its container, and must never mark a sandbox
// dirty — an image pull in flight is work proceeding normally, not drift for
// the reconciler to repair.
//
// Progress is already throttled by the reporting agent, so every accepted
// report is written. An attach waiting on the sandbox reads the advancing
// timestamp as proof that a long pull is still moving, which is what lets it
// wait longer than its stall budget (ADR 0039, ADR 0081).
func (s *Store) ApplySandboxProgressReports(ctx context.Context, poolID string, reportedAt time.Time, reports []SandboxProgressReport) error {
	if len(reports) == 0 {
		return nil
	}
	// Written in sandbox ID order, the order a state report locks a pool's
	// sandboxes in (listSandboxesForPool): two transactions that lock several
	// of one pool's rows in different orders deadlock, and Postgres fails one.
	ordered := slices.SortedFunc(slices.Values(reports), func(a, b SandboxProgressReport) int {
		return strings.Compare(a.SandboxID, b.SandboxID)
	})
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		pool, err := txStore.GetPoolByID(ctx, poolID)
		if err != nil {
			return err
		}
		for _, report := range ordered {
			sandbox, err := txStore.GetSandbox(ctx, pool.ProjectID, report.SandboxID)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					// The pool reported on a sandbox this control plane does not
					// have. Nothing to record, and nothing wrong.
					continue
				}
				return err
			}
			// A pool may only report on sandboxes it hosts.
			if sandbox.PoolID != poolID {
				continue
			}
			observedAt := reportedAt
			sandbox.ProvisionProgress = report.Progress
			sandbox.ProvisionProgressAt = &observedAt
			if err := tx.Model(&model.Sandbox{}).
				Where("id = ?", sandbox.ID).
				Select("provision_progress", "provision_progress_at").
				Updates(sandbox).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
