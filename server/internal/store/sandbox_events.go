package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A sandbox's events are written by the store, in the transaction of the
// write that changed the sandbox (ADR 26-10-29-316 §2). Every writer of a
// column an event reports — create, UpdateSandbox, the pool's state reports,
// the agent status, delete — notes the sandbox on its transaction's
// sandboxEventBatch, and the batch is recorded just before the outermost
// transaction commits.
//
// The writer has locked every sandbox it notes by then (REVIEW.md, "Lock
// Order"), so recording reads rows that are already its own. The counter's row
// lock (allocateSandboxEventSeqs) is held to commit and is the only lock
// recording waits for. Taken last, it is never held while anything else is
// waited for.
//
// The number of a sandbox's latest event is in sandbox_latest_events, not in
// the sandbox's row: a second write of that row in one transaction has
// PostgreSQL check its foreign keys again, which locks its project, its pool
// and its harness config (ADR 27-01-01-848 §1).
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

func (b *sandboxEventBatch) clone() sandboxEventBatch {
	c := *b
	c.touched = slices.Clone(b.touched)
	c.seen = maps.Clone(b.seen)
	c.deleted = slices.Clone(b.deleted)
	c.skillChanges = slices.Clone(b.skillChanges)
	return c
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

// sandboxReferenceRenamed locks and notes the sandboxes of a pool or a harness
// config that is about to be renamed. The caller holds that row, so no
// sandbox can join it, and has not written the name yet: the name is in a
// unique index, so writing it waits for the foreign key checks of every
// sandbox that is on the row (ADR 27-01-01-848 §4).
func (s *Store) sandboxReferenceRenamed(tx *gorm.DB, projectID, column, id string) error {
	var ids []string
	if err := tx.Model(&model.Sandbox{}).Clauses(locking(lockorder.NoKeyUpdate)).
		Where("project_id = ? AND "+column+" = ?", projectID, id).
		Order("id ASC").Pluck("id", &ids).Error; err != nil {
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
// The handle, the meta name and the agent facts are what Sandbox.ListedName
// reads; the generations and the error are what Sandbox.DisplayState reads
// besides the two axes. The teardown error, the stall and the power
// operation are what Sandbox.RuntimeMessage reads besides them. The harness config is used to match refusals.
// Sandbox.LastOOMKill reads the memory size for a box limit.
var sandboxEventColumns = []string{
	"id", "project_id", "name", "meta_name", "desired_state", "state", "runtime_state", "agent_facts", "tags", "created_by_sandbox_id", "parent_sandbox_id", sandboxProtectedColumn,
	"generation", "observed_generation", "repair_generation", "error_message", "agent_unreachable", "teardown_error", "teardown_error_generation", "stall_generation", "stalled_since", "stall_error", "power_operation", "event_seq", "power_down", "harness_config_id", sandboxPoolRestartColumn, "size_memory_bytes",
	"created_at", "pool_id", "source", "description", "origin_key", "origin",
}

type pendingSandboxEvent struct {
	eventType string
	data      model.SandboxEventData
}

// recordSandboxEvents appends an event for every sandbox the transaction noted
// whose state differs from its latest event, and one for every sandbox it
// deleted.
func (s *Store) recordSandboxEvents(tx *gorm.DB) error {
	b := s.sandboxEvents
	if len(b.touched) == 0 && len(b.deleted) == 0 && len(b.skillChanges) == 0 {
		return nil
	}
	now := time.Now().UTC()
	slices.Sort(b.touched)
	var unlocked []string
	for _, sandboxID := range b.touched {
		if !settled(tx, "sandboxes", sandboxID, lockorder.NoKeyUpdate) {
			s.locks.Mistake("sandbox " + sandboxID + " is noted for an event and is not locked: lock it with the sandboxes the transaction writes")
			unlocked = append(unlocked, sandboxID)
		}
	}
	if err := s.locks.Err(); err != nil {
		return err
	}
	// A running server takes the missing locks here, as every recording did
	// before the order was checked. The event is right, and the transaction
	// may deadlock.
	if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, unlocked...); err != nil {
		return err
	}
	sandboxes, err := sandboxesForEvents(tx, b.touched)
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
	var latest []model.SandboxLatestEvent
	for _, event := range pending {
		seq++
		if err := insertSandboxEvent(tx, seq, event.eventType, event.data); err != nil {
			return err
		}
		if event.data.SkillChange != nil {
			continue
		}
		if event.eventType == model.SandboxEventDeleted {
			if err := tx.Where("sandbox_id = ?", event.data.SandboxID).Delete(&model.SandboxLatestEvent{}).Error; err != nil {
				return err
			}
			continue
		}
		latest = append(latest, model.SandboxLatestEvent{SandboxID: event.data.SandboxID, Seq: seq})
	}
	return s.writeLatestSandboxEvents(tx, latest)
}

// writeLatestSandboxEvents records the latest event of each sandbox given.
// While an older server shares the database, and in the backfill at start, it is
// written to the sandboxes row as well, the only place that an older server
// reads it (ADR 27-01-01-848 §6).
func (s *Store) writeLatestSandboxEvents(tx *gorm.DB, latest []model.SandboxLatestEvent) error {
	for page := range slices.Chunk(latest, attentionPage) {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "sandbox_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"seq"}),
		}).Create(&page).Error; err != nil {
			return err
		}
	}
	if !s.older.Load() {
		return nil
	}
	for _, event := range latest {
		// The second write of the row checks its foreign keys, which the lock
		// order forbids here and an older server's own writes do as well.
		if err := lockorder.Uncontended(tx).Model(&model.Sandbox{}).Where("id = ?", event.SandboxID).
			UpdateColumn("event_seq", event.Seq).Error; err != nil {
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
// of date are locked, in ID order, and compared again: a start must not hold
// every sandbox row against the heartbeats of the servers sharing the
// database.
func BackfillSandboxEvents(db *gorm.DB) error {
	s := New(db, db)
	// The server has not joined the others yet, so it cannot know whether an
	// older one is live. The column is written as if one were.
	s.older.Store(true)
	return s.correctSandboxEvents(db.Statement.Context, db)
}

// correctSandboxEvents is BackfillSandboxEvents with its comparison read on
// read, which must see every committed write. SettleSandboxReports runs it
// every minute, so on SQLite it must not read on the one write connection.
func (s *Store) correctSandboxEvents(ctx context.Context, read *gorm.DB) error {
	var sandboxes []model.Sandbox
	if err := read.Model(&model.Sandbox{}).Scopes(withSandboxEventReferences).Select(sandboxEventColumns).
		Order("created_at ASC").Order("id ASC").Find(&sandboxes).Error; err != nil {
		return err
	}
	if err := loadUnmovedFacts(read, pointersTo(sandboxes)...); err != nil {
		return err
	}
	stale, err := staleSandboxEvents(read, sandboxes)
	if err != nil || len(stale) == 0 {
		return err
	}
	return s.Transaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		txStore.sandboxEvents.backfill = true
		if err := lockIDs(tx, &model.Sandbox{}, lockorder.NoKeyUpdate, stale...); err != nil {
			return err
		}
		for _, sandboxID := range stale {
			txStore.sandboxChanged(sandboxID)
		}
		return nil
	})
}

// staleSandboxEvents is the sandboxes, in order, with no event or whose latest
// event differs from their projection now.
func staleSandboxEvents(db *gorm.DB, sandboxes []model.Sandbox) ([]string, error) {
	var stale []string
	const page = 500
	for start := 0; start < len(sandboxes); start += page {
		chunk := sandboxes[start:min(start+page, len(sandboxes))]
		rows := make([]*model.Sandbox, len(chunk))
		for i := range chunk {
			rows[i] = &chunk[i]
		}
		if err := loadLatestEventSeqs(db, rows); err != nil {
			return nil, err
		}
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

// sandboxesForEvents reads the rows of the sandboxes given, which the
// transaction holds, keyed by ID. A sandbox gone since it was noted is absent.
func sandboxesForEvents(tx *gorm.DB, sandboxIDs []string) (map[string]*model.Sandbox, error) {
	out := make(map[string]*model.Sandbox, len(sandboxIDs))
	for page := range slices.Chunk(sandboxIDs, attentionPage) {
		var rows []*model.Sandbox
		if err := tx.Model(&model.Sandbox{}).
			Scopes(withSandboxEventReferences).Select(sandboxEventColumns).Where("id IN ?", page).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		if err := loadUnmovedFacts(tx, rows...); err != nil {
			return nil, err
		}
		if err := loadLatestEventSeqs(tx, rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ID] = row
		}
	}
	return out, nil
}

// loadLatestEventSeqs sets EventSeq on a page of sandboxes, read with that
// column, to the number of each one's latest event: the larger of the column,
// which an older server writes, and sandbox_latest_events. Numbers only grow,
// so the larger is the newer, whichever server wrote it.
func loadLatestEventSeqs(db *gorm.DB, sandboxes []*model.Sandbox) error {
	if len(sandboxes) == 0 {
		return nil
	}
	ids := make([]string, len(sandboxes))
	for i, sandbox := range sandboxes {
		ids[i] = sandbox.ID
	}
	var latest []model.SandboxLatestEvent
	if err := db.Where("sandbox_id IN ?", ids).Find(&latest).Error; err != nil {
		return err
	}
	seqs := make(map[string]int64, len(latest))
	for _, event := range latest {
		seqs[event.SandboxID] = event.Seq
	}
	for _, sandbox := range sandboxes {
		sandbox.EventSeq = max(sandbox.EventSeq, seqs[sandbox.ID])
	}
	return nil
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
	data.Protected = sandbox.Protected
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
		if facts := sandbox.AgentFacts; facts != nil {
			data.Program = facts.Program
		}
	}
	return data
}

// eventLogRead is the handle a stream reads the event log and its position
// on: the current-read handle, never a read replica. A stream pages the log after its
// cursor and then moves the cursor to the head it read; with replicas lagging
// by different amounts, a page from one and the head from another skip what
// the first had not yet seen, and a resume landing on a lagging replica reads
// its own cursor as past the head and is reset (ADR 26-10-29-316 §3). Every
// open stream polls it, so on SQLite it stays off the one write connection.
func (s *Store) eventLogRead(ctx context.Context) (*gorm.DB, error) {
	return s.getCurrentRead(ctx)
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
		// From the sandboxes, so that the row an older server's delete left in
		// sandbox_latest_events does not replay a sandbox that is gone.
		read.Model(&model.Sandbox{}).
			Select("CASE WHEN COALESCE(latest.seq, 0) > sandboxes.event_seq THEN latest.seq ELSE sandboxes.event_seq END").
			Joins("LEFT JOIN sandbox_latest_events latest ON latest.sandbox_id = sandboxes.id").
			Where("sandboxes.project_id = ?", projectID),
		model.SandboxEventDeleted, deletedAfter).
		Order("seq ASC").Find(&events).Error
	return events, err
}

