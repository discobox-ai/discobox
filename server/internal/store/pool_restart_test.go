package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A restart of a pool's host is recorded on the pool and on each box it
// stopped, which is announced on the event stream; a whole-row save of a copy
// read before it keeps it; a report of the box still stopped keeps it; and the
// first report that observes the box running clears it, while the pool keeps
// its record (ADR 26-12-02-200 §§2–3).
func TestPoolRestartIsRecordedUntilTheBoxRunsAgain(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	createTestPool(t, s, "project-1", "pool-2")
	for _, sb := range []struct{ id, pool string }{{"sandbox-a", "pool-1"}, {"sandbox-b", "pool-1"}, {"sandbox-c", "pool-1"}, {"sandbox-d", "pool-2"}} {
		row := &model.Sandbox{ID: sb.id, ProjectID: "project-1", PoolID: sb.pool, CreatedByUserID: "user-1", Name: sb.id}
		row.DesiredState = model.DesiredStatePresent
		row.State = model.SandboxStateReady
		if err := s.CreateSandbox(ctx, row); err != nil {
			t.Fatalf("create %s: %v", sb.id, err)
		}
	}
	report := func(seq int64, at time.Time, complete bool, states map[string]string) {
		t.Helper()
		batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: seq, ReportedAt: at, Complete: complete}
		for id, state := range states {
			batch.Reports = append(batch.Reports, store.SandboxStateReport{SandboxID: id, State: state})
		}
		if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
			t.Fatalf("report %d: %v", seq, err)
		}
	}
	began := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	report(1, began.Add(-time.Minute), false, map[string]string{
		"sandbox-a": model.SandboxRuntimeStateRunning,
		"sandbox-b": model.SandboxRuntimeStateSuspended,
		"sandbox-c": model.SandboxRuntimeStateStopped,
	})

	// The boxes a restart stops are the pool's that are up: a stopped one is
	// not, and another pool's is not on it.
	up, err := s.ListSandboxIDsUpOnPool(ctx, "project-1", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sandbox-a", "sandbox-b"}; !slices.Equal(up, want) {
		t.Fatalf("up on pool-1 = %v, want %v", up, want)
	}
	read := func(id string) *model.Sandbox {
		t.Helper()
		row, err := s.GetSandbox(ctx, "project-1", id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	stale := read("sandbox-a")

	position, err := s.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restart := model.PoolRestart{At: began, Reason: "pool agent has not reported; the pool's VM was gone", SandboxIDs: append(up, "sandbox-d")}
	box := model.SandboxPoolRestart{At: began, Reason: "the pool's VM was gone"}
	if err := s.RecordPoolRestart(ctx, "pool-1", restart, box); err != nil {
		t.Fatalf("record restart: %v", err)
	}
	pool, err := s.GetPoolByID(ctx, "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	if pool.LastRestart == nil || !pool.LastRestart.At.Equal(began) || pool.LastRestart.Reason != restart.Reason || !slices.Equal(pool.LastRestart.SandboxIDs, restart.SandboxIDs) {
		t.Fatalf("pool's last restart = %+v, want %+v", pool.LastRestart, restart)
	}
	want := box
	for _, id := range []string{"sandbox-a", "sandbox-b"} {
		if got := read(id).PoolRestart; got == nil || !got.At.Equal(want.At) || got.Reason != want.Reason {
			t.Fatalf("%s's pool restart = %+v, want %+v", id, got, want)
		}
	}
	if got := read("sandbox-c").PoolRestart; got != nil {
		t.Fatalf("a box the restart did not name records %+v", got)
	}
	if got := read("sandbox-d").PoolRestart; got != nil {
		t.Fatalf("a box on another pool records %+v", got)
	}
	// The record is reported of a box only while it is down: the suspended
	// box's event carries it at once, and the one still read as running
	// gets it when its new agent reports it stopped.
	announced := func(after int64) map[string]*model.SandboxPoolRestart {
		t.Helper()
		seen := map[string]*model.SandboxPoolRestart{}
		for _, event := range sandboxEvents(t, s, after) {
			data := eventData(t, event)
			if event.Type != model.SandboxEventUpdated {
				t.Fatalf("event %+v, want sandbox.updated", data)
			}
			seen[data.SandboxID] = data.PoolRestart
		}
		return seen
	}
	if got := announced(position.Head); len(got) != 1 || got["sandbox-b"] == nil || got["sandbox-b"].Reason != box.Reason {
		t.Fatalf("events after the restart = %+v, want the suspended box's, carrying the restart", got)
	}
	position, err = s.GetSandboxEventPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A whole-row save of a copy read before the restart does not drop it.
	stale.ObservedGeneration++
	if err := s.UpdateSandbox(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if read("sandbox-a").PoolRestart == nil {
		t.Fatal("a whole-row save dropped the pool restart")
	}

	// The new agent reports the boxes stopped: the record stands.
	report(2, began.Add(time.Second), true, map[string]string{
		"sandbox-a": model.SandboxRuntimeStateStopped,
		"sandbox-b": model.SandboxRuntimeStateStopped,
		"sandbox-c": model.SandboxRuntimeStateStopped,
	})
	if a := read("sandbox-a"); a.RuntimeState != model.SandboxRuntimeStateStopped || a.PoolRestart == nil || read("sandbox-b").PoolRestart == nil {
		t.Fatalf("after a report of the boxes stopped: %s with %+v; want the restart kept", a.RuntimeState, a.PoolRestart)
	}
	if got := announced(position.Head)["sandbox-a"]; got == nil || got.Reason != box.Reason {
		t.Fatalf("sandbox-a's event once stopped carries %+v, want the restart", got)
	}

	// A use starts one: the report that sees it running clears its record,
	// and only its own.
	report(3, began.Add(2*time.Second), false, map[string]string{"sandbox-a": model.SandboxRuntimeStateRunning})
	if got := read("sandbox-a").PoolRestart; got != nil {
		t.Fatalf("a box observed running still records %+v", got)
	}
	if read("sandbox-b").PoolRestart == nil {
		t.Fatal("another box's report cleared this one's restart")
	}
	if pool, err := s.GetPoolByID(ctx, "pool-1"); err != nil || pool.LastRestart == nil {
		t.Fatalf("the pool's record = %+v, %v; want it kept", pool.LastRestart, err)
	}
	latest, err := s.ListLatestSandboxEvents(ctx, "project-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range latest {
		if data := eventData(t, event); data.SandboxID == "sandbox-a" && data.PoolRestart != nil {
			t.Fatalf("sandbox-a's latest event still carries %+v", data.PoolRestart)
		}
	}
}

// A restart recorded after the new agent already reported a box running again
// (a use started it while the repair was finishing) is cleared by the next
// report from after the restart began, though it is no transition.
func TestPoolRestartRecordedLateIsClearedByTheNextRunningReport(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	row := &model.Sandbox{ID: "sandbox-a", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "a"}
	row.DesiredState = model.DesiredStatePresent
	if err := s.CreateSandbox(ctx, row); err != nil {
		t.Fatal(err)
	}
	began := time.Now().UTC().Add(-time.Minute)
	apply := func(seq int64, at time.Time) {
		t.Helper()
		batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-2", Sequence: seq, ReportedAt: at, Complete: true,
			Reports: []store.SandboxStateReport{{SandboxID: "sandbox-a", State: model.SandboxRuntimeStateRunning}}}
		if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	apply(1, began.Add(time.Second))
	if err := s.RecordPoolRestart(ctx, "pool-1", model.PoolRestart{At: began, Reason: "the pool's VM was gone", SandboxIDs: []string{"sandbox-a"}}, model.SandboxPoolRestart{At: began, Reason: "the pool's VM was gone"}); err != nil {
		t.Fatal(err)
	}
	apply(2, began.Add(30*time.Second))
	if got, err := s.GetSandbox(ctx, "project-1", "sandbox-a"); err != nil || got.PoolRestart != nil {
		t.Fatalf("pool restart after a running report from after it = %+v, %v; want none", got.PoolRestart, err)
	}
}
