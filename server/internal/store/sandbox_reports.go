package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The agent status report and the resource report of a sandbox each write a
// row of their own (model.SandboxAgentReport, model.SandboxResourceReport),
// and the sandboxes row only when something the server acts on changed
// (ADR 26-12-31-025 §4). A transaction that needs both a report row and the
// sandboxes row locks the report row first. sandbox_reports_move.go has the
// sandboxes whose reports are still in the sandboxes row.

var (
	// errSandboxNotMoved is a report that found no report rows: the sandbox's
	// reports are still in its sandboxes row, or the sandbox is gone.
	errSandboxNotMoved = errors.New("the sandbox's reports have not moved to their own tables")

	// ErrSandboxReportsMoved is a write that locked a sandbox to use the old
	// columns and then found that another transaction had moved its reports.
	// The sandbox is locked and its report rows are not, which is the wrong
	// order, so the whole transaction ends and the write starts again.
	ErrSandboxReportsMoved = errors.New("the sandbox's reports moved to their own tables during the write")
)

// reportAttempts bounds how often a write starts again because a sandbox's
// reports moved during it. They move once, so a second attempt succeeds.
const reportAttempts = 4

// SandboxAgentStatusReport is one poll of a sandbox's agent by the pool agent
// that hosts it (ADR 0030): the status the agent answered with, or why it did
// not answer.
type SandboxAgentStatusReport struct {
	ProjectID string
	// PoolID is the reporting pool. When set, the sandbox must be on it.
	PoolID    string
	SandboxID string
	// Status is the part of the agent's status that is kept
	// (agentreport.Reduce).
	Status     model.RawJSON
	ObservedAt time.Time
	// LastActiveAt is the newest client access the status carried: an attach,
	// a keystroke, or a client attached when it was observed.
	LastActiveAt *time.Time
	// ProbeAt is when the pool asked the agent. Zero from a pool that does
	// not say, whose report is then not ordered against others.
	ProbeAt time.Time
	// Unreachable is why the agent did not answer. When set, nothing but
	// ProbeAt is read.
	Unreachable string
	// Meta is the name, description and tags the status carried, or nil when
	// it carried none.
	Meta *sandboxmeta.Meta
}

// UpdateSandboxAgentStatus records a poll of a sandbox's agent. It deliberately
// does not go through UpdateSandbox/WithGeneration: this is telemetry, not part
// of the desired/observed generation contract, so gating it on generation would
// make a polling write fail against unrelated reconciliation. Nor does it stamp
// updated_at: it is a heartbeat on every running sandbox.
//
// It writes the sandbox's report row every time. It writes and locks the
// sandboxes row only when the report changes its facts (model.SandboxAgentFacts),
// its name, description or tags, or whether its agent can be reached. The
// sandbox's events report those, so a change is recorded like any other
// (ADR 26-10-29-316 §2).
//
// It answers ErrNotFound for a sandbox that is not the pool's, for a probe
// older than the last one recorded or than the sandbox's last power
// transition, and for an unreachable agent of a sandbox that is not running.
// Nothing is then written.
func (s *Store) UpdateSandboxAgentStatus(ctx context.Context, report SandboxAgentStatusReport) error {
	report.ObservedAt = report.ObservedAt.UTC()
	return s.onSandboxReports(ctx, report.ProjectID, report.SandboxID, func(txStore *Store, tx *gorm.DB) error {
		return txStore.recordAgentStatusTx(tx, report)
	}, func(txStore *Store, tx *gorm.DB) error {
		return txStore.recordUnmovedAgentStatusTx(tx, report)
	})
}

// onSandboxReports runs moved in a transaction. When moved finds that the
// sandbox has no report rows, it moves the sandbox's reports and runs moved
// again. While an older server is live they cannot move, and unmoved runs
// instead, with the sandbox locked.
func (s *Store) onSandboxReports(ctx context.Context, projectID, sandboxID string, moved, unmoved func(txStore *Store, tx *gorm.DB) error) error {
	var err error
	for range reportAttempts {
		if err = s.inSandboxTx(ctx, moved); !errors.Is(err, errSandboxNotMoved) {
			return err
		}
		var done bool
		if done, err = s.moveSandboxReports(ctx, sandboxID); err != nil {
			return err
		}
		if done {
			continue
		}
		err = s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
			// The report may write the sandbox twice, and the second write
			// checks the project.
			if err := holdProject(tx, projectID); err != nil {
				return err
			}
			if err := requireRowTx(tx.Model(&model.Sandbox{}).Clauses(locking(lockorder.NoKeyUpdate)).
				Where("project_id = ? AND id = ?", projectID, sandboxID)); err != nil {
				return err
			}
			if err := requireUnmovedTx(tx, []string{sandboxID}); err != nil {
				return err
			}
			return unmoved(txStore, tx)
		})
		if !errors.Is(err, ErrSandboxReportsMoved) {
			return err
		}
	}
	return err
}

