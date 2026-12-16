package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// powerOperationFixture is two sandboxes on one pool, the first running.
func powerOperationFixture(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		sb := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}
		sb.DesiredState = model.DesiredStatePresent
		sb.State = model.SandboxStateReady
		if err := s.CreateSandbox(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func stalledStart(message string) *model.SandboxPowerOperation {
	began := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	return &model.SandboxPowerOperation{Kind: "start", Step: "apply", BeganAt: began, LastMovedAt: began, Outcome: model.PowerOperationStalled, Message: message}
}

func applyBatch(t *testing.T, s *store.Store, batch store.SandboxStateReportBatch) {
	t.Helper()
	batch.PoolID = "pool-1"
	if batch.BootID == "" {
		batch.BootID = "boot-1"
	}
	if batch.ReportedAt.IsZero() {
		batch.ReportedAt = time.Now().UTC()
	}
	if _, err := s.ApplySandboxStateReports(context.Background(), batch); err != nil {
		t.Fatalf("state report %d: %v", batch.Sequence, err)
	}
}

func readSandbox(t *testing.T, s *store.Store, id string) *model.Sandbox {
	t.Helper()
	sb, err := s.GetSandbox(context.Background(), "project-1", id)
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

// A power operation record rides the state report on a list of its own, and
// writes the sandbox's power operation and nothing else: a box absent from
// `states` keeps or gets its record, a record changes no runtime state, and
// its stalled message is shown with the display state unchanged. A complete
// sync is every record the agent holds, so a box it leaves out holds none
// (ADR 26-12-12-853 §5).
func TestAPowerOperationRecordRidesTheStateReportOnItsOwn(t *testing.T) {
	s := powerOperationFixture(t)
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 1, Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}, {SandboxID: "sandbox-2", State: model.SandboxRuntimeStateStopped}}})

	// A delta that carries only the list.
	stall := stalledStart("apply wrote nothing for 5m0s after its heartbeat")
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 2,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-2", Operation: stall}}})
	sb := readSandbox(t, s, "sandbox-2")
	if sb.PowerOperation == nil || *sb.PowerOperation != *stall {
		t.Fatalf("power operation = %+v, want %+v", sb.PowerOperation, stall)
	}
	if sb.RuntimeState != model.SandboxRuntimeStateStopped || sb.DisplayState() != model.SandboxRuntimeStateStopped {
		t.Fatalf("runtime %q, display %q; want stopped: a record changes no state", sb.RuntimeState, sb.DisplayState())
	}
	if got := sb.RuntimeMessage(); got == nil || *got != stall.Message {
		t.Fatalf("runtime message = %v, want the stall's", got)
	}
	if other := readSandbox(t, s, "sandbox-1"); other.PowerOperation != nil {
		t.Fatalf("a delta wrote a record on a sandbox it did not name: %+v", other.PowerOperation)
	}

	// A complete sync that carries it, the box left out of `states`
	// (unread), keeps it.
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 3, Complete: true,
		Reports:         []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
		Unread:          []string{"sandbox-2"},
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-2", Operation: stall}}})
	if sb := readSandbox(t, s, "sandbox-2"); sb.PowerOperation == nil {
		t.Fatal("a complete sync that carries the record dropped it")
	}

	// A complete sync that leaves it out clears it.
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 4, Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}, {SandboxID: "sandbox-2", State: model.SandboxRuntimeStateRunning}}})
	sb = readSandbox(t, s, "sandbox-2")
	if sb.PowerOperation != nil {
		t.Fatalf("power operation = %+v, want none once a complete sync omits it", sb.PowerOperation)
	}
	if got := sb.RuntimeMessage(); got != nil {
		t.Fatalf("runtime message = %q, want none", *got)
	}
}

// A record has a watermark of its own, so a delayed delta cannot bring back a
// record a later batch dropped or left as it was, and a delta that drops one
// names it with no operation (ADR 26-12-12-853 §5).
func TestAPowerOperationRecordKeepsItsOwnOrder(t *testing.T) {
	s := powerOperationFixture(t)
	running := &model.SandboxPowerOperation{Kind: "start", Step: "boot", BeganAt: time.Now().UTC().Truncate(time.Second), LastMovedAt: time.Now().UTC().Truncate(time.Second), Outcome: model.PowerOperationRunning}
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 5,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1", Operation: running}}})
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 6,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1"}}})
	if sb := readSandbox(t, s, "sandbox-1"); sb.PowerOperation != nil {
		t.Fatalf("power operation = %+v, want the one the delta dropped gone", sb.PowerOperation)
	}

	// The record's delta arrives after the drop.
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 5,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1", Operation: running}}})
	if sb := readSandbox(t, s, "sandbox-1"); sb.PowerOperation != nil {
		t.Fatalf("a delayed delta brought back %+v", sb.PowerOperation)
	}

	// The two watermarks are apart, since a delta can carry either list
	// alone: a delta of `states` at a later sequence does not refuse the
	// record's delta that was sent before it.
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 8,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}}})
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 7,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1", Operation: running}}})
	if sb := readSandbox(t, s, "sandbox-1"); sb.PowerOperation == nil {
		t.Fatal("a delta of states alone refused the record's own delta")
	}
}

