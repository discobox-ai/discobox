package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A sandbox's events are written by the store, in the transaction of the
// write that changed the sandbox (ADR 26-10-29-316 §2). Every writer of a
// column an event reports — create, UpdateSandbox, the pool's state reports,
// the agent status, delete — notes the sandbox on its transaction's
// sandboxEventBatch, and the batch is recorded just before the outermost
// transaction commits.
//
// Recording last is what keeps the counter from deadlocking: its row lock
// (allocateSandboxEventSeqs) is held to commit, and a transaction that took it
// and then waited on a sandbox row could meet one holding that row and
// waiting on the counter. Taken last, the counter is never held while
// anything else is waited for.
//
// The batch is compared with the committed row, not with what the writer
// meant to write, so noting a sandbox that did not change — a heartbeat, a
// state sync's restamp, a write a savepoint rolled back — records nothing.

// sandboxEventBatch is what one transaction changed: the sandboxes it wrote,
// and the last state of those it deleted.
type sandboxEventBatch struct {
	touched []string
	// seen holds every touched sandbox; true when only its agent status was
	// written, so its approvals and refusals are its latest event's (ADR
	// 26-12-02-358 Consequences: the heartbeat path keeps to one read of the
	// row).
	seen         map[string]bool
	deleted      []model.SandboxEventData
	skillChanges []model.SandboxEventData
	// backfill records a sandbox's first event as an update: the sandbox
	// was created before there were events.
	backfill bool
}

// touch notes a sandbox; statusOnly when the write was its agent status
// alone, which leaves its approvals and refusals as they were.
func (b *sandboxEventBatch) touch(sandboxID string, statusOnly bool) {
	if b.seen == nil {
		b.seen = map[string]bool{}
	}
	if was, ok := b.seen[sandboxID]; ok {
		b.seen[sandboxID] = was && statusOnly
		return
	}
	b.seen[sandboxID] = statusOnly
	b.touched = append(b.touched, sandboxID)
}

// inSandboxTx runs fn in the transaction the store is bound to, or in a new
// one, so that the sandbox writes it makes are recorded with it.
func (s *Store) inSandboxTx(ctx context.Context, fn func(txStore *Store, tx *gorm.DB) error) error {
	if s.sandboxEvents != nil {
		return fn(s, s.txWrite.WithContext(ctx))
	}
	return s.Transaction(ctx, fn)
}

// sandboxChanged notes a sandbox this transaction wrote, or whose approvals
// or refusals it may have moved.
func (s *Store) sandboxChanged(sandboxID string) {
	s.sandboxEvents.touch(sandboxID, false)
}

// sandboxStatusChanged notes a sandbox whose agent status alone this
// transaction wrote.
func (s *Store) sandboxStatusChanged(sandboxID string) {
	s.sandboxEvents.touch(sandboxID, true)
}

// A reference rename locks its row exclusively before looking for boxes.
// The foreign keys protect new boxes with key-share locks. A reassociation
// already holds an existing box row, so take its destination locks without
// waiting, to avoid a cycle with a rename's fan-out. Ordinary reports take
// neither lock.
func lockSandboxAssociations(tx *gorm.DB, previous, next *model.Sandbox) error {
	if tx.Name() != "postgres" {
		return nil // SQLite serializes writers.
	}
	if next.PoolID != "" && (previous.PoolID != next.PoolID) {
		if err := lockSandboxReference(tx, &model.Pool{}, next.PoolID, "KEY SHARE", "NOWAIT"); err != nil {
			return err
		}
	}
	for _, ids := range [][2]*string{
		{previous.HarnessConfigID, next.HarnessConfigID},
		{previous.PendingHarnessConfigID, next.PendingHarnessConfigID},
	} {
		before, after := ids[0], ids[1]
		if after != nil && (before == nil || *before != *after) {
			if err := lockSandboxReference(tx, &model.HarnessConfig{}, *after, "KEY SHARE", "NOWAIT"); err != nil {
				return err
			}
		}
	}
	return nil
}