// requireUnmovedTx answers ErrSandboxReportsMoved when one of the sandboxes
// given, which the transaction has locked, has report rows.
func requireUnmovedTx(tx *gorm.DB, sandboxIDs []string) error {
	moved, err := countMoved(tx, sandboxIDs)
	if err == nil && moved > 0 {
		return ErrSandboxReportsMoved
	}
	return err
}

// countMoved is how many of the sandboxes given have report rows.
func countMoved(tx *gorm.DB, sandboxIDs []string) (int, error) {
	total := 0
	for chunk := range slices.Chunk(sandboxIDs, reportPage) {
		var moved int64
		if err := tx.Model(&model.SandboxStateWatermark{}).Where("sandbox_id IN ?", chunk).Count(&moved).Error; err != nil {
			return 0, err
		}
		total += int(moved)
	}
	return total, nil
}

// sandboxFactColumns are the columns of a sandbox that an agent status report
// is compared with.
var sandboxFactColumns = []string{
	"id", "runtime_state", "agent_probe_at", "agent_unreachable", "agent_status_earlier_run", "agent_facts",
	"meta_name", "description", "tags", "meta_observed_at",
}

// lockAgentReportTx locks a sandbox's agent report and reads what orders the
// next one. It leaves out the status document.
func lockAgentReportTx(tx *gorm.DB, sandboxID string) (*model.SandboxAgentReport, error) {
	var rows []model.SandboxAgentReport
	if err := tx.Select("sandbox_id", "observed_at", "probe_at", "meta_observed_at", "last_active_at").
		Clauses(locking(lockorder.NoKeyUpdate)).
		Where("sandbox_id = ?", sandboxID).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errSandboxNotMoved
	}
	return &rows[0], nil
}

func (s *Store) recordAgentStatusTx(tx *gorm.DB, report SandboxAgentStatusReport) error {
	held, err := lockAgentReportTx(tx, report.SandboxID)
	if err != nil {
		return err
	}
	if !report.ProbeAt.IsZero() && held.ProbeAt != nil && held.ProbeAt.After(report.ProbeAt) {
		return ErrNotFound
	}
	// Read without a lock first. Only a report that changes the row locks it,
	// and then decides again from what it reads: a power transition, which
	// refuses this report, may have committed in between.
	read := func(lock bool) (*model.Sandbox, error) {
		query := tx.Select(sandboxFactColumns).Where("project_id = ? AND id = ?", report.ProjectID, report.SandboxID)
		if report.PoolID != "" {
			query = query.Where("pool_id = ?", report.PoolID)
		}
		if lock {
			query = query.Clauses(locking(lockorder.NoKeyUpdate))
		}
		var sandbox model.Sandbox
		if err := query.Take(&sandbox).Error; err != nil {
			return nil, mapNotFound(err)
		}
		if !report.ProbeAt.IsZero() && sandbox.AgentProbeAt != nil && sandbox.AgentProbeAt.After(report.ProbeAt) {
			return nil, ErrNotFound
		}
		if report.Unreachable != "" && sandbox.RuntimeState != model.SandboxRuntimeStateRunning {
			return nil, ErrNotFound
		}
		return &sandbox, nil
	}
	sandbox, err := read(false)
	if err != nil {
		return err
	}
	columns, err := agentStatusChanges(sandbox, held, report)
	if err != nil {
		return err
	}
	if len(columns) > 0 {
		if sandbox, err = read(true); err != nil {
			return err
		}
		if columns, err = agentStatusChanges(sandbox, held, report); err != nil {
			return err
		}
	}
	if len(columns) > 0 {
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", report.SandboxID).UpdateColumns(columns).Error; err != nil {
			return err
		}
		if onlyAgentStatusColumns(columns) {
			s.sandboxStatusChanged(report.SandboxID)
		} else {
			s.sandboxChanged(report.SandboxID)
		}
	}
	next := map[string]any{}
	if !report.ProbeAt.IsZero() {
		next["probe_at"] = report.ProbeAt
	}
	if report.Unreachable == "" {
		next["status"] = report.Status
		next["observed_at"] = report.ObservedAt
		if report.LastActiveAt != nil && laterTime(report.LastActiveAt, held.LastActiveAt) {
			next["last_active_at"] = *report.LastActiveAt
		}
		if report.Meta != nil && laterTime(&report.ObservedAt, held.MetaObservedAt) {
			next["meta_observed_at"] = report.ObservedAt
		}
	}
	if len(next) == 0 {
		return nil
	}
	return tx.Model(&model.SandboxAgentReport{}).Where("sandbox_id = ?", report.SandboxID).UpdateColumns(next).Error
}

