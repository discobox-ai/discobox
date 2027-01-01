package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/agentreport"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// Before model.ServerLevelSandboxReports, a sandbox's reports were columns of
// its sandboxes row (model.SandboxReportColumns). An older server still reads
// and writes them there, so a sandbox's reports move to their own tables only
// once no older server is live. Until then, old and new servers alike use the
// old columns (ADR 26-12-31-025 §5).
//
// A sandbox has moved when its report rows exist. Until it has, its
// agent_facts is null, and its facts are read out of agent_status when it is
// loaded (loadUnmovedFacts).
//
// An older server can return after sandboxes have moved, and then writes their
// old columns. The merge keeps the later copy of each report.

// recordUnmovedAgentStatusTx records an agent status report in the old
// columns, as a release before the report tables does. The transaction holds
// the sandbox's row.
func (s *Store) recordUnmovedAgentStatusTx(tx *gorm.DB, report SandboxAgentStatusReport) error {
	columns := map[string]any{"agent_unreachable": nil}
	query := tx.Model(&model.Sandbox{}).Where("id = ?", report.SandboxID)
	if report.PoolID != "" {
		query = query.Where("pool_id = ?", report.PoolID)
	}
	if !report.ProbeAt.IsZero() {
		columns["agent_probe_at"] = report.ProbeAt
		query = query.Where("(agent_probe_at IS NULL OR agent_probe_at <= ?)", report.ProbeAt)
	}
	if report.Unreachable != "" {
		columns["agent_unreachable"] = report.Unreachable
		query = query.Where("runtime_state = ?", model.SandboxRuntimeStateRunning)
	} else {
		columns["agent_status"] = report.Status
		columns["agent_status_observed_at"] = report.ObservedAt
		columns["agent_status_earlier_run"] = false
		if report.LastActiveAt != nil {
			columns["last_active_at"] = gorm.Expr(
				"CASE WHEN last_active_at IS NULL OR last_active_at < ? THEN ? ELSE last_active_at END",
				*report.LastActiveAt, *report.LastActiveAt)
		}
	}
	result := query.UpdateColumns(columns)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	if report.Unreachable != "" {
		s.sandboxChanged(report.SandboxID)
		return nil
	}
	s.sandboxStatusChanged(report.SandboxID)
	if report.Meta == nil {
		return nil
	}
	written, err := metaColumns(*report.Meta, report.ObservedAt)
	if err != nil {
		return err
	}
	return s.recordUnmovedMetaTx(tx, report.SandboxID, written, report.ObservedAt)
}

// recordUnmovedMetaTx records a name, description and tags observed at
// observedAt, when nothing later is recorded.
func (s *Store) recordUnmovedMetaTx(tx *gorm.DB, sandboxID string, columns map[string]any, observedAt time.Time) error {
	result := tx.Model(&model.Sandbox{}).
		Where("id = ?", sandboxID).
		Where("meta_observed_at IS NULL OR meta_observed_at < ?", observedAt).
		UpdateColumns(columns)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		s.sandboxChanged(sandboxID)
	}
	return nil
}

// loadUnmovedFacts fills the facts of the sandboxes given that have none, from
// the agent status in the old column. It takes no query when every sandbox has
// moved. The sandboxes must have been read with agent_facts and meta_name, or
// every one of them looks unmoved, and the title of a named one is kept.
func loadUnmovedFacts(db *gorm.DB, sandboxes ...*model.Sandbox) error {
	unmoved := map[string]*model.Sandbox{}
	var ids []string
	for _, sandbox := range sandboxes {
		if sandbox.AgentFacts == nil {
			unmoved[sandbox.ID] = sandbox
			ids = append(ids, sandbox.ID)
		}
	}
	for chunk := range slices.Chunk(ids, reportPage) {
		var rows []struct {
			ID          string
			AgentStatus model.RawJSON
			AgentFacts  *model.SandboxAgentFacts `gorm:"serializer:json"`
		}
		if err := db.Session(&gorm.Session{NewDB: true}).Table("sandboxes").Select("id", "agent_status", "agent_facts").
			Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			sandbox := unmoved[row.ID]
			// It moved after it was read.
			if row.AgentFacts != nil {
				sandbox.AgentFacts = row.AgentFacts
				continue
			}
			sandbox.AgentFacts = model.SandboxAgentFactsOf(row.AgentStatus, sandbox.GivenName() != "")
		}
	}
	return nil
}