// notLatestEvent matches the events that are no sandbox's latest. An event is
// one when a live sandbox's row in sandbox_latest_events names it, or its
// event_seq column does, and the other of the two names no newer one.
func notLatestEvent(db *gorm.DB) *gorm.DB {
	return db.Where("NOT EXISTS (?) AND NOT EXISTS (?)",
		db.Model(&model.SandboxLatestEvent{}).Select("1").
			Joins("JOIN sandboxes ON sandboxes.id = sandbox_latest_events.sandbox_id").
			Where("sandbox_latest_events.seq = sandbox_events.seq AND sandboxes.event_seq <= sandbox_latest_events.seq"),
		db.Model(&model.Sandbox{}).Select("1").
			Where("sandboxes.event_seq = sandbox_events.seq AND NOT EXISTS (?)",
				db.Model(&model.SandboxLatestEvent{}).Select("1").
					Where("sandbox_latest_events.sandbox_id = sandboxes.id AND sandbox_latest_events.seq > sandboxes.event_seq")))
}

// PruneSandboxEvents removes every event older than before that is not a
// sandbox's latest, and moves the watermark past the highest it removed
// (ADR 26-10-29-316 §4). It returns how many it removed.
//
// It deletes before it locks the counter, so that no transaction that records
// an event waits for the delete. No other transaction locks the rows it
// deletes: the recorder only adds events, it does not write the
// sandbox_latest_events row of a sandbox that is gone, and one prune runs at a
// time (ADR 27-01-01-848 §2).
func (s *Store) PruneSandboxEvents(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		if err := lockorder.Uncontended(tx).
			Where("NOT EXISTS (?)", tx.Model(&model.Sandbox{}).Select("1").Where("sandboxes.id = sandbox_latest_events.sandbox_id")).
			Delete(&model.SandboxLatestEvent{}).Error; err != nil {
			return err
		}
		var highest *int64
		if err := tx.Model(&model.SandboxEvent{}).Where("at < ?", before).Where(notLatestEvent(tx)).
			Select("MAX(seq)").Scan(&highest).Error; err != nil {
			return err
		}
		if highest == nil {
			return nil
		}
		result := lockorder.Uncontended(tx).Where("seq <= ? AND at < ?", *highest, before).Where(notLatestEvent(tx)).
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
	return removed, err
}

// ReclaimFreePages gives a SQLite database's file back the pages it has freed
// (ADR 26-12-21-349 §4). The event prune is the server's one recurring bulk
// delete, so its reconciler calls this after each that removed anything. It
// runs in short passes and pauses between them, so other writes wait for one
// pass at most. A store without WithReclaim does nothing.
func (s *Store) ReclaimFreePages(ctx context.Context) error {
	if s.reclaim == nil {
		return nil
	}
	return s.reclaim(ctx)
}

// OldestPrunableSandboxEvent is when the oldest event retention may remove
// was written, or nil when there is none.
func (s *Store) OldestPrunableSandboxEvent(ctx context.Context) (*time.Time, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var events []model.SandboxEvent
	err = read.Select("at").Where(notLatestEvent(read)).
		Order("at ASC").Limit(1).Find(&events).Error
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0].At, nil
}
