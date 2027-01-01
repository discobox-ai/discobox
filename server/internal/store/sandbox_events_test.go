package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func sandboxEvents(t *testing.T, s *store.Store, after int64) []model.SandboxEvent {
	t.Helper()
	events, err := s.ListSandboxEventsAfter(context.Background(), "project-1", after, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	return events
}

func eventData(t *testing.T, event model.SandboxEvent) model.SandboxEventData {
	t.Helper()
	var data model.SandboxEventData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		t.Fatalf("decode event %d: %v", event.Seq, err)
	}
	return data
}

func agentStatusWithProgram(state, kind, msg string) model.RawJSON {
	program := map[string]any{"state": state, "app": "claude-code", "msg": msg, "reportedAt": time.Now().UTC()}
	if kind != "" {
		program["kind"] = kind
	}
	status, err := json.Marshal(map[string]any{
		"sessions": []any{
			map[string]any{"terminalId": "t-old", "primary": true, "startedAt": "2026-01-01T00:00:00Z", "programStatus": map[string]any{"state": "error"}},
			map[string]any{"terminalId": "t-1", "primary": true, "startedAt": "2026-02-01T00:00:00Z", "programStatus": program},
			map[string]any{"terminalId": "t-2", "primary": false, "startedAt": "2026-03-01T00:00:00Z", "programStatus": map[string]any{"state": "working"}},
		},
	})
	if err != nil {
		panic(err)
	}
	return status
}

// Every writer of a column the events report records an event when the
// state changed, and only then.
func TestSandboxEventsFollowEachWriter(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = "pending"
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	events := sandboxEvents(t, s, 0)
	if len(events) != 1 || events[0].Type != model.SandboxEventCreated {
		t.Fatalf("after create: %+v, want one sandbox.created", events)
	}
	cursor := events[0].Seq

	// A save that moves nothing the events report records nothing.
	sandbox.ObservedGeneration++
	if err := s.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("save of an unreported column recorded %+v", got)
	}

	sandbox.SetState(model.SandboxStateReady)
	if err := s.UpdateSandbox(ctx, sandbox, store.WithGeneration(sandbox.Generation)); err != nil {
		t.Fatalf("update state: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated || eventData(t, events[0]).State != model.SandboxStateReady {
		t.Fatalf("after state change: %+v, want one sandbox.updated to active", events)
	}
	cursor = events[0].Seq

	report := func(seq int64, complete bool, state string) {
		t.Helper()
		batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(), Complete: complete}
		if state != "" {
			batch.Reports = []store.SandboxStateReport{{SandboxID: sandbox.ID, State: state}}
		}
		if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
			t.Fatalf("state report: %v", err)
		}
	}
	report(1, false, model.SandboxRuntimeStateRunning)
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("after running report: %+v", events)
	}
	cursor = events[0].Seq
	// A complete sync restamps every sandbox it hosts; one already running
	// has nothing to report.
	report(2, true, model.SandboxRuntimeStateRunning)
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("restamp recorded %+v", got)
	}

	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: agentStatusWithProgram("blocked", "permission", "may I?"), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("agent status: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 {
		t.Fatalf("after blocked status: %+v", events)
	}
	program := eventData(t, events[0]).Program
	if program == nil || *program != (model.SandboxEventProgram{State: "blocked", Kind: "permission", App: "claude-code"}) {
		t.Fatalf("program = %+v, want the newest primary session's blocked/permission", program)
	}
	cursor = events[0].Seq
	// The message changes while the state does not.
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: agentStatusWithProgram("blocked", "permission", "may I, please?"), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("agent status: %v", err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("a new message recorded %+v", got)
	}

	// Stopped, the program's last report says nothing about now.
	report(3, false, model.SandboxRuntimeStateStopped)
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Program != nil {
		t.Fatalf("after stop: %+v, want one event with no program", events)
	}
	cursor = events[0].Seq

	if err := s.DeleteSandbox(ctx, "project-1", sandbox.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventDeleted {
		t.Fatalf("after delete: %+v, want one sandbox.deleted", events)
	}
	if data := eventData(t, events[0]); data.SandboxID != sandbox.ID || data.RuntimeState != model.SandboxRuntimeStateStopped {
		t.Fatalf("deleted data = %+v, want the sandbox's last state", data)
	}

	position, err := s.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatalf("position: %v", err)
	}
	if position.Head != events[0].Seq {
		t.Fatalf("head = %d, want the last event's %d", position.Head, events[0].Seq)
	}
}

// A write rolled back with its savepoint records nothing, nor does a whole
// transaction rolled back.
func TestSandboxEventsRollBackWithTheirWrite(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	cursor := sandboxEvents(t, s, 0)[0].Seq

	rollback := errors.New("roll back")
	err := s.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		_ = txStore.Transaction(ctx, func(inner *store.Store, _ *gorm.DB) error {
			if err := inner.DeleteSandbox(ctx, "project-1", sandbox.ID); err != nil {
				return err
			}
			return rollback
		})
		return nil
	})
	if err != nil {
		t.Fatalf("outer transaction: %v", err)
	}
	err = s.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		sandbox.SetState("failed")
		if err := txStore.UpdateSandbox(ctx, sandbox); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("transaction error = %v", err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("rolled-back writes recorded %+v", got)
	}
}