// withUnmovedFacts is loadUnmovedFacts for a read of one sandbox.
func withUnmovedFacts(db *gorm.DB, sandbox *model.Sandbox, err error) (*model.Sandbox, error) {
	if err != nil {
		return nil, err
	}
	return sandbox, loadUnmovedFacts(db, sandbox)
}

// MoveReportedSandboxes moves the reports of the sandboxes a state report
// covers that have not moved. The state report calls it before its own
// transaction, because that one locks report rows before sandboxes, and a move
// must lock the sandbox first. While an older server is live it moves nothing.
func (s *Store) MoveReportedSandboxes(ctx context.Context, batch SandboxStateReportBatch) error {
	read, err := s.getCurrentRead(ctx)
	if err != nil {
		return err
	}
	unmoved := read.Model(&model.Sandbox{}).
		Where("pool_id = ? AND NOT EXISTS (?)", batch.PoolID,
			read.Session(&gorm.Session{NewDB: true}).Model(&model.SandboxStateWatermark{}).Select("1").Where("sandbox_state_watermarks.sandbox_id = sandboxes.id")).
		Order("id")
	var ids []string
	if batch.Complete {
		err = unmoved.Pluck("id", &ids).Error
	} else {
		for chunk := range slices.Chunk(batch.namedIDs(), reportPage) {
			var found []string
			if err = unmoved.Session(&gorm.Session{}).Where("id IN ?", chunk).Pluck("id", &found).Error; err != nil {
				break
			}
			ids = append(ids, found...)
		}
	}
	if err != nil {
		return err
	}
	for _, id := range ids {
		moved, err := s.moveSandboxReports(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && !moved {
			return nil // An older server is live, for the rest of them too.
		}
	}
	return nil
}

// moveSandboxReports moves a sandbox's reports out of its sandboxes row, and
// reports whether they are in their own tables now. They are not while an older
// server is live. It answers ErrNotFound when the sandbox is gone.
func (s *Store) moveSandboxReports(ctx context.Context, sandboxID string) (bool, error) {
	moved := false
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		moved = false
		// The one transaction that locks the sandbox before its report rows:
		// there are none to lock yet.
		sandbox, columns, err := lockReportColumnsTx(tx, sandboxID)
		if err != nil {
			return err
		}
		if err := requireUnmovedTx(tx, []string{sandboxID}); err != nil {
			if errors.Is(err, ErrSandboxReportsMoved) {
				moved = true
				return nil
			}
			return err
		}
		older, err := cluster.OlderServersLive(tx, model.ServerLevelSandboxReports)
		if err != nil || older {
			return err
		}
		reports := columns.Reports()
		reports.Agent.Status = reducedStatus(reports.Agent.Status)
		// Its last probe, which the sandboxes row no longer records.
		reports.Agent.ProbeAt = sandbox.AgentProbeAt
		if err := insertSandboxReportsTx(tx, reports); err != nil {
			return err
		}
		written := retiredDocumentColumns()
		if err := addFactsColumn(written, nil, model.SandboxAgentFactsOf(reports.Agent.Status, sandbox.GivenName() != "")); err != nil {
			return err
		}
		if err := tx.Model(&model.SandboxReportColumns{}).Where("id = ?", sandboxID).UpdateColumns(written).Error; err != nil {
			return err
		}
		moved = true
		return nil
	})
	return moved, err
}

// reducedStatus is the part of an agent status that is kept. What an earlier
// release stored is not trusted to be a status: a document that cannot be
// reduced is no report.
func reducedStatus(status model.RawJSON) model.RawJSON {
	report, err := agentreport.Reduce(status)
	if err != nil {
		return nil
	}
	return model.RawJSON(report)
}

// retiredDocumentColumns clears the two documents and their observation times.
// The old state report columns are left as they are: they stop an older server
// that returns from accepting a state report from before the move.
func retiredDocumentColumns() map[string]any {
	return map[string]any{"agent_status": nil, "agent_status_observed_at": nil, "resources": nil, "resources_observed_at": nil}
}

