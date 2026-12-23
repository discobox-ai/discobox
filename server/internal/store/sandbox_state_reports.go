package store

import (
	"context"
	"errors"
	"maps"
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
	// Sandbox carries the identity and state fields used by observation consumers.
	Sandbox        model.Sandbox
	RuntimeMissing bool
}

// SandboxStateReportBatch is a single delivery on the state channel.
//
// Complete marks the periodic full sync: the reports and Unread are every
// sandbox the agent hosts, so a sandbox the control plane believes is on this
// pool and that the batch omits no longer has a container. A batch that is not
// complete is a transition delta and says nothing about sandboxes it does not
// mention.
//
// Unread names the sandboxes a complete sync gives no state for without
// reporting them gone: the agent could not read the state, or the sandbox
// reported one while the agent was reading the pool. They are not omitted, and
// have no state to record, so their rows are left as they are (ADR 26-12-05-569
// §2).
//
// PowerOperations are the power operation records the agent holds (ADR
// 26-12-12-853 §5), at most one per sandbox. On a complete sync they are every
// record it holds, so a sandbox of the pool they omit holds none; on a delta
// they are the records that changed, a dropped one with no Operation. They
// carry no state, and are written to the sandbox's power operation alone.
type SandboxStateReportBatch struct {
	PoolID          string
	BootID          string
	Sequence        int64
	ReportedAt      time.Time
	Complete        bool
	Reports         []SandboxStateReport
	Unread          []string
	PowerOperations []SandboxPowerOperationReport
}

// SandboxPowerOperationReport is one sandbox's power operation record, as its
// pool agent holds it: in flight or stalled, or, with Operation nil, none.
type SandboxPowerOperationReport struct {
	SandboxID string
	Operation *model.SandboxPowerOperation
}