// The current state is every live sandbox's latest event and every deletion
// after the cursor it was asked from.
func TestListLatestSandboxEvents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range []string{"sandbox-a", "sandbox-b", "sandbox-c"} {
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	a, err := s.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatal(err)
	}
	a.SetState(model.SandboxStateReady)
	if err := s.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	position, err := s.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSandbox(ctx, "project-1", "sandbox-b"); err != nil {
		t.Fatal(err)
	}

	latest, err := s.ListLatestSandboxEvents(ctx, "project-1", position.Head)
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	var got []string
	for _, event := range latest {
		got = append(got, event.SandboxID+" "+event.Type)
	}
	want := []string{"sandbox-c sandbox.created", "sandbox-a sandbox.updated", "sandbox-b sandbox.deleted"}
	if len(got) != len(want) {
		t.Fatalf("latest = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("latest = %v, want %v", got, want)
		}
	}
	// A deletion at or before the cursor is no part of the state after it.
	head, _ := s.GetSandboxEventPosition(ctx)
	latest, err = s.ListLatestSandboxEvents(ctx, "project-1", head.Head)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 2 {
		t.Fatalf("latest after the deletion = %d events, want the two live sandboxes", len(latest))
	}
}

// Retention keeps every sandbox's latest event and moves the watermark past
// what it removes.
func TestPruneSandboxEvents(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range []string{"sandbox-a", "sandbox-b"} {
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	a, err := s.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatal(err)
	}
	a.SetState(model.SandboxStateReady)
	if err := s.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSandbox(ctx, "project-1", "sandbox-b"); err != nil {
		t.Fatal(err)
	}
	if oldest, err := s.OldestPrunableSandboxEvent(ctx); err != nil || oldest == nil {
		t.Fatalf("oldest prunable = %v, %v; want a's created and b's events", oldest, err)
	}
	// Everything is old.
	if err := db.Write.Model(&model.SandboxEvent{}).Where("1 = 1").Update("at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	removed, err := s.PruneSandboxEvents(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	// a's created, b's created, b's deleted.
	if removed != 3 {
		t.Fatalf("removed %d, want 3", removed)
	}
	left := sandboxEvents(t, s, 0)
	if len(left) != 1 || left[0].SandboxID != "sandbox-a" || left[0].Type != model.SandboxEventUpdated {
		t.Fatalf("left %+v, want a's latest", left)
	}
	position, err := s.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if position.PrunedThrough != position.Head {
		t.Fatalf("pruned through %d, want %d, b's deletion", position.PrunedThrough, position.Head)
	}
	if oldest, err := s.OldestPrunableSandboxEvent(ctx); err != nil || oldest != nil {
		t.Fatalf("oldest prunable after prune = %v, %v; want none", oldest, err)
	}
}

// A sandbox from before events gets one, as an update, and only once.
func TestBackfillSandboxEvents(t *testing.T) {
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	old := &model.Sandbox{ID: "sandbox-old", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "old"}
	old.State = model.SandboxStateReady
	if err := db.Write.Create(old).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	for range 2 {
		if err := store.BackfillSandboxEvents(db.Write); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	events := sandboxEvents(t, s, 0)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated || eventData(t, events[0]).State != model.SandboxStateReady {
		t.Fatalf("backfilled %+v, want one sandbox.updated", events)
	}
}

// An archived sandbox has no container and no pool reports on it, so the
// runtime state recorded before the archive is not reported, nor is its
// program.
func TestSandboxEventsReportNoPowerForAnArchivedSandbox(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sandbox.SetState(model.SandboxStateReady)
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: sandbox.ID, State: model.SandboxRuntimeStateRunning}}}
	if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: agentStatusWithProgram("working", "", "busy"), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	cursor := sandboxEvents(t, s, 0)[2].Seq

	current, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.DesiredState = model.DesiredStateArchived
	current.SetState(model.SandboxStateArchived)
	if err := s.UpdateSandbox(ctx, current); err != nil {
		t.Fatal(err)
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 {
		t.Fatalf("after archive: %+v", events)
	}
	if data := eventData(t, events[0]); data.State != model.SandboxStateArchived || data.RuntimeState != "" || data.Program != nil {
		t.Fatalf("archived data = %+v, want no power and no program", data)
	}
	cursor = events[0].Seq

	// A delta that does not mention it says nothing; the complete sync that
	// omits it puts its observation down, and hands nothing to the reconciler.
	sync := func(seq int64, complete bool) []store.SandboxObservation {
		t.Helper()
		observed, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(), Complete: complete})
		if err != nil {
			t.Fatal(err)
		}
		return observed
	}
	sync(2, false)
	if current, _ := s.GetSandbox(ctx, "project-1", sandbox.ID); current.RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("runtime state after a delta = %q, want it untouched", current.RuntimeState)
	}
	if observed := sync(3, true); len(observed) != 0 {
		t.Fatalf("a complete sync handed the archived sandbox on: %+v", observed)
	}
	current, err = s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.RuntimeState != "" {
		t.Fatalf("runtime state after a complete sync = %q, want unobserved", current.RuntimeState)
	}

	// Unarchived, it reads as not yet reported until its pool reports again.
	current.DesiredState = model.DesiredStatePresent
	current.SetState(model.SandboxStatePending)
	if err := s.UpdateSandbox(ctx, current); err != nil {
		t.Fatal(err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 {
		t.Fatalf("after unarchive: %+v", events)
	}
	if data := eventData(t, events[0]); data.RuntimeState != "" || data.Program != nil {
		t.Fatalf("unarchived data = %+v, want no power and no program from before the archive", data)
	}
}

// A state report that changes nothing of a sandbox records nothing, even when
// the sandbox's latest event says something else. The pass each minute is what
// corrects the event (SettleSandboxReports), once.
func TestTheReportsPassCorrectsAnEventThatDoesNotMatch(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	report := func(seq int64, state string) {
		t.Helper()
		batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(), Complete: true,
			Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: state}}}
		if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
			t.Fatalf("state report: %v", err)
		}
	}
	report(1, model.SandboxRuntimeStateStopped)
	events := sandboxEvents(t, s, 0)
	cursor := events[len(events)-1].Seq

	// The row reads running while its latest event says stopped, as a writer
	// that did not record its change leaves it.
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sandbox-1").UpdateColumn("runtime_state", model.SandboxRuntimeStateRunning).Error; err != nil {
		t.Fatal(err)
	}
	report(2, model.SandboxRuntimeStateRunning)
	if events := sandboxEvents(t, s, cursor); len(events) != 0 {
		t.Fatalf("a report that changed nothing recorded %d events", len(events))
	}
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("events = %+v, want running announced", events)
	}
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	if events := sandboxEvents(t, s, events[0].Seq); len(events) != 0 {
		t.Fatalf("a second pass recorded %d events", len(events))
	}
}