// agentStatusChanges is the columns of the sandboxes row that an accepted
// report changes, with their new values. held is the sandbox's agent report as
// it was before this one.
func agentStatusChanges(sandbox *model.Sandbox, held *model.SandboxAgentReport, report SandboxAgentStatusReport) (map[string]any, error) {
	columns := map[string]any{}
	if report.Unreachable != "" {
		if sandbox.AgentUnreachable == nil || *sandbox.AgentUnreachable != report.Unreachable {
			columns["agent_unreachable"] = report.Unreachable
		}
		return columns, nil
	}
	if sandbox.AgentUnreachable != nil {
		columns["agent_unreachable"] = nil
	}
	if sandbox.AgentStatusEarlierRun {
		columns["agent_status_earlier_run"] = false
	}
	named := sandbox.GivenName() != ""
	if report.Meta != nil && laterTime(&report.ObservedAt, held.MetaObservedAt) && laterTime(&report.ObservedAt, sandbox.MetaObservedAt) &&
		!sameMeta(sandbox, *report.Meta) {
		written, err := metaColumns(*report.Meta, report.ObservedAt)
		if err != nil {
			return nil, err
		}
		maps.Copy(columns, written)
		named = metaNamed(*report.Meta)
	}
	return columns, addFactsColumn(columns, sandbox.AgentFacts, model.SandboxAgentFactsOf(report.Status, named))
}