// lockReportColumnsTx locks a sandbox and reads its old report columns and what
// its facts are computed with.
func lockReportColumnsTx(tx *gorm.DB, sandboxID string) (*model.Sandbox, *model.SandboxReportColumns, error) {
	var sandbox model.Sandbox
	if err := tx.Select(sandboxFactColumns).Clauses(locking(lockorder.NoKeyUpdate)).
		Where("id = ?", sandboxID).Take(&sandbox).Error; err != nil {
		return nil, nil, mapNotFound(err)
	}
	var columns model.SandboxReportColumns
	if err := tx.Where("id = ?", sandboxID).Take(&columns).Error; err != nil {
		return nil, nil, mapNotFound(err)
	}
	return &sandbox, &columns, nil
}

// sandboxReportTimes is what says whether a sandbox's reports must move or
// merge, without either document.
type sandboxReportTimes struct {
	ID                       string
	Moved                    bool
	HasDocument              bool
	AgentStatusObservedAt    *time.Time
	ResourcesObservedAt      *time.Time
	StateReportedAt          *time.Time
	StateReportBoot          string
	StateReportSeq           int64
	PowerOperationReportedAt *time.Time
	PowerOperationReportBoot string
	PowerOperationReportSeq  int64

	AgentObservedAt    *time.Time
	ResourceObservedAt *time.Time
	ReportedAt         *time.Time
	ReportBoot         string
	ReportSeq          int64
	OperationAt        *time.Time
	OperationBoot      string
	OperationSeq       int64
}

func (t sandboxReportTimes) old() model.SandboxStateWatermark {
	return model.SandboxReportColumns{
		ID: t.ID, StateReportedAt: t.StateReportedAt, StateReportBoot: t.StateReportBoot, StateReportSeq: t.StateReportSeq,
		PowerOperationReportedAt: t.PowerOperationReportedAt, PowerOperationReportBoot: t.PowerOperationReportBoot, PowerOperationReportSeq: t.PowerOperationReportSeq,
	}.Watermark()
}

func (t sandboxReportTimes) held() model.SandboxStateWatermark {
	return model.SandboxStateWatermark{
		SandboxID: t.ID, ReportedAt: t.ReportedAt, ReportBoot: t.ReportBoot, ReportSeq: t.ReportSeq,
		PowerOperationAt: t.OperationAt, PowerOperationBoot: t.OperationBoot, PowerOperationReportSeq: t.OperationSeq,
	}
}

// mustMerge reports whether an older server left a later report in the old
// columns, or, when clearing, any document.
func (t sandboxReportTimes) mustMerge(clearing bool) bool {
	return laterTime(t.AgentStatusObservedAt, t.AgentObservedAt) ||
		laterTime(t.ResourcesObservedAt, t.ResourceObservedAt) ||
		laterStateReport(t.old(), t.held()) || laterPowerReport(t.old(), t.held()) ||
		(clearing && t.HasDocument)
}

// laterStateReport reports whether the state report one watermark records would
// be accepted over the other's.
func laterStateReport(old, held model.SandboxStateWatermark) bool {
	return old.ReportedAt != nil && acceptSandboxStateReport(&held,
		SandboxStateReportBatch{BootID: old.ReportBoot, Sequence: old.ReportSeq, ReportedAt: *old.ReportedAt})
}

// laterPowerReport is laterStateReport for the power operation report.
func laterPowerReport(old, held model.SandboxStateWatermark) bool {
	return old.PowerOperationAt != nil && acceptPowerOperationReport(&held,
		SandboxStateReportBatch{BootID: old.PowerOperationBoot, Sequence: old.PowerOperationReportSeq, ReportedAt: *old.PowerOperationAt})
}