// An archived box is not the pool's to report on: its record is not written
// by the list, is cleared with its observation by the complete sync's
// put-down, and is not shown or carried by its events past the archive
// intent (ADR 26-12-12-853 §5).
func TestAnArchivedBoxsPowerOperationIsPutDown(t *testing.T) {
	ctx := context.Background()
	s := powerOperationFixture(t)
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 1,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-2", Operation: stalledStart("stop: the guest refused to power off")}}})

	sb := readSandbox(t, s, "sandbox-2")
	sb.IncrementGeneration()
	sb.RecordIntent(model.DesiredStateArchived)
	if err := s.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	sb = readSandbox(t, s, "sandbox-2")
	if sb.CurrentPowerOperation() != nil || sb.RuntimeMessage() != nil {
		t.Fatalf("power operation %+v and message %v served past the archive intent", sb.CurrentPowerOperation(), sb.RuntimeMessage())
	}
	events := sandboxEvents(t, s, 0)
	if data := eventData(t, events[len(events)-1]); data.SandboxID != "sandbox-2" || data.PowerOperation != nil {
		t.Fatalf("latest event %+v, want sandbox-2's with no power operation", data)
	}

	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 2,
		PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-2", Operation: stalledStart("a newer stall")}}})
	if sb := readSandbox(t, s, "sandbox-2"); sb.PowerOperation == nil || sb.PowerOperation.Message != "stop: the guest refused to power off" {
		t.Fatalf("power operation = %+v, want the list to have left an archived box's record alone", sb.PowerOperation)
	}
	applyBatch(t, s, store.SandboxStateReportBatch{Sequence: 3, Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}}})
	if sb := readSandbox(t, s, "sandbox-2"); sb.PowerOperation != nil {
		t.Fatalf("power operation = %+v, want the put-down to clear it, so an unarchive brings no old stall back", sb.PowerOperation)
	}
}

// The event reports a record's kind, outcome and message only: a change of
// step makes no event, and a change of outcome or message makes one (ADR
// 26-12-12-853 §5).
func TestAPowerOperationsStepMakesNoEvent(t *testing.T) {
	s := powerOperationFixture(t)
	began := time.Now().UTC().Truncate(time.Second)
	record := func(seq int64, step, outcome, message string) {
		applyBatch(t, s, store.SandboxStateReportBatch{Sequence: seq,
			PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1", Operation: &model.SandboxPowerOperation{
				Kind: "start", Step: step, BeganAt: began, LastMovedAt: began.Add(time.Duration(seq) * time.Second), Outcome: outcome, Message: message,
			}}}})
	}
	cursor := func() int64 {
		events := sandboxEvents(t, s, 0)
		return events[len(events)-1].Seq
	}

	record(1, "boot", model.PowerOperationRunning, "")
	events := sandboxEvents(t, s, 0)
	data := eventData(t, events[len(events)-1])
	if data.PowerOperation == nil || *data.PowerOperation != (model.SandboxEventPowerOperation{Kind: "start", Outcome: model.PowerOperationRunning}) {
		t.Fatalf("event power operation = %+v, want the running start", data.PowerOperation)
	}
	at := cursor()
	record(2, "apply", model.PowerOperationRunning, "")
	if got := sandboxEvents(t, s, at); len(got) != 0 {
		t.Fatalf("a change of step made %d events", len(got))
	}
	record(3, "apply", model.PowerOperationStalled, "apply wrote nothing for 5m0s")
	got := sandboxEvents(t, s, at)
	if len(got) != 1 {
		t.Fatalf("a stall made %d events, want one", len(got))
	}
	if data := eventData(t, got[0]); data.PowerOperation == nil || data.PowerOperation.Message != "apply wrote nothing for 5m0s" || data.ErrorMessage == nil || *data.ErrorMessage != "apply wrote nothing for 5m0s" {
		t.Fatalf("stall event = %+v, want its outcome and message, and the message as the box's", data)
	}
}

