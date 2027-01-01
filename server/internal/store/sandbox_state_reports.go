package store

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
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
// Unread names the sandboxes a complete sync holds and could not read the
// state of. They are not omitted, and have no state to record, so their rows
// are left as they are (ADR 26-12-05-569 §2).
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
// that writes those columns at all (ADR 0034 §2). It is also the only writer of
// the power operation records the batch carries (takePowerOperation), which it
// judges apart from the runtime state.
//
// Two things earn a look. A state that actually changed is the obvious one. The
// other is a sandbox a complete sync omitted: its container is gone, which is a
// different fact from "stopped" even though both record the same state, and it
// is the only signal that existence reconciliation has work to do. Returning it
// only when the state string changed would leave a sandbox that was already
// stopped when its container was reaped invisible forever: reachable in
// listings, and 404 to everything that tried to use it.
//
// The batch locks the watermark of each sandbox it covers, in ID order, and
// that lock orders two batches about one sandbox. Without it both would read
// the same watermark, and the older report could be accepted over the newer.
// The batch then reads the sandboxes without a lock and finds those it would
// change. It locks only those, in ID order, reads them again, and decides again
// from what it reads (ADR 26-12-31-025 §4). A complete report that changes
// nothing therefore neither writes nor locks a sandboxes row.
//
// A sandbox whose reports have not moved has no watermark row
// (sandbox_reports_move.go). Its row is locked and its old watermark columns
// written every time. The call answers ErrSandboxReportsMoved when a sandbox's
// reports move during it, and the caller must then start its transaction again.
func (s *Store) ApplySandboxStateReports(ctx context.Context, batch SandboxStateReportBatch) ([]SandboxObservation, error) {
	var changed []SandboxObservation
	err := s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		changed = nil
		pool, err := txStore.GetPoolByID(ctx, batch.PoolID)
		if err != nil {
			return err
		}
		index := indexStateReports(batch)
		ids, err := sandboxIDsForStateReport(tx, pool.ProjectID, batch)
		if err != nil {
			return err
		}
		// The row of a sandbox that has not moved is written twice, and the
		// second write checks the project. None joins these afterwards: a
		// sandbox that has moved stays moved.
		if moved, err := countMoved(tx, ids); err != nil {
			return err
		} else if moved < len(ids) {
			if err := holdProject(tx, pool.ProjectID); err != nil {
				return err
			}
		}
		watermarks, err := lockStateWatermarks(tx, ids)
		if err != nil {
			return err
		}
		sandboxes, err := sandboxesForStateReport(tx, ids, false)
		if err != nil {
			return err
		}
		decisions := make(map[string]stateReportDecision, len(sandboxes))
		var lock, unmoved []string
		for i := range sandboxes {
			id := sandboxes[i].ID
			watermark, moved := watermarks[id]
			if !moved {
				lock, unmoved = append(lock, id), append(unmoved, id)
				continue
			}
			decision := index.decide(sandboxes[i], watermark)
			if len(decision.columns) > 0 {
				lock = append(lock, id)
				continue
			}
			decisions[id] = decision
		}
		locked, err := sandboxesForStateReport(tx, lock, true)
		if err != nil {
			return err
		}
		if err := requireUnmovedTx(tx, unmoved); err != nil {
			return err
		}
		old, err := oldStateWatermarks(tx, unmoved)
		if err != nil {
			return err
		}
		for i := range locked {
			id := locked[i].ID
			watermark, moved := watermarks[id]
			if !moved {
				watermark = old[id]
			}
			decision := index.decide(locked[i], watermark)
			decisions[id] = decision
			if len(decision.columns) > 0 {
				if err := tx.Model(&model.Sandbox{}).Where("id = ?", id).
					Select(decision.columns).Updates(&decision.sandbox).Error; err != nil {
					return err
				}
			}
			if !moved {
				if err := decision.stampOldColumns(tx); err != nil {
					return err
				}
			}
			// Every row written is handed to the event record, which compares
			// it with the sandbox's latest event (ADR 26-10-29-316 §2), rather
			// than judging the change here.
			if len(decision.columns) > 0 || (!moved && (decision.state || decision.power)) {
				txStore.sandboxChanged(id)
			}
		}
		for _, id := range ids {
			if decision, ok := decisions[id]; ok && decision.observed {
				changed = append(changed, SandboxObservation{Sandbox: decision.sandbox, RuntimeMissing: decision.missing})
			}
		}
		return stampStateWatermarks(tx, batch, watermarks, decisions)
	})
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// stateReportIndex is a batch with its lists keyed by sandbox.
type stateReportIndex struct {
	batch      SandboxStateReportBatch
	reported   map[string]SandboxStateReport
	unread     map[string]struct{}
	operations map[string]*model.SandboxPowerOperation
}