func lockSandboxReference(tx *gorm.DB, resource any, id, strength, options string) error {
	var ids []string
	err := tx.Model(resource).Clauses(clause.Locking{Strength: strength, Options: options}).
		Where("id = ?", id).Pluck("id", &ids).Error
	var pgError interface{ SQLState() string }
	if errors.As(err, &pgError) && pgError.SQLState() == "55P03" {
		return apperrors.NewStatusError(http.StatusConflict, "sandbox pool or harness is being updated; retry the operation")
	}
	return err
}

func (s *Store) sandboxReferenceChanged(tx *gorm.DB, projectID, column, id string) error {
	var ids []string
	// Callers can mark reconcile jobs dirty after this write. Take the
	// affected sandbox locks first, like state reports that mark those jobs.
	if err := tx.Model(&model.Sandbox{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("project_id = ? AND "+column+" = ?", projectID, id).
		Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		s.sandboxChanged(id)
	}
	return nil
}

func withSandboxEventReferences(db *gorm.DB) *gorm.DB {
	return db.Preload("Pool", func(db *gorm.DB) *gorm.DB {
		return db.Select("id", "name")
	}).Preload("HarnessConfig", func(db *gorm.DB) *gorm.DB {
		return db.Select("id", "slug", "name")
	})
}

// sandboxDeleted notes a sandbox this transaction is deleting, with the state
// it had: the row will be gone when the batch is recorded.
func (s *Store) sandboxDeleted(sandbox *model.Sandbox) {
	// Its approvals are closed and its refusals no longer shown with it: a
	// deleted sandbox has nothing waiting on a person.
	s.sandboxEvents.deleted = append(s.sandboxEvents.deleted, sandboxEventData(sandbox, time.Time{}, sandboxAttention{}))
}

// sandboxEventColumns are what an event is projected from.
// The handle, the meta name and the agent status are what Sandbox.ListedName
// reads; the generations and the error are what Sandbox.DisplayState reads
// besides the two axes. The teardown error, the stall and the power
// operation are what Sandbox.RuntimeMessage reads besides them. The harness config is used to match refusals.
// Sandbox.LastOOMKill reads the memory size for a box limit.
var sandboxEventColumns = []string{
	"id", "project_id", "name", "meta_name", "desired_state", "state", "runtime_state", "agent_status", "tags", "created_by_sandbox_id", "parent_sandbox_id",
	"generation", "observed_generation", "repair_generation", "error_message", "agent_unreachable", "teardown_error", "teardown_error_generation", "stall_generation", "stalled_since", "stall_error", "power_operation", "event_seq", "power_down", "harness_config_id", sandboxPoolRestartColumn, "size_memory_bytes",
	"created_at", "pool_id", "source", "description", "origin_key", "origin",
}

type pendingSandboxEvent struct {
	eventType string
	data      model.SandboxEventData
}

// record appends an event for every sandbox whose state differs from its
// latest event, and one for every sandbox deleted.
func (b *sandboxEventBatch) record(tx *gorm.DB) error {
	if len(b.touched) == 0 && len(b.deleted) == 0 && len(b.skillChanges) == 0 {
		return nil
	}
	now := time.Now().UTC()
	// Locked before the counter is, so that the counter is the last lock
	// taken even by a caller that did not write the rows itself (the
	// backfill, a refusal shown on every sandbox of a harness); a row this
	// transaction wrote is already its own. In ID order, so two batches
	// noting the same sandboxes take them in one order.
	sandboxes, err := lockSandboxesForEvents(tx, b.touched)
	if err != nil {
		return err
	}
	previous, err := latestSandboxEvents(tx, sandboxes)
	if err != nil {
		return err
	}
	var reread []*model.Sandbox
	for _, sandbox := range sandboxes {
		if _, known := previous[sandbox.EventSeq]; !known || !b.seen[sandbox.ID] {
			reread = append(reread, sandbox)
		}
	}
	attention, err := loadSandboxAttention(tx, reread)
	if err != nil {
		return err
	}
	var pending []pendingSandboxEvent
	slices.Sort(b.touched)
	for _, sandboxID := range b.touched {
		sandbox, ok := sandboxes[sandboxID]
		if !ok {
			continue
		}
		last, known := previous[sandbox.EventSeq]
		share, read := attention[sandboxID]
		if known && !read && b.seen[sandboxID] {
			share = sandboxAttention{approvals: last.Approvals, rejections: last.Rejections}
		}
		data := sandboxEventData(sandbox, now, share)
		eventType := model.SandboxEventCreated
		if b.backfill {
			eventType = model.SandboxEventUpdated
		}
		if sandbox.EventSeq != 0 {
			// An event this server cannot read is no match: the next one
			// replaces it.
			if known && last.SameState(data) {
				continue
			}
			eventType = model.SandboxEventUpdated
		}
		pending = append(pending, pendingSandboxEvent{eventType: eventType, data: data})
	}
	for _, data := range b.deleted {
		// A delete a savepoint rolled back left the row in place.
		var remaining int64
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", data.SandboxID).Count(&remaining).Error; err != nil {
			return err
		}
		if remaining > 0 {
			continue
		}
		data.At = now
		pending = append(pending, pendingSandboxEvent{eventType: model.SandboxEventDeleted, data: data})
	}
	for _, data := range b.skillChanges {
		pending = append(pending, pendingSandboxEvent{eventType: model.SandboxEventUpdated, data: data})
	}
	if len(pending) == 0 {
		return nil
	}
	head, err := allocateSandboxEventSeqs(tx, len(pending))
	if err != nil {
		return err
	}
	seq := head - int64(len(pending))
	for _, event := range pending {
		seq++
		if err := insertSandboxEvent(tx, seq, event.eventType, event.data); err != nil {
			return err
		}
		if event.eventType == model.SandboxEventDeleted || event.data.SkillChange != nil {
			continue
		}
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", event.data.SandboxID).
			UpdateColumn("event_seq", seq).Error; err != nil {
			return err
		}
	}
	return nil
}