// The stream never reads the event log on a read replica: one lagging another
// would let a page and the head it moves to disagree, and skip events. A store
// whose read handle is a replica that has seen none of them still streams
// them.
func TestSandboxEventLogIsNotReadOnAReplica(t *testing.T) {
	ctx := context.Background()
	primary, db := newTestStoreWithDB(t, false)
	createTestPool(t, primary, "project-1", "pool-1")
	if err := primary.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, replica := newTestStoreWithDB(t, false)
	s := store.New(db.Write, replica.Write)

	position, err := s.GetSandboxEventPosition(ctx)
	if err != nil || position.Head == 0 {
		t.Fatalf("position = %+v, %v; want the primary's head", position, err)
	}
	if events, err := s.ListSandboxEventsAfter(ctx, "project-1", 0, 10); err != nil || len(events) == 0 {
		t.Fatalf("events after = %d, %v; want the primary's", len(events), err)
	}
	if events, err := s.ListLatestSandboxEvents(ctx, "project-1", 0); err != nil || len(events) == 0 {
		t.Fatalf("latest events = %d, %v; want the primary's", len(events), err)
	}
}

// Inside a transaction a read on the current-read handle is the transaction's
// own, so it sees what the transaction wrote. The store's current-read handle
// here is another database, which has none of it.
func TestCurrentReadsInsideATransactionAreItsOwn(t *testing.T) {
	ctx := context.Background()
	_, db := newTestStoreWithDB(t, false)
	_, other := newTestStoreWithDB(t, false)
	s := store.New(db.Write, other.Write, store.WithCurrentRead(other.Write))
	if err := s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO child_authority_versions(resource, version) VALUES ('sandboxes/lead', 7)").Error; err != nil {
			return err
		}
		version, err := txStore.ChildAuthorityVersion(ctx, "project-1", "lead", "child", false)
		if err != nil {
			return err
		}
		if !strings.Contains(version, "7") {
			t.Errorf("version in the transaction = %q, want its own write", version)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An event carries the sandbox's tags and the sandbox that created it, and
// the meta write records one when the tags or the name change, and only then
// (ADR 26-11-01-560 §2, ADR 26-12-01-572 §2).
func TestSandboxEventsCarryTagsAndCreator(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	lead := "sandbox-lead"
	if err := db.Write.Create(&model.Sandbox{ID: lead, Name: "lead", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1"}).Error; err != nil {
		t.Fatal(err)
	}
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha", CreatedBySandboxID: &lead}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = "pending"
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	events := sandboxEvents(t, s, 0)
	if len(events) != 1 {
		t.Fatalf("after create: %+v", events)
	}
	if data := eventData(t, events[0]); data.CreatedBySandboxID != lead || data.Tags != nil || data.DisplayState != "starting" {
		t.Fatalf("created data = %+v, want creator %s, no tags, and displayState starting", data, lead)
	}
	cursor := events[0].Seq

	at := time.Now().UTC()
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "worker", Tags: map[string]string{"issue": "427"}}, at); err != nil {
		t.Fatalf("meta: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated {
		t.Fatalf("after tagging: %+v, want one sandbox.updated", events)
	}
	if data := eventData(t, events[0]); data.Tags["issue"] != "427" || data.CreatedBySandboxID != lead {
		t.Fatalf("tagged data = %+v", data)
	}
	cursor = events[0].Seq

	// The box's name is an event's (ADR 26-12-01-572 §2): a rename records
	// one, naming the box by its new name beside its handle.
	at = at.Add(time.Second)
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "renamed", Tags: map[string]string{"issue": "427"}}, at); err != nil {
		t.Fatalf("meta: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated {
		t.Fatalf("after a rename: %+v, want one sandbox.updated", events)
	}
	if data := eventData(t, events[0]); data.Name != "renamed" || data.Handle != "alpha" {
		t.Fatalf("renamed data = %+v, want name renamed and handle alpha", data)
	}
	cursor = events[0].Seq

	// A description-only edit is visible, and restamping it writes nothing.
	at = at.Add(time.Second)
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "renamed", Description: "d", Tags: map[string]string{"issue": "427"}}, at); err != nil {
		t.Fatalf("meta: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Meta.Description != "d" {
		t.Fatalf("description change recorded %+v", events)
	}
	cursor = events[0].Seq
	at = at.Add(time.Second)
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "renamed", Description: "d", Tags: map[string]string{"issue": "427"}}, at); err != nil {
		t.Fatal(err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("restamped meta recorded %+v", got)
	}
	// An older report loses, and records nothing.
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{}, at.Add(-time.Minute)); err != nil {
		t.Fatalf("meta: %v", err)
	}
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("a stale report recorded %+v", got)
	}
	// Clearing the tags is a change.
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{}, at.Add(time.Second)); err != nil {
		t.Fatalf("meta: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Tags != nil || eventData(t, events[0]).Meta != nil {
		t.Fatalf("after clearing meta: %+v, want one event with no meta or tags", events)
	}
}