func indexStateReports(batch SandboxStateReportBatch) stateReportIndex {
	index := stateReportIndex{
		batch:      batch,
		reported:   make(map[string]SandboxStateReport, len(batch.Reports)),
		unread:     make(map[string]struct{}, len(batch.Unread)),
		operations: make(map[string]*model.SandboxPowerOperation, len(batch.PowerOperations)),
	}
	for _, report := range batch.Reports {
		index.reported[report.SandboxID] = report
	}
	for _, sandboxID := range batch.Unread {
		index.unread[sandboxID] = struct{}{}
	}
	for _, report := range batch.PowerOperations {
		index.operations[report.SandboxID] = report.Operation
	}
	return index
}

// stateReportDecision is what a batch does with one sandbox.
type stateReportDecision struct {
	// sandbox is the sandbox as the batch leaves it, and watermark its
	// watermark.
	sandbox   model.Sandbox
	watermark model.SandboxStateWatermark
	// columns are the columns of the sandboxes row whose value changes.
	columns []string
	// state and power say which half of the watermark the batch stamps. Every
	// accepted report stamps it, whether or not it changed anything, so a
	// delayed one cannot undo what a later batch left as it was.
	state, power bool
	// observed is that the caller should look at the sandbox, and missing that
	// a complete sync omitted it.
	observed, missing bool
}