// BackfillSandboxEvents brings every sandbox's latest event up to what the
// store projects: a `sandbox.updated` for every sandbox that has no event, so
// that a stream opened with no cursor reports every sandbox from the start
// (ADR 26-10-29-316), and for every sandbox whose latest event lacks a field
// the projection has gained since it was written (ADR 26-11-01-560 §2).
// database.Migrate runs it on every start; once every latest event matches,
// it writes nothing.
//
// The comparison is read without locks, and only the sandboxes it finds out
// of date are noted on the batch, whose recording locks each and compares
// again: a start must not hold every sandbox row against the heartbeats of
// the servers sharing the database.
func BackfillSandboxEvents(db *gorm.DB) error {
	var sandboxes []model.Sandbox
	if err := db.Model(&model.Sandbox{}).Scopes(withSandboxEventReferences).Select(sandboxEventColumns).
		Order("created_at ASC").Order("id ASC").Find(&sandboxes).Error; err != nil {
		return err
	}
	stale, err := staleSandboxEvents(db, sandboxes)
	if err != nil || len(stale) == 0 {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		batch := sandboxEventBatch{backfill: true}
		for _, sandboxID := range stale {
			batch.touch(sandboxID, false)
		}
		return batch.record(tx)
	})
}

// staleSandboxEvents is the sandboxes, in order, with no event or whose latest
// event differs from their projection now.
func staleSandboxEvents(db *gorm.DB, sandboxes []model.Sandbox) ([]string, error) {
	var stale []string
	const page = 500
	for start := 0; start < len(sandboxes); start += page {
		chunk := sandboxes[start:min(start+page, len(sandboxes))]
		seqs := make([]int64, 0, len(chunk))
		for _, sandbox := range chunk {
			if sandbox.EventSeq != 0 {
				seqs = append(seqs, sandbox.EventSeq)
			}
		}
		latest, err := sandboxEventsBySeq(db, seqs)
		if err != nil {
			return nil, err
		}
		rows := make([]*model.Sandbox, len(chunk))
		for i := range chunk {
			rows[i] = &chunk[i]
		}
		attention, err := loadSandboxAttention(db, rows)
		if err != nil {
			return nil, err
		}
		for i := range chunk {
			// One this server cannot read is stale, and replaced.
			previous, ok := latest[chunk[i].EventSeq]
			if !ok || !previous.SameState(sandboxEventData(&chunk[i], time.Time{}, attention[chunk[i].ID])) {
				stale = append(stale, chunk[i].ID)
			}
		}
	}
	return stale, nil
}