// An event's displayState is the server's one rule over the row
// (Sandbox.DisplayState), so a failure is an event, and reads as an error,
// though neither axis moved.
func TestSandboxEventsCarryTheDisplayState(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStateReady
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	cursor := sandboxEvents(t, s, 0)[0].Seq
	message := "the pool is gone"
	sandbox.ErrorMessage = &message
	if err := s.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("update: %v", err)
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 {
		t.Fatalf("after an error: %+v, want one event", events)
	}
	if data := eventData(t, events[0]); data.DisplayState != "error" || data.State != model.SandboxStateReady {
		t.Fatalf("data = %+v, want displayState error over state ready", data)
	}
}

// A latest event written before the projection gained a field is brought up
// to date by the backfill, once; one that matches is left alone.
func TestBackfillSandboxEventsUpdatesAStaleLatestEvent(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range []string{"sandbox-tagged", "sandbox-plain"} {
		sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}
		sandbox.DesiredState = model.DesiredStatePresent
		sandbox.State = model.SandboxStateReady
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// Tags written as an older server wrote them, with no event.
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sandbox-tagged").
		UpdateColumn("tags", `{"role":"worker"}`).Error; err != nil {
		t.Fatalf("raw tags: %v", err)
	}
	history := sandboxEvents(t, s, 0)
	var historical map[string]any
	if err := json.Unmarshal(history[0].Data, &historical); err != nil {
		t.Fatal(err)
	}
	delete(historical, "createdAt")
	delete(historical, "pool")
	encoded, err := json.Marshal(historical)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Model(&model.SandboxEvent{}).Where("seq = ?", history[0].Seq).
		UpdateColumn("data", model.RawJSON(encoded)).Error; err != nil {
		t.Fatal(err)
	}
	cursor := history[1].Seq
	for range 2 {
		if err := store.BackfillSandboxEvents(db.Write); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].SandboxID != "sandbox-tagged" || events[0].Type != model.SandboxEventUpdated {
		t.Fatalf("backfilled %+v, want one sandbox.updated for sandbox-tagged", events)
	}
	if data := eventData(t, events[0]); data.Tags["role"] != "worker" || data.CreatedAt == nil || data.Pool == nil {
		t.Fatalf("backfilled snapshot lacks listing fields: %s", events[0].Data)
	}
	if old := sandboxEvents(t, s, 0)[0]; old.Seq != history[0].Seq || eventData(t, old).CreatedAt != nil {
		t.Fatalf("historical event changed: %s", old.Data)
	}
}