// ApplySandboxStateReports records a batch of runtime observations and returns
// the sandboxes the reconciler should take a look at.
//
// Reports are observations, never intent: this writes RuntimeState and the
// report watermark, and touches neither DesiredState, Generation, State, nor
// ErrorMessage. It is the only writer of the runtime axis, and the only place
// that writes those columns at all (ADR 0034 §2). It is also the only writer of the
// power operation records the batch carries (applySandboxPowerOperations),
// which are written apart from the runtime state.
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
		unread := make(map[string]struct{}, len(batch.Unread))
		for _, sandboxID := range batch.Unread {
			unread[sandboxID] = struct{}{}
		}
		operations := make(map[string]*model.SandboxPowerOperation, len(batch.PowerOperations))
		for _, report := range batch.PowerOperations {
			operations[report.SandboxID] = report.Operation
		}

		hosted, err := listSandboxesForStateReport(ctx, tx, pool.ProjectID, batch, reported, operations)
		if err != nil {
			return err
		}
		written := make(map[string]struct{}, len(hosted))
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
			_, held := unread[sandbox.ID]
			if sandbox.DesiredState == model.DesiredStateArchived {
				// A power operation record goes with the observation, so an
				// unarchive does not bring an old stall back (ADR 26-12-12-853
				// §5): this put-down is the only thing that clears an
				// archived box's record.
				if _, still := reported[sandbox.ID]; batch.Complete && !still && !held && (sandbox.RuntimeState != "" || sandbox.PowerOperation != nil) && acceptSandboxStateReport(sandbox, batch) {
					columns := []string{"runtime_state", "runtime_state_changed_at", "agent_unreachable", "agent_probe_at"}
					if sandbox.RuntimeState == model.SandboxRuntimeStateRunning {
						sandbox.AgentStatusEarlierRun = true
						columns = append(columns, "agent_status_earlier_run")
					}
					if sandbox.PowerOperation != nil && acceptPowerOperationReport(sandbox, batch) {
						sandbox.PowerOperation = nil
						stampPowerOperationReport(sandbox, batch)
						columns = append(columns, sandboxPowerOperationColumns...)
					}
					sandbox.SetRuntimeState("")
					sandbox.AgentUnreachable = nil
					sandbox.AgentProbeAt = &batch.ReportedAt
					if err := tx.Model(&model.Sandbox{}).
						Where("id = ?", sandbox.ID).
						Select(columns).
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
				// A sandbox the pool holds and could not read is not
				// omitted: its last observation stands, watermark and all.
				if !batch.Complete || held {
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
			wasLive := model.SandboxIsLive(sandbox)
			sandbox.SetRuntimeState(report.State)

			reportedAt := batch.ReportedAt
			sandbox.StateReportedAt = &reportedAt
			sandbox.StateReportBoot = batch.BootID
			sandbox.StateReportSeq = batch.Sequence
			columns := []string{"runtime_state", "runtime_state_changed_at", "state_reported_at", "state_report_boot", "state_report_seq"}
			if report.StartedFrom != nil {
				sandbox.StartedFrom = report.StartedFrom
				columns = append(columns, "started_from")
			}
			if sandbox.PinRefresh != model.SandboxPinsUpgradeDue && sandbox.DesiredState == model.DesiredStatePresent &&
				sandbox.State == model.SandboxStateReady && wasLive && sandbox.RuntimeState == model.SandboxRuntimeStateStopped {
				sandbox.PinRefresh = model.SandboxPinsUpgradeDue
				columns = append(columns, "pin_refresh")
			}
			if previous != sandbox.RuntimeState {
				sandbox.AgentUnreachable = nil
				sandbox.AgentProbeAt = &reportedAt
				columns = append(columns, "agent_unreachable", "agent_probe_at")
				// The status sampled while it ran is now an earlier run's: it
				// asks for no power-down until the next run reports one (ADR
				// 26-12-09-943 §3).
				if previous == model.SandboxRuntimeStateRunning {
					sandbox.AgentStatusEarlierRun = true
					columns = append(columns, "agent_status_earlier_run")
				}
			}
			// A sandbox seen coming up again is no longer down from the
			// power-down it asked for: cleared on the transition alone, since
			// the power-down is recorded while the row still reads running,
			// and a restamp of that running is not the sandbox coming back.
			if sandbox.PowerDown != nil && previous != sandbox.RuntimeState &&
				(sandbox.RuntimeState == model.SandboxRuntimeStateStarting || sandbox.RuntimeState == model.SandboxRuntimeStateRunning) {
				sandbox.PowerDown = nil
				columns = append(columns, "power_down")
			}
			if poolRestartOver(sandbox, previous, batch.ReportedAt) {
				sandbox.PoolRestart = nil
				columns = append(slices.Clip(columns), sandboxPoolRestartColumn)
			}
			// The batch's power operation record rides on this write, so a
			// row the state pass writes is written once.
			if takePowerOperation(sandbox, batch, operations) {
				columns = append(slices.Clip(columns), sandboxPowerOperationColumns...)
			}
			written[sandbox.ID] = struct{}{}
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
		return applySandboxPowerOperations(tx, txStore, batch, hosted, operations, written)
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

// sandboxPowerOperationColumns are a sandbox's power operation and its report
// watermark, which only ApplySandboxStateReports writes.
var sandboxPowerOperationColumns = []string{"power_operation", "power_operation_report_boot", "power_operation_report_seq", "power_operation_reported_at"}

// applySandboxPowerOperations records the batch's power operation records
// (ADR 26-12-12-853 §5) on the rows the batch covers that the state pass did
// not write (written): that pass's write carries the record of a row it
// writes (takePowerOperation). It writes the record and its own watermark
// and nothing else: a record is the agent's, not an observation of the
// machine, so it changes no runtime state, settles nothing, and hands
// nothing to the reconciler. An archived sandbox is skipped, as the state
// pass skips it: only that pass's put-down clears its record.
//
// Each row written is noted for the event record, which reports the
// record's kind, outcome and message alone: a change of step makes no event.
func applySandboxPowerOperations(tx *gorm.DB, txStore *Store, batch SandboxStateReportBatch, hosted []model.Sandbox, operations map[string]*model.SandboxPowerOperation, written map[string]struct{}) error {
	for i := range hosted {
		sandbox := &hosted[i]
		if _, done := written[sandbox.ID]; done || sandbox.DesiredState == model.DesiredStateArchived {
			continue
		}
		if !takePowerOperation(sandbox, batch, operations) {
			continue
		}
		if err := tx.Model(&model.Sandbox{}).
			Where("id = ?", sandbox.ID).
			Select(sandboxPowerOperationColumns).
			Updates(sandbox).Error; err != nil {
			return err
		}
		txStore.sandboxChanged(sandbox.ID)
	}
	return nil
}

// takePowerOperation sets the batch's power operation record on a sandbox
// the batch covers, and stamps its watermark, reporting whether it did, so
// the caller writes sandboxPowerOperationColumns: a complete sync covers
// every sandbox of the pool, and clears the record of one it omits; a delta
// covers the sandboxes its list names. A covered row is stamped whether or
// not its record changed, as every accepted report stamps the runtime
// state's watermark, so a delayed delta cannot bring back a record a later
// batch dropped or left as it was.
func takePowerOperation(sandbox *model.Sandbox, batch SandboxStateReportBatch, operations map[string]*model.SandboxPowerOperation) bool {
	next, named := operations[sandbox.ID]
	if !batch.Complete && !named {
		return false
	}
	if !acceptPowerOperationReport(sandbox, batch) {
		return false
	}
	sandbox.PowerOperation = next
	stampPowerOperationReport(sandbox, batch)
	return true
}

// acceptPowerOperationReport is acceptSandboxStateReport's rule for the power
// operation's own watermark: sequence within one boot, time across boots.
func acceptPowerOperationReport(sandbox *model.Sandbox, batch SandboxStateReportBatch) bool {
	if sandbox.PowerOperationReportBoot == batch.BootID {
		return batch.Sequence > sandbox.PowerOperationReportSeq
	}
	if sandbox.PowerOperationReportedAt == nil {
		return true
	}
	return !batch.ReportedAt.Before(*sandbox.PowerOperationReportedAt)
}

func stampPowerOperationReport(sandbox *model.Sandbox, batch SandboxStateReportBatch) {
	reportedAt := batch.ReportedAt
	sandbox.PowerOperationReportedAt = &reportedAt
	sandbox.PowerOperationReportBoot = batch.BootID
	sandbox.PowerOperationReportSeq = batch.Sequence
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

// listSandboxesForStateReport locks the pool rows a batch can act on.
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
func listSandboxesForStateReport(ctx context.Context, tx *gorm.DB, projectID string, batch SandboxStateReportBatch, reported map[string]SandboxStateReport, operations map[string]*model.SandboxPowerOperation) ([]model.Sandbox, error) {
	query := tx.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Select(append([]string{"id", "project_id", "desired_state", "state", "runtime_state", "runtime_state_changed_at",
			"state_reported_at", "state_report_boot", "state_report_seq", "power_down", sandboxPoolRestartColumn}, sandboxPowerOperationColumns...)).
		Where("project_id = ? AND pool_id = ?", projectID, batch.PoolID).
		Order("id")
	var sandboxes []model.Sandbox
	if batch.Complete {
		err := query.Find(&sandboxes).Error
		return sandboxes, err
	}
	// A delta's rows are the sandboxes either of its lists names, read and
	// locked together, in ID order even across chunks. Chunking keeps large
	// reports below the databases' bind parameter limits.
	named := make(map[string]struct{}, len(reported)+len(operations))
	for id := range reported {
		named[id] = struct{}{}
	}
	for id := range operations {
		named[id] = struct{}{}
	}
	ids := slices.Sorted(maps.Keys(named))
	for chunk := range slices.Chunk(ids, 500) {
		var rows []model.Sandbox
		if err := query.Session(&gorm.Session{}).Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		sandboxes = append(sandboxes, rows...)
	}
	return sandboxes, nil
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
	// sandboxes in (listSandboxesForStateReport): two transactions that lock several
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