// lockSandboxesForEvents reads and locks the rows of the sandboxes given, in
// ID order, keyed by ID. A sandbox gone since it was noted is absent.
func lockSandboxesForEvents(tx *gorm.DB, sandboxIDs []string) (map[string]*model.Sandbox, error) {
	ids := slices.Clone(sandboxIDs)
	slices.Sort(ids)
	out := make(map[string]*model.Sandbox, len(ids))
	for start := 0; start < len(ids); start += attentionPage {
		var rows []model.Sandbox
		if err := tx.Model(&model.Sandbox{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Scopes(withSandboxEventReferences).Select(sandboxEventColumns).Where("id IN ?", ids[start:min(start+attentionPage, len(ids))]).
			Order("id ASC").Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			out[rows[i].ID] = &rows[i]
		}
	}
	return out, nil
}

// latestSandboxEvents reads the latest event of each sandbox given that has
// one, keyed by its Seq.
func latestSandboxEvents(tx *gorm.DB, sandboxes map[string]*model.Sandbox) (map[int64]model.SandboxEventData, error) {
	seqs := make([]int64, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if sandbox.EventSeq != 0 {
			seqs = append(seqs, sandbox.EventSeq)
		}
	}
	slices.Sort(seqs)
	out := map[int64]model.SandboxEventData{}
	for start := 0; start < len(seqs); start += attentionPage {
		page, err := sandboxEventsBySeq(tx, seqs[start:min(start+attentionPage, len(seqs))])
		if err != nil {
			return nil, err
		}
		maps.Copy(out, page)
	}
	return out, nil
}

// sandboxEventsBySeq reads the events of the Seqs given, keyed by Seq. One
// this server cannot read is absent.
func sandboxEventsBySeq(db *gorm.DB, seqs []int64) (map[int64]model.SandboxEventData, error) {
	out := map[int64]model.SandboxEventData{}
	if len(seqs) == 0 {
		return out, nil
	}
	var events []model.SandboxEvent
	if err := db.Select("seq", "data").Where("seq IN ?", seqs).Find(&events).Error; err != nil {
		return nil, err
	}
	for _, event := range events {
		var data model.SandboxEventData
		if json.Unmarshal(event.Data, &data) == nil {
			out[event.Seq] = data
		}
	}
	return out, nil
}

func insertSandboxEvent(tx *gorm.DB, seq int64, eventType string, data model.SandboxEventData) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return tx.Create(&model.SandboxEvent{
		Seq:       seq,
		ProjectID: data.ProjectID,
		SandboxID: data.SandboxID,
		Type:      eventType,
		Data:      encoded,
		At:        data.At,
	}).Error
}

// allocateSandboxEventSeqs takes n sequence numbers and returns the last.
// The counter's row lock is held until the transaction commits, so a second
// writer takes its numbers only once the first has committed: Seq order is
// commit order on Postgres, where an autoincrement key's is not (ADR
// 26-10-29-316 §3). SQLite has one writer at a time anyway.
func allocateSandboxEventSeqs(tx *gorm.DB, n int) (int64, error) {
	advance := func() (int64, error) {
		result := tx.Model(&model.SandboxEventLog{}).Where("id = ?", model.SandboxEventLogID).
			UpdateColumn("head", gorm.Expr("head + ?", n))
		return result.RowsAffected, result.Error
	}
	advanced, err := advance()
	if err != nil {
		return 0, err
	}
	if advanced == 0 {
		// Migrate writes the row; a database it has not run on yet gets it here.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.SandboxEventLog{ID: model.SandboxEventLogID}).Error; err != nil {
			return 0, err
		}
		if _, err := advance(); err != nil {
			return 0, err
		}
	}
	var log model.SandboxEventLog
	if err := tx.Take(&log, "id = ?", model.SandboxEventLogID).Error; err != nil {
		return 0, err
	}
	return log.Head, nil
}