func TestSandboxEventsCarryReconcileWarnings(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	box := &model.Sandbox{ID: "sandbox-warning", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "warning"}
	box.DesiredState, box.State, box.RuntimeState = "present", "failed", "running"
	if err := s.CreateSandbox(ctx, box); err != nil {
		t.Fatal(err)
	}
	cursor := sandboxEvents(t, s, 0)[0].Seq
	for _, message := range []string{"ensure failed", "ensure failed differently", ""} {
		box.ErrorMessage = nil
		if message != "" {
			box.ErrorMessage = &message
		}
		if err := s.UpdateSandbox(ctx, box); err != nil {
			t.Fatal(err)
		}
		events := sandboxEvents(t, s, cursor)
		if len(events) != 1 || events[0].Type != model.SandboxEventUpdated {
			t.Fatalf("message %q: events %+v", message, events)
		}
		data := eventData(t, events[0])
		if data.State != "failed" || data.RuntimeState != "running" || data.DisplayState != "running" {
			t.Fatalf("axes changed: %+v", data)
		}
		var wire map[string]any
		if err := json.Unmarshal(events[0].Data, &wire); err != nil {
			t.Fatal(err)
		}
		if message == "" {
			if _, ok := wire["errorMessage"]; ok {
				t.Fatal("cleared error was not omitted")
			}
		} else if wire["errorMessage"] != message {
			t.Fatalf("wire error: %+v", wire)
		}
		cursor = events[0].Seq
		if err := s.UpdateSandbox(ctx, box); err != nil {
			t.Fatal(err)
		}
		if events := sandboxEvents(t, s, cursor); len(events) != 0 {
			t.Fatalf("unchanged warning emitted %+v", events)
		}
	}
	// Old JSON is retained. Startup appends a snapshot carrying the current
	// message even when all the existing fields and display state agree.
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", box.ID).UpdateColumn("error_message", "old ensure failure").Error; err != nil {
		t.Fatal(err)
	}
	old := sandboxEvents(t, s, 0)
	for range 2 {
		if err := store.BackfillSandboxEvents(db.Write); err != nil {
			t.Fatal(err)
		}
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated {
		t.Fatalf("backfill: %+v", events)
	}
	data := eventData(t, events[0])
	if data.ErrorMessage == nil || *data.ErrorMessage != "old ensure failure" || data.DisplayState != "running" {
		t.Fatalf("backfilled %+v", data)
	}
	all := sandboxEvents(t, s, 0)
	for i, event := range old {
		if event.Seq != all[i].Seq || string(event.Data) != string(all[i].Data) {
			t.Fatal("history was rewritten")
		}
	}
}

// An event names a box the way its listing does: once the box is named, its
// events carry that name, not the handle it was created with.
func TestSandboxEventsNameTheBoxAsItsListingDoes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "kind_hawking"}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStateReady
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "Greeting and wait"}, time.Now().UTC()); err != nil {
		t.Fatalf("meta: %v", err)
	}
	named, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	named.RuntimeState = model.SandboxRuntimeStateStopping
	if err := s.UpdateSandbox(ctx, named); err != nil {
		t.Fatalf("power: %v", err)
	}
	events := sandboxEvents(t, s, 0)
	if got := eventData(t, events[len(events)-1]).Name; got != "Greeting and wait" {
		t.Fatalf("latest event names the box %q, want %q, the name ls shows", got, "Greeting and wait")
	}
}

// titledAgentStatus is an agent status whose primary session titled its
// window title and reported msg.
func titledAgentStatus(title, msg string) model.RawJSON {
	status, err := json.Marshal(map[string]any{"sessions": []any{map[string]any{
		"terminalId": "t-1", "primary": true, "title": title,
		"programStatus": map[string]any{"state": "working", "app": "claude-code", "msg": msg},
	}}})
	if err != nil {
		panic(err)
	}
	return status
}

// A harness retitling its window renames a box nobody named, and so is an
// event; a new msg is not, and neither is a retitle a given name hides (ADR
// 26-12-01-572 §2): the name, not the status it is read from, is compared.
func TestSandboxEventsRecordARetitleThatRenamesTheBox(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "kind_hawking"}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStateReady
	sandbox.RuntimeState = model.SandboxRuntimeStateRunning
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	events := sandboxEvents(t, s, 0)
	if data := eventData(t, events[0]); data.Name != "kind_hawking" || data.Handle != "kind_hawking" {
		t.Fatalf("created data = %+v, want the handle as both name and handle", data)
	}
	cursor := events[0].Seq
	status := func(title, msg string) {
		t.Helper()
		if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: titledAgentStatus(title, msg), ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("agent status: %v", err)
		}
	}

	status("Greeting and wait", "saying hello")
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Name != "Greeting and wait" {
		t.Fatalf("after a title: %+v, want one event naming the box by it", events)
	}
	cursor = events[0].Seq

	status("Greeting and wait", "waiting")
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("a new msg recorded %+v", got)
	}

	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{Name: "Daily check"}, time.Now().UTC()); err != nil {
		t.Fatalf("meta: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).Name != "Daily check" {
		t.Fatalf("after naming: %+v, want one event naming the box by its given name", events)
	}
	cursor = events[0].Seq

	status("Something else", "waiting")
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("a retitle under a given name recorded %+v", got)
	}
}