// A stall is recorded from its generation's first stalled answer, which no
// later one moves, with the latest message, only while that generation is
// current, and cleared for it alone (ADR 26-12-12-853 §4).
func TestASandboxStallKeepsItsFirstTime(t *testing.T) {
	ctx := context.Background()
	s := powerOperationFixture(t)
	sb := readSandbox(t, s, "sandbox-1")
	sb.IncrementGeneration()
	if err := s.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	since, ok, err := s.RecordSandboxStall(ctx, sb, sb.Generation, "first", first)
	if err != nil || !ok || !since.Equal(first) {
		t.Fatalf("first stall = %v, %v, %v; want recorded since %v", since, ok, err, first)
	}
	since, ok, err = s.RecordSandboxStall(ctx, sb, sb.Generation, "second", time.Now())
	if err != nil || !ok || !since.Equal(first) {
		t.Fatalf("second stall = %v, %v, %v; want the first's time kept", since, ok, err)
	}
	stalled := readSandbox(t, s, "sandbox-1")
	if stalled.StallError == nil || *stalled.StallError != "second" {
		t.Fatalf("stall error = %v, want the latest", stalled.StallError)
	}
	if got := stalled.RuntimeMessage(); got == nil || *got != "second" {
		t.Fatalf("runtime message = %v, want the stall's", got)
	}

	if _, ok, err := s.RecordSandboxStall(ctx, sb, sb.Generation-1, "stale", time.Now()); err != nil || ok {
		t.Fatalf("a superseded generation's stall = %v, %v; want nothing recorded", ok, err)
	}
	if err := s.ClearSandboxStall(ctx, sb, sb.Generation-1); err != nil {
		t.Fatal(err)
	}
	if readSandbox(t, s, "sandbox-1").StalledSince == nil {
		t.Fatal("clearing another generation cleared this one's stall")
	}
	if err := s.ClearSandboxStall(ctx, sb, sb.Generation); err != nil {
		t.Fatal(err)
	}
	cleared := readSandbox(t, s, "sandbox-1")
	if cleared.StalledSince != nil || cleared.StallError != nil || cleared.RuntimeMessage() != nil {
		t.Fatalf("after clearing: since %v, error %v, message %v; want none", cleared.StalledSince, cleared.StallError, cleared.RuntimeMessage())
	}
}

// A stall answered to a reconcile whose copy of the row predates another
// reconcile's landing is not recorded: that one landed the operation, and a
// clock recorded then would outlive its stall into a later rebuild of the
// generation (ADR 26-12-12-853 §4). The landing is told by the epoch it
// bumps, since a rebuild of an observed generation writes nothing else that
// moves.
func TestASandboxStallIsNotRecordedFromACopyALandingPredates(t *testing.T) {
	ctx := context.Background()
	s := powerOperationFixture(t)
	sb := readSandbox(t, s, "sandbox-1")
	sb.IncrementGeneration()
	if err := s.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		sawStall bool
	}{
		{"a first stall", false},
		{"a stall the copy saw", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sawStall {
				fresh := readSandbox(t, s, "sandbox-1")
				if _, ok, err := s.RecordSandboxStall(ctx, fresh, fresh.Generation, "first", time.Now().Add(-time.Hour)); err != nil || !ok {
					t.Fatalf("the stall = %v, %v; want it recorded", ok, err)
				}
			}
			loser := readSandbox(t, s, "sandbox-1")
			// The winner's rebuild lands on the observed generation.
			if err := s.ClearSandboxStall(ctx, loser, loser.Generation); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.RecordSandboxStall(ctx, loser, loser.Generation, "late", time.Now()); err != nil || ok {
				t.Fatalf("a stall from a copy read before the landing = %v, %v; want nothing recorded", ok, err)
			}
			if got := readSandbox(t, s, "sandbox-1"); got.StalledSince != nil {
				t.Fatalf("stall since %v recorded after the landing", got.StalledSince)
			}
			after := readSandbox(t, s, "sandbox-1")
			if _, ok, err := s.RecordSandboxStall(ctx, after, after.Generation, "next", time.Now()); err != nil || !ok {
				t.Fatalf("a stall from a copy read after the landing = %v, %v; want it recorded", ok, err)
			}
			if err := s.ClearSandboxStall(ctx, after, after.Generation); err != nil {
				t.Fatal(err)
			}
		})
	}
}