// sandboxEventData projects a sandbox onto what its events report, with its
// share of the approval and refusal tables.
func sandboxEventData(sandbox *model.Sandbox, at time.Time, attention sandboxAttention) model.SandboxEventData {
	createdAt := sandbox.CreatedAt.UTC()
	source, origin, originKey := sandbox.EventProvenance()
	data := model.SandboxEventData{
		CreatedAt:    &createdAt,
		Origin:       origin,
		OriginKey:    originKey,
		ProjectID:    sandbox.ProjectID,
		SandboxID:    sandbox.ID,
		Name:         sandbox.ListedName(),
		Handle:       sandbox.Name,
		At:           at,
		DesiredState: sandbox.DesiredState,
		State:        sandbox.State,
		RuntimeState: sandbox.RuntimeState,
		DisplayState: sandbox.DisplayState(),
		ErrorMessage: sandbox.RuntimeMessage(),
		// An empty map is no tags, as the listing serves it.
		Tags:       maps.Clone(sandbox.Tags),
		Approvals:  attention.approvals,
		Rejections: attention.rejections,
	}
	if config := sandbox.HarnessConfig; config != nil {
		data.HarnessConfig = &model.SandboxEventHarness{ID: config.ID, Slug: config.Slug, Name: config.Name}
	}
	if pool := sandbox.Pool; pool != nil {
		data.Pool = &model.SandboxEventPool{ID: pool.ID, Name: pool.Name}
	}
	if source != nil {
		data.Config = &model.SandboxEventConfig{Source: source}
	}
	meta := model.SandboxEventMeta{Name: sandbox.GivenName(), Description: sandbox.EventDescription()}
	if meta.Name != "" || meta.Description != "" {
		data.Meta = &meta
	}
	if len(data.Tags) == 0 {
		data.Tags = nil
	}
	if sandbox.ParentSandboxID != nil {
		data.ParentSandboxID = *sandbox.ParentSandboxID
	}
	if sandbox.CreatedBySandboxID != nil {
		data.CreatedBySandboxID = *sandbox.CreatedBySandboxID
	}
	if powerDown := sandbox.CurrentPowerDown(); powerDown != nil {
		data.PowerDownReason = powerDown.Reason
	}
	data.PoolRestart = sandbox.CurrentPoolRestart()
	if operation := sandbox.CurrentPowerOperation(); operation != nil {
		data.PowerOperation = &model.SandboxEventPowerOperation{Kind: operation.Kind, Outcome: operation.Outcome, Message: operation.Message}
	}
	if sandbox.DesiredState == model.DesiredStateArchived || sandbox.State == model.SandboxStateArchived || sandbox.State == model.SandboxStateDeleted {
		// From the archive on, no pool reports on the sandbox
		// (ApplySandboxStateReports skips it, and puts its state down on the
		// next complete sync), so the runtime state recorded last is from
		// before the archive: it is not reported as now.
		data.RuntimeState = ""
		return data
	}
	// Running or not: a stopped box's last kill is most often why it stopped
	// (ADR 26-12-01-242 §3).
	data.OOMKill = sandbox.LastOOMKill()
	if sandbox.RuntimeState == model.SandboxRuntimeStateRunning && data.DisplayState != "degraded" {
		// A stopped sandbox keeps the last status it posted, and says nothing
		// about now.
		data.Program = primaryProgramStatus(sandbox.AgentStatus)
		data.HarnessChanges = offeredHarnessChanges(sandbox.AgentStatus)
	}
	return data
}