// A box named before events carried its name has a latest event naming it by
// its handle. The backfill database.Migrate runs gives it one naming it as
// its listing does, once (ADR 26-12-01-572 §4).
func TestBackfillSandboxEventsNamesABoxItsLatestEventCalledByItsHandle(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range []string{"sandbox-named", "sandbox-plain"} {
		sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}
		sandbox.DesiredState = model.DesiredStatePresent
		sandbox.State = model.SandboxStateReady
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// The name written, and every latest event rewritten, as an older server
	// left them: named by the handle, with no handle field.
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sandbox-named").
		UpdateColumn("meta_name", "Greeting and wait").Error; err != nil {
		t.Fatalf("raw meta name: %v", err)
	}
	for _, event := range sandboxEvents(t, s, 0) {
		var data map[string]any
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		delete(data, "handle")
		data["name"] = event.SandboxID
		old, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Write.Model(&model.SandboxEvent{}).Where("seq = ?", event.Seq).UpdateColumn("data", string(old)).Error; err != nil {
			t.Fatalf("raw event: %v", err)
		}
	}
	cursor := sandboxEvents(t, s, 0)[1].Seq
	for range 2 {
		if err := store.BackfillSandboxEvents(db.Write); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 2 {
		t.Fatalf("backfilled %+v, want one sandbox.updated for each, the handle added to both", events)
	}
	byID := map[string]model.SandboxEventData{}
	for _, event := range events {
		if event.Type != model.SandboxEventUpdated {
			t.Fatalf("backfilled %+v, want sandbox.updated", event)
		}
		byID[event.SandboxID] = eventData(t, event)
	}
	if data := byID["sandbox-named"]; data.Name != "Greeting and wait" || data.Handle != "sandbox-named" {
		t.Fatalf("named box's data = %+v, want its given name and its handle", data)
	}
	if data := byID["sandbox-plain"]; data.Name != "sandbox-plain" || data.Handle != "sandbox-plain" {
		t.Fatalf("plain box's data = %+v, want its handle as both", data)
	}
}

// A box created with a name has it from its created event on (ADR
// 26-12-01-572 §2, amending 26-11-16-207 §3).
func TestSandboxCreatedEventCarriesTheSeededName(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	seeded := "Fix login flake"
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "kind_hawking", MetaName: &seeded}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStatePending
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	events := sandboxEvents(t, s, 0)
	if len(events) != 1 || events[0].Type != model.SandboxEventCreated {
		t.Fatalf("after create: %+v, want one sandbox.created", events)
	}
	if data := eventData(t, events[0]); data.Name != seeded || data.Handle != "kind_hawking" {
		t.Fatalf("created data = %+v, want name %q and handle kind_hawking", data, seeded)
	}
}