// addFactsColumn adds agent_facts to columns when next differs from held. The
// value is encoded here, because a column-map update does not apply the
// field's serializer.
func addFactsColumn(columns map[string]any, held, next *model.SandboxAgentFacts) error {
	if held.Equal(next) {
		return nil
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	columns["agent_facts"] = string(encoded)
	return nil
}

// onlyAgentStatusColumns reports whether a write changes only what an agent
// status says, which leaves the sandbox's approvals and refusals as they were
// (sandboxStatusChanged).
func onlyAgentStatusColumns(columns map[string]any) bool {
	for column := range columns {
		if column != "agent_facts" && column != "agent_status_earlier_run" {
			return false
		}
	}
	return true
}

// laterTime reports whether at is after held, or the first time there is.
func laterTime(at, held *time.Time) bool {
	return at != nil && (held == nil || at.After(*held))
}

// sameMeta reports whether a sandbox already has the name, description and
// tags given. No name and an empty one are the same, and so are no tags and an
// empty map.
func sameMeta(sandbox *model.Sandbox, meta sandboxmeta.Meta) bool {
	value := func(held *string) string {
		if held == nil {
			return ""
		}
		return *held
	}
	return value(sandbox.MetaName) == meta.Name && value(sandbox.Description) == meta.Description && maps.Equal(sandbox.Tags, meta.Tags)
}

func metaNamed(meta sandboxmeta.Meta) bool {
	sandbox := model.Sandbox{MetaName: &meta.Name}
	return sandbox.GivenName() != ""
}

// metaColumns are the columns that hold a sandbox's name, description and
// tags, as observed at observedAt.
func metaColumns(meta sandboxmeta.Meta, observedAt time.Time) (map[string]any, error) {
	tags := meta.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	// Encoded here rather than left to the field's serializer, which a
	// column-map update does not apply.
	encoded, err := json.Marshal(tags)
	if err != nil {
		return nil, err
	}
	columns := map[string]any{"meta_name": nil, "description": nil, "tags": string(encoded), "meta_observed_at": observedAt}
	if meta.Name != "" {
		columns["meta_name"] = meta.Name
	}
	if meta.Description != "" {
		columns["description"] = meta.Description
	}
	return columns, nil
}

// UpdateSandboxMeta records the name, description and tags a sandbox answered
// an edit with, observed at observedAt on the sandbox's own clock (ADR 0136).
// A status report carries them too (SandboxAgentStatusReport.Meta), so either
// is written only when it was observed later than what is recorded: a poll that
// read the file before an edit must not undo the edit by arriving after it. An
// answer that loses that race is not an error, since something newer is
// already recorded.
//
// Like a status report it is an observation, so it neither goes through the
// generation contract nor stamps updated_at.
func (s *Store) UpdateSandboxMeta(ctx context.Context, projectID, sandboxID string, meta sandboxmeta.Meta, observedAt time.Time) error {
	observedAt = observedAt.UTC()
	columns, err := metaColumns(meta, observedAt)
	if err != nil {
		return err
	}
	err = s.onSandboxReports(ctx, projectID, sandboxID, func(txStore *Store, tx *gorm.DB) error {
		held, err := lockAgentReportTx(tx, sandboxID)
		if err != nil {
			return err
		}
		var sandbox model.Sandbox
		if err := tx.Select(sandboxFactColumns).Clauses(locking(lockorder.NoKeyUpdate)).
			Where("project_id = ? AND id = ?", projectID, sandboxID).Take(&sandbox).Error; err != nil {
			return mapNotFound(err)
		}
		if !laterTime(&observedAt, held.MetaObservedAt) || !laterTime(&observedAt, sandbox.MetaObservedAt) {
			return nil
		}
		// The terminal's title is a fact only while the sandbox has no name,
		// so an edit that adds or removes the name changes the facts.
		if named := metaNamed(meta); named != (sandbox.GivenName() != "") {
			var report model.SandboxAgentReport
			if err := tx.Select("status").Where("sandbox_id = ?", sandboxID).Take(&report).Error; err != nil {
				return err
			}
			if err := addFactsColumn(columns, sandbox.AgentFacts, model.SandboxAgentFactsOf(report.Status, named)); err != nil {
				return err
			}
		}
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", sandboxID).UpdateColumns(columns).Error; err != nil {
			return err
		}
		txStore.sandboxChanged(sandboxID)
		return nil
	}, func(txStore *Store, tx *gorm.DB) error {
		return txStore.recordUnmovedMetaTx(tx, sandboxID, columns, observedAt)
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// UpdateSandboxResources records a sandbox's resource consumption, pushed
// periodically by the hosting pool agent (ADR 0071). It neither writes nor
// locks the sandboxes row.
//
// It does not move the sandbox's last activity. Resource consumption is not
// evidence that a person touched the sandbox: a build or a runaway test loop
// uses CPU with nobody watching, and would keep an abandoned sandbox looking
// active.
func (s *Store) UpdateSandboxResources(ctx context.Context, projectID, sandboxID string, resources model.RawJSON, observedAt time.Time) error {
	observedAt = observedAt.UTC()
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	// One statement, which is all that a report needs once the sandbox has a
	// report row.
	record := func(tx *gorm.DB) (bool, error) {
		result := tx.Model(&model.SandboxResourceReport{}).
			Where("sandbox_id = ? AND EXISTS (?)", sandboxID,
				tx.Session(&gorm.Session{NewDB: true}).Model(&model.Sandbox{}).Select("1").Where("project_id = ? AND id = ?", projectID, sandboxID)).
			UpdateColumns(map[string]any{"resources": resources, "observed_at": observedAt})
		return result.RowsAffected > 0, result.Error
	}
	if recorded, err := record(write); err != nil || recorded {
		return err
	}
	return s.onSandboxReports(ctx, projectID, sandboxID, func(_ *Store, tx *gorm.DB) error {
		recorded, err := record(tx)
		if err == nil && !recorded {
			return errSandboxNotMoved
		}
		return err
	}, func(_ *Store, tx *gorm.DB) error {
		return tx.Model(&model.SandboxReportColumns{}).Where("id = ?", sandboxID).
			UpdateColumns(map[string]any{"resources": resources, "resources_observed_at": observedAt}).Error
	})
}

// reportPage bounds the sandbox IDs in one statement that locks or moves
// report rows.
const reportPage = 500

// SandboxReports reads what was last reported about each sandbox given, keyed
// by sandbox ID. Only code that serves a sandbox through the API needs it: what
// the server acts on is in Sandbox.AgentFacts. It takes a fixed number of
// queries, however many sandboxes it is asked for. A sandbox that is gone is
// absent.
func (s *Store) SandboxReports(ctx context.Context, sandboxIDs ...string) (map[string]model.SandboxReports, error) {
	out := make(map[string]model.SandboxReports, len(sandboxIDs))
	if len(sandboxIDs) == 0 {
		return out, nil
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	if err := readMovedReports(read, sandboxIDs, out); err != nil {
		return nil, err
	}
	missing := slices.DeleteFunc(slices.Clone(sandboxIDs), func(id string) bool { _, ok := out[id]; return ok })
	if len(missing) == 0 {
		return out, nil
	}
	var columns []model.SandboxReportColumns
	if err := read.Where("id IN ?", missing).Find(&columns).Error; err != nil {
		return nil, err
	}
	for i := range columns {
		out[columns[i].ID] = columns[i].Reports()
	}
	// A sandbox that moved between the two reads has its reports in the
	// tables now, and its old columns are empty.
	return out, readMovedReports(read, missing, out)
}

func readMovedReports(read *gorm.DB, sandboxIDs []string, out map[string]model.SandboxReports) error {
	var agents []model.SandboxAgentReport
	if err := read.Where("sandbox_id IN ?", sandboxIDs).Find(&agents).Error; err != nil || len(agents) == 0 {
		return err
	}
	var resources []model.SandboxResourceReport
	if err := read.Where("sandbox_id IN ?", sandboxIDs).Find(&resources).Error; err != nil {
		return err
	}
	var states []model.SandboxStateWatermark
	if err := read.Where("sandbox_id IN ?", sandboxIDs).Find(&states).Error; err != nil {
		return err
	}
	for i := range agents {
		out[agents[i].SandboxID] = model.SandboxReports{Agent: agents[i]}
	}
	for i := range resources {
		if reports, ok := out[resources[i].SandboxID]; ok {
			reports.Resources = resources[i]
			out[resources[i].SandboxID] = reports
		}
	}
	for i := range states {
		if reports, ok := out[states[i].SandboxID]; ok {
			reports.State = states[i]
			out[states[i].SandboxID] = reports
		}
	}
	return nil
}

// insertSandboxReportsTx inserts a sandbox's report rows. The transaction holds
// the sandbox's row, which it inserted or locked.
func insertSandboxReportsTx(tx *gorm.DB, reports model.SandboxReports) error {
	if err := tx.Create(&reports.Agent).Error; err != nil {
		return err
	}
	if err := tx.Create(&reports.Resources).Error; err != nil {
		return err
	}
	return tx.Create(&reports.State).Error
}

// lockSandboxReportsTx locks a sandbox's report rows, in the order every
// transaction that locks more than one of them uses, and reports whether it
// holds all three. A sandbox's rows are inserted together, so it may find only
// the later ones when the sandbox's reports move to the tables meanwhile. It
// has missed a row then, which must not be locked after the sandbox.
func lockSandboxReportsTx(tx *gorm.DB, sandboxID string) (bool, error) {
	all := true
	for _, table := range []any{&model.SandboxAgentReport{}, &model.SandboxResourceReport{}, &model.SandboxStateWatermark{}} {
		var ids []string
		if err := tx.Model(table).Clauses(locking(lockorder.Update)).
			Where("sandbox_id = ?", sandboxID).Pluck("sandbox_id", &ids).Error; err != nil {
			return false, err
		}
		all = all && len(ids) > 0
	}
	return all, nil
}

func deleteSandboxReportsTx(tx *gorm.DB, sandboxID string) error {
	for _, table := range []any{&model.SandboxAgentReport{}, &model.SandboxResourceReport{}, &model.SandboxStateWatermark{}} {
		if err := tx.Where("sandbox_id = ?", sandboxID).Delete(table).Error; err != nil {
			return err
		}
	}
	return nil
}

func sameJSON(a, b any) bool {
	first, err := json.Marshal(a)
	if err != nil {
		return false
	}
	second, err := json.Marshal(b)
	return err == nil && bytes.Equal(first, second)
}