// sandboxReportTimesAfter reads a page of sandboxes in ID order.
func sandboxReportTimesAfter(db *gorm.DB, after string) ([]sandboxReportTimes, error) {
	var rows []sandboxReportTimes
	err := db.Table("sandboxes").
		Select(`sandboxes.id, w.sandbox_id IS NOT NULL AS moved,
			(sandboxes.agent_status IS NOT NULL OR sandboxes.resources IS NOT NULL
				OR sandboxes.agent_status_observed_at IS NOT NULL OR sandboxes.resources_observed_at IS NOT NULL) AS has_document,
			sandboxes.agent_status_observed_at, sandboxes.resources_observed_at,
			sandboxes.state_reported_at, sandboxes.state_report_boot, sandboxes.state_report_seq,
			sandboxes.power_operation_reported_at, sandboxes.power_operation_report_boot, sandboxes.power_operation_report_seq,
			a.observed_at AS agent_observed_at, r.observed_at AS resource_observed_at,
			w.reported_at, COALESCE(w.report_boot, '') AS report_boot, COALESCE(w.report_seq, 0) AS report_seq,
			w.power_operation_reported_at AS operation_at, COALESCE(w.power_operation_report_boot, '') AS operation_boot,
			COALESCE(w.power_operation_report_seq, 0) AS operation_seq`).
		Joins("LEFT JOIN sandbox_state_watermarks w ON w.sandbox_id = sandboxes.id").
		Joins("LEFT JOIN sandbox_agent_reports a ON a.sandbox_id = sandboxes.id").
		Joins("LEFT JOIN sandbox_resource_reports r ON r.sandbox_id = sandboxes.id").
		Where("sandboxes.id > ?", after).Order("sandboxes.id").Limit(reportPage).Scan(&rows).Error
	return rows, err
}

// MergeSandboxReports keeps the later copy of every report that an older server
// wrote to the old columns of a sandbox that has moved. database.Migrate runs
// it at every start, before BackfillSandboxEvents reads the facts it computes.
// It moves no sandbox and clears no old document, since an older server may be
// live.
func MergeSandboxReports(db *gorm.DB) error {
	s := New(db, db)
	// As in BackfillSandboxEvents: the events that it records must reach an
	// older server.
	s.older.Store(true)
	return eachSandboxReportTimes(db, func(times sandboxReportTimes) error {
		if !times.Moved || !times.mustMerge(false) {
			return nil
		}
		return s.mergeSandboxReports(db.Statement.Context, times.ID, false)
	})
}

// eachSandboxReportTimes runs fn for every sandbox, and goes on after an error
// with the next one.
func eachSandboxReportTimes(db *gorm.DB, fn func(sandboxReportTimes) error) error {
	var errs []error
	for after := ""; ; {
		page, err := sandboxReportTimesAfter(db, after)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, times := range page {
			if err := fn(times); err != nil && !errors.Is(err, ErrNotFound) {
				errs = append(errs, fmt.Errorf("sandbox %s: %w", times.ID, err))
			}
		}
		if len(page) < reportPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// mergeSandboxReports merges one sandbox that has moved. clearing also clears
// the old documents, unless an older server is live by then.
func (s *Store) mergeSandboxReports(ctx context.Context, sandboxID string, clearing bool) error {
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		moved, err := lockSandboxReportsTx(tx, sandboxID)
		if err != nil || !moved {
			return err
		}
		sandbox, columns, err := lockReportColumnsTx(tx, sandboxID)
		if err != nil {
			return err
		}
		held := map[string]model.SandboxReports{}
		if err := readMovedReports(tx, []string{sandboxID}, held); err != nil {
			return err
		}
		old, reports := columns.Reports(), held[sandboxID]

		written := map[string]any{}
		if laterTime(old.Agent.ObservedAt, reports.Agent.ObservedAt) {
			reports.Agent.Status = reducedStatus(old.Agent.Status)
			reports.Agent.ObservedAt = old.Agent.ObservedAt
			if err := tx.Select("status", "observed_at").Updates(&reports.Agent).Error; err != nil {
				return err
			}
			if err := addFactsColumn(written, sandbox.AgentFacts, model.SandboxAgentFactsOf(reports.Agent.Status, sandbox.GivenName() != "")); err != nil {
				return err
			}
		}
		if laterTime(old.Resources.ObservedAt, reports.Resources.ObservedAt) {
			if err := tx.Select("resources", "observed_at").Updates(&old.Resources).Error; err != nil {
				return err
			}
		}
		var stamped []string
		if laterStateReport(old.State, reports.State) {
			stamped = append(stamped, stateWatermarkColumns...)
		}
		if laterPowerReport(old.State, reports.State) {
			stamped = append(stamped, powerWatermarkColumns...)
		}
		if len(stamped) > 0 {
			if err := tx.Select(stamped).Updates(&old.State).Error; err != nil {
				return err
			}
		}
		if clearing && (old.Agent.Status != nil || old.Agent.ObservedAt != nil || old.Resources.Resources != nil || old.Resources.ObservedAt != nil) {
			older, err := cluster.OlderServersLive(tx, model.ServerLevelSandboxReports)
			if err != nil {
				return err
			}
			if !older {
				for column, value := range retiredDocumentColumns() {
					written[column] = value
				}
			}
		}
		if len(written) == 0 {
			return nil
		}
		if err := tx.Model(&model.SandboxReportColumns{}).Where("id = ?", sandboxID).UpdateColumns(written).Error; err != nil {
			return err
		}
		if _, changed := written["agent_facts"]; changed {
			txStore.sandboxChanged(sandboxID)
		}
		return nil
	})
}