// offeredHarnessChanges is the harness change candidate the sandbox's agent
// status offers to save, or nil when it offers none. Whether the candidate
// differs from the stored config is not decided here: only the sandbox holds
// its files (ADR 26-12-02-358 §1).
func offeredHarnessChanges(status []byte) *model.SandboxEventHarnessChanges {
	if len(status) == 0 {
		return nil
	}
	var document struct {
		Candidate string `json:"harnessConfigCandidate"`
		State     string `json:"harnessConfigState"`
	}
	if json.Unmarshal(status, &document) != nil || document.Candidate == "" || !model.HarnessChangeOffered(document.State) {
		return nil
	}
	return &model.SandboxEventHarnessChanges{CandidateID: document.Candidate, State: document.State}
}

// primaryProgramStatus is the program status of the primary session, by the
// rule `discobox ls` reads it by (programstatus.PrimaryPosted). A kind is
// reported only of a blocked program, as the contract says.
func primaryProgramStatus(status []byte) *model.SandboxEventProgram {
	if len(status) == 0 {
		return nil
	}
	var document struct {
		Sessions json.RawMessage `json:"sessions"`
	}
	if json.Unmarshal(status, &document) != nil || len(document.Sessions) == 0 {
		return nil
	}
	posted, ok := programstatus.PrimaryPosted(document.Sessions)
	if !ok {
		return nil
	}
	program := &model.SandboxEventProgram{State: string(posted.State), App: posted.App}
	if posted.State == programstatus.Blocked {
		program.Kind = string(posted.Kind)
	}
	return program
}

// eventLogRead is the handle a stream reads the event log and its position
// on: the write handle, never a read replica. A stream pages the log after its
// cursor and then moves the cursor to the head it read; with replicas lagging
// by different amounts, a page from one and the head from another skip what
// the first had not yet seen, and a resume landing on a lagging replica reads
// its own cursor as past the head and is reset (ADR 26-10-29-316 §3).
func (s *Store) eventLogRead(ctx context.Context) (*gorm.DB, error) {
	return s.getWrite(ctx)
}

// SandboxEventPosition is where the event stream stands: the last Seq handed
// out, and the highest retention has removed.
type SandboxEventPosition struct {
	Head          int64
	PrunedThrough int64
}

// GetSandboxEventPosition reads the event stream's position as committed.
func (s *Store) GetSandboxEventPosition(ctx context.Context) (SandboxEventPosition, error) {
	read, err := s.eventLogRead(ctx)
	if err != nil {
		return SandboxEventPosition{}, err
	}
	var logs []model.SandboxEventLog
	if err := read.Where("id = ?", model.SandboxEventLogID).Limit(1).Find(&logs).Error; err != nil {
		return SandboxEventPosition{}, err
	}
	if len(logs) == 0 {
		return SandboxEventPosition{}, nil
	}
	return SandboxEventPosition{Head: logs[0].Head, PrunedThrough: logs[0].PrunedThrough}, nil
}

// ListSandboxEventsAfter returns up to limit of a project's events after seq,
// in order.
func (s *Store) ListSandboxEventsAfter(ctx context.Context, projectID string, after int64, limit int) ([]model.SandboxEvent, error) {
	read, err := s.eventLogRead(ctx)
	if err != nil {
		return nil, err
	}
	var events []model.SandboxEvent
	err = read.Where("project_id = ? AND seq > ?", projectID, after).
		Order("seq ASC").Limit(limit).Find(&events).Error
	return events, err
}

// ListLatestSandboxEvents returns a project's current state as events, in
// order: the latest event of every sandbox it holds, and every
// `sandbox.deleted` after deletedAfter (ADR 26-10-29-316 §4).
//
// It is one statement, so one snapshot. A sandbox that changed after the
// caller read deletedAfter is in it either way, by its latest event or by its
// deletion, and anything committed after it has a higher Seq than all of it,
// so a stream that goes on from the last of it, or from deletedAfter if it is
// empty, misses nothing.
func (s *Store) ListLatestSandboxEvents(ctx context.Context, projectID string, deletedAfter int64) ([]model.SandboxEvent, error) {
	read, err := s.eventLogRead(ctx)
	if err != nil {
		return nil, err
	}
	var events []model.SandboxEvent
	err = read.Where("project_id = ? AND (seq IN (?) OR (type = ? AND seq > ?))", projectID,
		read.Model(&model.Sandbox{}).Select("event_seq").Where("project_id = ?", projectID),
		model.SandboxEventDeleted, deletedAfter).
		Order("seq ASC").Find(&events).Error
	return events, err
}