// decide is what the batch does with a sandbox as it was read. It writes
// nothing, so that it can run first on a row that is not locked.
func (index stateReportIndex) decide(sandbox model.Sandbox, watermark model.SandboxStateWatermark) stateReportDecision {
	if sandbox.DesiredState == model.DesiredStateArchived {
		return index.decideArchived(sandbox, watermark)
	}
	batch := index.batch
	d := stateReportDecision{sandbox: sandbox, watermark: watermark}
	report, ok := index.reported[sandbox.ID]
	_, held := index.unread[sandbox.ID]
	// A sandbox the pool holds and could not read is not omitted: its last
	// observation stands, watermark and all.
	accepted := ok || (batch.Complete && !held)
	if !ok {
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
	pinsDue := false
	if accepted && acceptSandboxStateReport(&watermark, batch) {
		pinsDue = d.takeState(report, batch.ReportedAt)
		d.missing = !ok
		d.observed = d.missing || sandbox.RuntimeState != d.sandbox.RuntimeState
		d.stampState(batch)
	}
	// The caller acts on a marker this report set, not on one that was there.
	if !pinsDue {
		d.sandbox.PinRefresh = ""
	}
	d.takePowerOperation(batch, index.operations)
	return d
}

// decideArchived is decide for an archived sandbox. It has no container by
// intent, so every complete sync omits it, which is the same signal a lost
// container sends. Left to decide it would be recorded as `stopped` and handed
// to the reconciler as drift to repair, which would rebuild the container the
// archive just removed and put the sandbox beyond its retention policy.
// Archived sandboxes are simply not the runtime's to report on (ADR 0022 §5).
//
// What a complete sync that omits one does say is that nothing is running for
// it, so its last observation is put down: the runtime state reads unobserved,
// as before any pool reported, and not as whatever it was before the archive.
// That is what an unarchive starts from until the pool reports again, rather
// than a `running` from days ago (ADR 26-10-29-316). It is not drift: nothing
// is handed to the reconciler.
func (index stateReportIndex) decideArchived(sandbox model.Sandbox, watermark model.SandboxStateWatermark) stateReportDecision {
	batch := index.batch
	d := stateReportDecision{sandbox: sandbox, watermark: watermark}
	_, still := index.reported[sandbox.ID]
	_, held := index.unread[sandbox.ID]
	if !batch.Complete || still || held || (sandbox.RuntimeState == "" && sandbox.PowerOperation == nil) || !acceptSandboxStateReport(&watermark, batch) {
		return d
	}
	d.columns = []string{"runtime_state", "runtime_state_changed_at", "agent_unreachable", "agent_probe_at"}
	if sandbox.RuntimeState == model.SandboxRuntimeStateRunning {
		d.sandbox.AgentStatusEarlierRun = true
		d.columns = append(d.columns, "agent_status_earlier_run")
	}
	// A power operation record goes with the observation, so an unarchive does
	// not bring an old stall back (ADR 26-12-12-853 §5): this put-down is the
	// only thing that clears an archived box's record.
	if sandbox.PowerOperation != nil && acceptPowerOperationReport(&watermark, batch) {
		d.sandbox.PowerOperation = nil
		d.columns = append(d.columns, "power_operation")
		d.stampPower(batch)
	}
	d.sandbox.SetRuntimeState("")
	d.sandbox.AgentUnreachable = nil
	d.sandbox.AgentProbeAt = &batch.ReportedAt
	return d
}

// takeState sets an accepted runtime state on the sandbox, with what follows
// from it, and reports whether the sandbox's pins are due an upgrade because of
// it: a healthy sandbox came to a stop.
func (d *stateReportDecision) takeState(report SandboxStateReport, reportedAt time.Time) (pinsDue bool) {
	sandbox := &d.sandbox
	previous := sandbox.RuntimeState
	wasLive := model.SandboxIsLive(sandbox)
	sandbox.SetRuntimeState(report.State)
	moved := previous != sandbox.RuntimeState
	if report.StartedFrom != nil && !bytes.Equal(report.StartedFrom, sandbox.StartedFrom) {
		sandbox.StartedFrom = report.StartedFrom
		d.columns = append(d.columns, "started_from")
	}
	if sandbox.DesiredState == model.DesiredStatePresent && sandbox.State == model.SandboxStateReady &&
		wasLive && sandbox.RuntimeState == model.SandboxRuntimeStateStopped {
		pinsDue = true
		if sandbox.PinRefresh != model.SandboxPinsUpgradeDue {
			sandbox.PinRefresh = model.SandboxPinsUpgradeDue
			d.columns = append(d.columns, "pin_refresh")
		}
	}
	if moved {
		sandbox.AgentUnreachable = nil
		sandbox.AgentProbeAt = &reportedAt
		d.columns = append(d.columns, "runtime_state", "runtime_state_changed_at", "agent_unreachable", "agent_probe_at")
		// The status sampled while it ran is now an earlier run's: it
		// asks for no power-down until the next run reports one (ADR
		// 26-12-09-943 §3).
		if previous == model.SandboxRuntimeStateRunning {
			sandbox.AgentStatusEarlierRun = true
			d.columns = append(d.columns, "agent_status_earlier_run")
		}
	}
	// A sandbox seen coming up again is no longer down from the
	// power-down it asked for: cleared on the transition alone, since
	// the power-down is recorded while the row still reads running,
	// and a report that repeats running is not the sandbox coming back.
	if sandbox.PowerDown != nil && moved &&
		(sandbox.RuntimeState == model.SandboxRuntimeStateStarting || sandbox.RuntimeState == model.SandboxRuntimeStateRunning) {
		sandbox.PowerDown = nil
		d.columns = append(d.columns, "power_down")
	}
	if poolRestartOver(sandbox, previous, reportedAt) {
		sandbox.PoolRestart = nil
		d.columns = append(d.columns, sandboxPoolRestartColumn)
	}
	return pinsDue
}

// takePowerOperation sets the batch's power operation record on a sandbox the
// batch covers (ADR 26-12-12-853 §5). A complete sync covers every sandbox of
// the pool, and clears the record of one it omits. A delta covers the sandboxes
// its list names. A record is the agent's, not an observation of the machine,
// so it changes no runtime state and hands nothing to the reconciler.
func (d *stateReportDecision) takePowerOperation(batch SandboxStateReportBatch, operations map[string]*model.SandboxPowerOperation) {
	next, named := operations[d.sandbox.ID]
	if (!batch.Complete && !named) || !acceptPowerOperationReport(&d.watermark, batch) {
		return
	}
	if !sameJSON(d.sandbox.PowerOperation, next) {
		d.sandbox.PowerOperation = next
		d.columns = append(d.columns, "power_operation")
	}
	d.stampPower(batch)
}

func (d *stateReportDecision) stampState(batch SandboxStateReportBatch) {
	d.state = true
	reportedAt := batch.ReportedAt
	d.watermark.ReportedAt, d.watermark.ReportBoot, d.watermark.ReportSeq = &reportedAt, batch.BootID, batch.Sequence
}

func (d *stateReportDecision) stampPower(batch SandboxStateReportBatch) {
	d.power = true
	reportedAt := batch.ReportedAt
	d.watermark.PowerOperationAt, d.watermark.PowerOperationBoot, d.watermark.PowerOperationReportSeq = &reportedAt, batch.BootID, batch.Sequence
}

// stampOldColumns writes the watermark of a sandbox whose reports have not
// moved.
func (d *stateReportDecision) stampOldColumns(tx *gorm.DB) error {
	columns := map[string]any{}
	if d.state {
		columns["state_reported_at"], columns["state_report_boot"], columns["state_report_seq"] = d.watermark.ReportedAt, d.watermark.ReportBoot, d.watermark.ReportSeq
	}
	if d.power {
		columns["power_operation_reported_at"], columns["power_operation_report_boot"], columns["power_operation_report_seq"] = d.watermark.PowerOperationAt, d.watermark.PowerOperationBoot, d.watermark.PowerOperationReportSeq
	}
	if len(columns) == 0 {
		return nil
	}
	return tx.Model(&model.SandboxReportColumns{}).Where("id = ?", d.sandbox.ID).UpdateColumns(columns).Error
}

// The columns of sandbox_state_watermarks that an accepted state report stamps,
// and those that an accepted power operation report does.
var (
	stateWatermarkColumns = []string{"reported_at", "report_boot", "report_seq"}
	powerWatermarkColumns = []string{"power_operation_reported_at", "power_operation_report_boot", "power_operation_report_seq"}
)

// stampStateWatermarks writes the watermarks of the sandboxes that have moved.
// A batch stamps the same values on all of them, so it takes one statement for
// each set of columns rather than one for each sandbox.
func stampStateWatermarks(tx *gorm.DB, batch SandboxStateReportBatch, watermarks map[string]model.SandboxStateWatermark, decisions map[string]stateReportDecision) error {
	type half struct{ state, power bool }
	stamped := map[half][]string{}
	for id, decision := range decisions {
		if _, moved := watermarks[id]; moved && (decision.state || decision.power) {
			key := half{decision.state, decision.power}
			stamped[key] = append(stamped[key], id)
		}
	}
	for key, ids := range stamped {
		values := stateReportDecision{}
		var columns []string
		if key.state {
			values.stampState(batch)
			columns = append(columns, stateWatermarkColumns...)
		}
		if key.power {
			values.stampPower(batch)
			columns = append(columns, powerWatermarkColumns...)
		}
		for chunk := range slices.Chunk(ids, reportPage) {
			if err := tx.Model(&model.SandboxStateWatermark{}).Where("sandbox_id IN ?", chunk).
				Select(columns).Updates(&values.watermark).Error; err != nil {
				return err
			}
		}
	}
	return nil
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
func acceptSandboxStateReport(watermark *model.SandboxStateWatermark, batch SandboxStateReportBatch) bool {
	if watermark.ReportBoot == batch.BootID {
		return batch.Sequence > watermark.ReportSeq
	}
	if watermark.ReportedAt == nil {
		return true
	}
	return !batch.ReportedAt.Before(*watermark.ReportedAt)
}

// acceptPowerOperationReport is acceptSandboxStateReport's rule for the power
// operation's own watermark: sequence within one boot, time across boots. It is
// apart from the runtime state's because a delta can carry either list alone.
func acceptPowerOperationReport(watermark *model.SandboxStateWatermark, batch SandboxStateReportBatch) bool {
	if watermark.PowerOperationBoot == batch.BootID {
		return batch.Sequence > watermark.PowerOperationReportSeq
	}
	if watermark.PowerOperationAt == nil {
		return true
	}
	return !batch.ReportedAt.Before(*watermark.PowerOperationAt)
}

// namedIDs are the sandboxes either of a batch's lists names, in ID order.
func (batch SandboxStateReportBatch) namedIDs() []string {
	named := make(map[string]struct{}, len(batch.Reports)+len(batch.PowerOperations))
	for _, report := range batch.Reports {
		named[report.SandboxID] = struct{}{}
	}
	for _, report := range batch.PowerOperations {
		named[report.SandboxID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(named))
}

// sandboxIDsForStateReport is the sandboxes of the pool that a batch can act
// on, in ID order: all of them for a complete sync, and for a delta those that
// either of its lists names. Chunking keeps large reports below the databases'
// bind parameter limits.
func sandboxIDsForStateReport(tx *gorm.DB, projectID string, batch SandboxStateReportBatch) ([]string, error) {
	hosted := tx.Model(&model.Sandbox{}).Where("project_id = ? AND pool_id = ?", projectID, batch.PoolID).Order("id")
	var ids []string
	if batch.Complete {
		err := hosted.Pluck("id", &ids).Error
		return ids, err
	}
	for chunk := range slices.Chunk(batch.namedIDs(), reportPage) {
		var found []string
		if err := hosted.Session(&gorm.Session{}).Where("id IN ?", chunk).Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		ids = append(ids, found...)
	}
	return ids, nil
}

// lockStateWatermarks locks the watermarks of the sandboxes given, which are in
// ID order, so that two batches take them in the same order.
func lockStateWatermarks(tx *gorm.DB, ids []string) (map[string]model.SandboxStateWatermark, error) {
	out := make(map[string]model.SandboxStateWatermark, len(ids))
	for chunk := range slices.Chunk(ids, reportPage) {
		var rows []model.SandboxStateWatermark
		if err := tx.Clauses(locking(lockorder.NoKeyUpdate)).Where("sandbox_id IN ?", chunk).
			Order("sandbox_id").Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.SandboxID] = row
		}
	}
	return out, nil
}

// oldStateWatermarks reads the watermarks of sandboxes whose reports have not
// moved.
func oldStateWatermarks(tx *gorm.DB, ids []string) (map[string]model.SandboxStateWatermark, error) {
	out := make(map[string]model.SandboxStateWatermark, len(ids))
	for chunk := range slices.Chunk(ids, reportPage) {
		var rows []model.SandboxReportColumns
		if err := tx.Select("id", "state_reported_at", "state_report_boot", "state_report_seq",
			"power_operation_reported_at", "power_operation_report_boot", "power_operation_report_seq").
			Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ID] = row.Watermark()
		}
	}
	return out, nil
}

// sandboxesForStateReport reads what a batch decides from, of the sandboxes
// given, in the ID order they are given in. With lock it locks them, and the
// batch may write them: what it writes over a row has to be decided from that
// row locked. The event counter comes after them, as the last lock of every
// transaction (sandbox_events.go).
func sandboxesForStateReport(tx *gorm.DB, ids []string, lock bool) ([]model.Sandbox, error) {
	query := tx.Select("id", "project_id", "desired_state", "state", "runtime_state", "runtime_state_changed_at",
		"agent_probe_at", "agent_unreachable", "agent_status_earlier_run", "started_from", "pin_refresh", "power_down",
		"power_operation", sandboxPoolRestartColumn).Order("id")
	if lock {
		query = query.Clauses(locking(lockorder.NoKeyUpdate))
	}
	var sandboxes []model.Sandbox
	for chunk := range slices.Chunk(ids, reportPage) {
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
	// sandboxes in (sandboxesForStateReport): two transactions that lock several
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