// An out-of-memory kill the sandbox's agent reports is a sandbox event, and
// stays on the box's events once it stops: a stopped box's last kill is most
// often why it stopped. The next boot's first status, which has none, clears
// it (ADR 26-12-01-242 §3).
func TestSandboxEventsCarryTheLastOutOfMemoryKill(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStateReady
	sandbox.MemoryBytes = 2 << 30
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create: %v", err)
	}
	report := func(seq int64, state string) {
		t.Helper()
		batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: time.Now().UTC(),
			Reports: []store.SandboxStateReport{{SandboxID: sandbox.ID, State: state}}}
		if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
			t.Fatalf("state report: %v", err)
		}
	}
	report(1, model.SandboxRuntimeStateRunning)
	cursor := sandboxEvents(t, s, 0)[len(sandboxEvents(t, s, 0))-1].Seq

	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	status := model.RawJSON(`{"sources":[],"sessions":[],"ports":[],"observedAt":"2026-12-02T10:00:01Z",
		"oomKills":{"count":2,"last":{"at":"2026-12-02T10:00:00Z","command":"node","pid":42,"terminalId":"ex_1","limit":"box"}}}`)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: status, ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("agent status: %v", err)
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 {
		t.Fatalf("after a kill: %+v, want one event", events)
	}
	want := model.SandboxOOMKill{At: at, Count: 2, Command: "node", PID: 42, TerminalID: "ex_1", Limit: model.SandboxOOMKillLimitBox, LimitBytes: 2 << 30}
	if got := eventData(t, events[0]).OOMKill; got == nil || *got != want {
		t.Fatalf("oomKill = %+v, want %+v", got, want)
	}
	cursor = events[0].Seq

	report(2, model.SandboxRuntimeStateStopped)
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).OOMKill == nil {
		t.Fatalf("after the box stopped: %+v, want the kill still reported", events)
	}
	cursor = events[0].Seq

	report(3, model.SandboxRuntimeStateRunning)
	cursor = sandboxEvents(t, s, cursor)[0].Seq
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{"sources":[],"sessions":[],"ports":[],"observedAt":"2026-12-02T11:00:00Z"}`), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("agent status: %v", err)
	}
	events = sandboxEvents(t, s, cursor)
	if len(events) != 1 || eventData(t, events[0]).OOMKill != nil {
		t.Fatalf("after a new boot's first status: %+v, want the kill cleared", events)
	}
}

func TestSandboxEventListingReferences(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			const project = "project-1"
			createTestPool(t, s, project, "pool-1")
			harness := &model.HarnessConfig{ID: "config-1", ProjectID: project, Slug: "shell", Name: "Shell"}
			if err := s.CreateHarnessConfig(ctx, harness); err != nil {
				t.Fatal(err)
			}

			localDirectory := "/work/project"
			remote := "https://demo-token@git.example/project.git"
			upstreamURL := url.URL{
				Scheme: "ssh", Host: "git.example", Path: "/project.git",
				User: url.UserPassword("git", "fixture-"+t.Name()),
			}
			upstream := upstreamURL.String()
			safeRemote := "https://git.example/project.git"
			safeUpstream := "ssh://git@git.example/project.git"
			originKey := "host-key"
			box := &model.Sandbox{
				ID: "sandbox-1", ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha",
				Origin: &model.Origin{HostID: "host", Hostname: "workstation"}, OriginKey: &originKey,
				SandboxManifest: model.SandboxManifest{
					HarnessConfigID: &harness.ID,
					Source:          &model.GitSource{Kind: "git", LocalDirectory: &localDirectory, URL: &remote, UpstreamURL: &upstream},
				},
			}
			box.DesiredState, box.State = model.DesiredStateArchived, model.SandboxStateArchived
			if err := s.CreateSandbox(ctx, box); err != nil {
				t.Fatal(err)
			}
			list, err := s.ListSandboxes(ctx, project, "", nil, "")
			if err != nil || len(list) != 1 {
				t.Fatalf("list = %v, %v", list, err)
			}
			events, err := s.ListLatestSandboxEvents(ctx, project, 0)
			if err != nil || len(events) != 1 {
				t.Fatalf("replay = %v, %v", events, err)
			}
			data := eventData(t, events[0])
			expectedSource := *list[0].Source
			expectedSource.URL, expectedSource.UpstreamURL = &safeRemote, &safeUpstream
			if data.CreatedAt == nil || !data.CreatedAt.Equal(list[0].CreatedAt) ||
				data.Config == nil || !reflect.DeepEqual(data.Config.Source, &expectedSource) ||
				!reflect.DeepEqual(data.Origin, list[0].Origin) || !reflect.DeepEqual(data.OriginKey, list[0].OriginKey) ||
				data.Pool == nil || *data.Pool != (model.SandboxEventPool{ID: "pool-1", Name: "pool-1"}) ||
				data.HarnessConfig == nil || *data.HarnessConfig != (model.SandboxEventHarness{ID: harness.ID, Name: harness.Name, Slug: harness.Slug}) {
				t.Fatalf("unexpected replay projection: %s", events[0].Data)
			}

			cursor := events[0].Seq
			pool, err := s.GetPool(ctx, project, box.PoolID)
			if err != nil {
				t.Fatal(err)
			}
			pool.CPUVCPUs++
			if err := s.UpdatePool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			harness.Bundle = "example.com/test:shell"
			if err := s.UpdateHarnessConfig(ctx, harness); err != nil {
				t.Fatal(err)
			}
			if events := sandboxEvents(t, s, cursor); len(events) != 0 {
				t.Fatalf("non-listing writes advanced the stream: %v", events)
			}

			pool.Name = "New Pool"
			harness.Name, harness.Slug = "New Shell", "new-shell"
			if err := s.UpdatePool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateHarnessConfig(ctx, harness); err != nil {
				t.Fatal(err)
			}
			events = sandboxEvents(t, s, cursor)
			if len(events) != 2 || eventData(t, events[0]).Pool.Name != pool.Name ||
				*eventData(t, events[1]).HarnessConfig != (model.SandboxEventHarness{ID: harness.ID, Name: harness.Name, Slug: harness.Slug}) {
				t.Fatalf("expected two rename snapshots, got %v", events)
			}

			cursor = events[1].Seq
			box, err = s.GetSandbox(ctx, project, box.ID)
			if err != nil || box.HarnessConfig == nil {
				t.Fatalf("load associated sandbox: %v", err)
			}
			box.HarnessConfigID = nil
			box.CreatedAt = time.Time{}
			if err := s.UpdateSandbox(ctx, box); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteSandbox(ctx, project, box.ID); err != nil {
				t.Fatal(err)
			}
			events = sandboxEvents(t, s, cursor)
			if len(events) != 2 || eventData(t, events[0]).HarnessConfig != nil ||
				!eventData(t, events[0]).CreatedAt.Equal(list[0].CreatedAt) ||
				events[1].Type != model.SandboxEventDeleted ||
				!eventData(t, events[0]).SameState(eventData(t, events[1])) {
				t.Fatalf("expected association clearing and final deletion snapshot, got %v", events)
			}
		})
	}
}

func TestSandboxEventSerializesReferenceRenamesAndAssociations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, admin, schema := newPostgresTestStore(t)
	const project = "project-1"
	createTestPool(t, s, project, "pool-1")
	config := &model.HarnessConfig{ID: "config-1", ProjectID: project, Slug: "shell", Name: "Shell"}
	if err := s.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	box := &model.Sandbox{ID: "sandbox-1", ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	if err := s.CreateSandbox(ctx, box); err != nil {
		t.Fatal(err)
	}
	locked, finish := make(chan struct{}), make(chan struct{})
	renamed := make(chan error, 1)
	go func() {
		renamed <- s.HarnessConfigsTransaction(ctx, project, func(tx *store.Store, _ *gorm.DB) error {
			config.Name = "Renamed"
			if err := tx.UpdateHarnessConfig(ctx, config); err != nil {
				return err
			}
			close(locked)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-finish:
				return nil
			}
		})
	}()
	select {
	case <-locked:
	case err := <-renamed:
		t.Fatalf("rename failed to acquire its reference lock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// What does not name the harness config does not wait for its rename.
	heartbeatErr := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: project, SandboxID: box.ID, Status: model.RawJSON(`{}`), ObservedAt: time.Now()})
	updateErr := s.UpdateSandbox(ctx, box)
	createErr := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-2", ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "beta"})
	if heartbeatErr != nil || updateErr != nil || createErr != nil {
		t.Fatalf("rename blocked unrelated sandbox writes: heartbeat=%v update=%v create=%v", heartbeatErr, updateErr, createErr)
	}
	// What joins it waits, and records the name the rename leaves.
	joined := make(chan error, 2)
	box.HarnessConfigID = &config.ID
	go func() { joined <- s.UpdateSandbox(ctx, box) }()
	waiting := &model.Sandbox{ID: "sandbox-3", ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "gamma", HarnessConfigID: &config.ID}
	go func() { joined <- s.CreateSandbox(ctx, waiting) }()
	waitForLockWaiters(ctx, t, admin, schema, 2, joined)
	close(finish)
	for _, done := range []chan error{renamed, joined, joined} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, event := range sandboxEvents(t, s, 0) {
		if data := eventData(t, event); data.HarnessConfig != nil && data.HarnessConfig.Name != "Renamed" {
			t.Fatalf("a sandbox that joined the harness config recorded its old name: %s", event.Data)
		}
	}
	box.HarnessConfigID = nil
	if err := s.UpdateSandbox(ctx, box); err != nil {
		t.Fatal(err)
	}
	box.HarnessConfigID = &config.ID
	// Now let the association win, and start a second rename while it is
	// still uncommitted. The rename waits on the harness row the association
	// holds, and must discover the box once it commits.
	if err := s.Transaction(ctx, func(tx *store.Store, _ *gorm.DB) error {
		if err := tx.UpdateSandbox(ctx, box); err != nil {
			return err
		}
		go func() {
			config.Name = "Renamed again"
			renamed <- s.UpdateHarnessConfig(ctx, config)
		}()
		waitForLockWaiters(ctx, t, admin, schema, 1, renamed)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	events := sandboxEvents(t, s, 0)
	data := eventData(t, events[len(events)-1])
	if data.HarnessConfig == nil || data.HarnessConfig.Name != "Renamed again" {
		t.Fatalf("rename after the association retry recorded a stale reference: %s", events[len(events)-1].Data)
	}
}

// waitForLockWaiters waits until at least n sessions are blocked on a lock
// while holding a lock on one of schema's tables. It fails the test if done
// delivers first: what it waited for finished without blocking.
func waitForLockWaiters(ctx context.Context, t *testing.T, admin *database.DB, schema string, n int64, done <-chan error) {
	t.Helper()
	for {
		var count int64
		if err := admin.Write.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity a
			WHERE a.wait_event_type = 'Lock' AND EXISTS (
				SELECT 1 FROM pg_locks l
				JOIN pg_class c ON c.oid = l.relation
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE l.pid = a.pid AND l.granted AND n.nspname = ?)`, schema).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count >= n {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("a write finished without waiting on a lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// A pool rename locks the pool row and then its boxes; recording a pool
// restart writes the same pool and boxes, so it takes the pool row first too.
// Both wait behind a box lock here, then finish in order once it is released.
// Taking a box first, the restart deadlocked with the rename (40P01).
func TestRecordPoolRestartTakesThePoolBeforeItsBoxes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, admin, schema := newPostgresTestStore(t)
	const project = "project-1"
	createTestPool(t, s, project, "pool-1")
	box := &model.Sandbox{ID: "sandbox-1", ProjectID: project, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "alpha"}
	if err := s.CreateSandbox(ctx, box); err != nil {
		t.Fatal(err)
	}
	pool, err := s.GetPool(ctx, project, "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	restarted, renamed := make(chan error, 1), make(chan error, 1)
	if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		var ids []string
		if err := tx.Model(&model.Sandbox{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", box.ID).Pluck("id", &ids).Error; err != nil {
			return err
		}
		go func() {
			restarted <- s.RecordPoolRestart(ctx, pool.ID,
				model.PoolRestart{SandboxIDs: []string{box.ID}}, model.SandboxPoolRestart{})
		}()
		waitForLockWaiters(ctx, t, admin, schema, 1, restarted)
		go func() {
			pool.Name = "Renamed"
			renamed <- s.UpdatePool(ctx, pool)
		}()
		waitForLockWaiters(ctx, t, admin, schema, 2, renamed)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-restarted; err != nil {
		t.Fatalf("record restart: %v", err)
	}
	if err := <-renamed; err != nil {
		t.Fatalf("rename: %v", err)
	}
}