// PruneSandboxEvents removes every event older than before that is not a
// sandbox's latest, and moves the watermark past the highest it removed
// (ADR 26-10-29-316 §4). It returns how many it removed.
func (s *Store) PruneSandboxEvents(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		prunable := tx.Model(&model.SandboxEvent{}).
			Where("at < ? AND NOT EXISTS (?)", before,
				tx.Model(&model.Sandbox{}).Select("1").Where("sandboxes.event_seq = sandbox_events.seq"))
		var highest *int64
		if err := prunable.Select("MAX(seq)").Scan(&highest).Error; err != nil {
			return err
		}
		if highest == nil {
			return nil
		}
		result := tx.Where("seq <= ? AND at < ? AND NOT EXISTS (?)", *highest, before,
			tx.Model(&model.Sandbox{}).Select("1").Where("sandboxes.event_seq = sandbox_events.seq")).
			Delete(&model.SandboxEvent{})
		if result.Error != nil {
			return result.Error
		}
		// The watermark commits with the delete, so a stream that reads it
		// after reading events cannot have missed one it does not show. Its
		// row is the counter's, so it is written last, as every writer takes
		// it last.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.SandboxEventLog{ID: model.SandboxEventLogID}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.SandboxEventLog{}).Where("id = ? AND pruned_through < ?", model.SandboxEventLogID, *highest).
			UpdateColumn("pruned_through", *highest).Error; err != nil {
			return err
		}
		removed = result.RowsAffected
		return nil
	})
	if err != nil || removed == 0 {
		return removed, err
	}
	return removed, s.reclaimFreePages(ctx)
}

// reclaimFreePages gives a SQLite database's file back the pages it has freed
// (ADR 26-12-02-624 §3). The event prune is the server's one recurring bulk
// delete, so it runs after each that removed anything. Only a database
// VacuumsSQLite says the server compacts is asked; in any mode but INCREMENTAL
// SQLite does nothing for it, and Postgres reclaims space itself.
func (s *Store) reclaimFreePages(ctx context.Context) error {
	write, err := s.getWrite(ctx)
	if err != nil || !VacuumsSQLite(write) {
		return err
	}
	return IncrementalVacuum(write)
}

// VacuumsSQLite reports whether db is a SQLite database the server compacts
// itself, with auto_vacuum = INCREMENTAL (ADR 26-12-02-624 §3): one the
// sqlite driver opened. A Turso database, local or synced, speaks the same
// dialect through a driver of its own, over an engine whose vacuum this
// server does not rely on, and is left alone. The database package's upgrade
// and the event prune both ask this, so they agree on which databases those
// are.
func VacuumsSQLite(db *gorm.DB) bool {
	switch dialector := db.Dialector.(type) {
	case sqlite.Dialector:
		return dialector.DriverName == sqlite.DriverName
	case *sqlite.Dialector:
		return dialector.DriverName == sqlite.DriverName
	}
	return false
}

// IncrementalVacuum runs PRAGMA incremental_vacuum to the end: SQLite frees
// one page each time the statement is stepped, and an Exec steps it once, so
// its rows are read until there are none.
func IncrementalVacuum(db *gorm.DB) error {
	rows, err := db.Raw("PRAGMA incremental_vacuum").Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// OldestPrunableSandboxEvent is when the oldest event retention may remove
// was written, or nil when there is none.
func (s *Store) OldestPrunableSandboxEvent(ctx context.Context) (*time.Time, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var events []model.SandboxEvent
	err = read.Select("at").
		Where("NOT EXISTS (?)", read.Model(&model.Sandbox{}).Select("1").Where("sandboxes.event_seq = sandbox_events.seq")).
		Order("at ASC").Limit(1).Find(&events).Error
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0].At, nil
}