// SettleSandboxReports is the pass one server at a time makes every minute
// (ADR 26-12-31-025 §5). It moves the reports of every sandbox that has not
// moved, merges what an older server wrote for those that have, and deletes the
// report rows of a sandbox that an older server deleted. It then corrects every
// sandbox event that does not match its sandbox, such as after a change of
// which harness config owns a refused secret (noteRejectionsTx), and drops the
// table of inventories that releases before this one kept.
//
// While an older server is live it moves nothing and corrects no event: the two
// releases would keep replacing each other's.
func (s *Store) SettleSandboxReports(ctx context.Context) error {
	read, err := s.getCurrentRead(ctx)
	if err != nil {
		return err
	}
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	older, err := cluster.OlderServersLive(write, model.ServerLevelSandboxReports)
	if err != nil {
		return err
	}
	errs := []error{eachSandboxReportTimes(read, func(times sandboxReportTimes) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if times.Moved {
			if !times.mustMerge(!older) {
				return nil
			}
			return s.mergeSandboxReports(ctx, times.ID, !older)
		}
		if older {
			return nil
		}
		_, err := s.moveSandboxReports(ctx, times.ID)
		return err
	}), s.deleteOrphanSandboxReports(ctx)}
	if !older {
		errs = append(errs, s.correctSandboxEvents(ctx, read), s.dropSandboxInventories(ctx))
	}
	return errors.Join(errs...)
}

// dropSandboxInventories drops sandbox_inventories, which held what each
// sandbox's execs, services, tools and screens last were (ADR 26-12-31-025
// §6). An older server writes it, and creates it again when it starts, so it is
// dropped only while none is live, and looked for on every pass.
func (s *Store) dropSandboxInventories(ctx context.Context) error {
	const table = "sandbox_inventories"
	write, err := s.getWrite(ctx)
	if err != nil || !write.Migrator().HasTable(table) {
		return err
	}
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		older, err := cluster.OlderServersLive(tx, model.ServerLevelSandboxReports)
		if err != nil || older {
			return err
		}
		return tx.Migrator().DropTable(table)
	})
}

// deleteOrphanSandboxReports deletes the report rows whose sandbox is gone. A
// sandbox's rows are inserted in the transaction that inserts or locks the
// sandbox, so rows without one are never a sandbox being made.
func (s *Store) deleteOrphanSandboxReports(ctx context.Context) error {
	read, err := s.getCurrentRead(ctx)
	if err != nil {
		return err
	}
	orphans := map[string]struct{}{}
	for _, table := range []string{"sandbox_agent_reports", "sandbox_resource_reports", "sandbox_state_watermarks"} {
		var ids []string
		if err := read.Table(table).Where("NOT EXISTS (?)",
			read.Model(&model.Sandbox{}).Select("1").Where("sandboxes.id = "+table+".sandbox_id")).
			Limit(reportPage).Pluck("sandbox_id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			orphans[id] = struct{}{}
		}
	}
	for id := range orphans {
		if err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
			if _, err := lockSandboxReportsTx(tx, id); err != nil {
				return err
			}
			return deleteSandboxReportsTx(tx, id)
		}); err != nil {
			return err
		}
	}
	return nil
}
