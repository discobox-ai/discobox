package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// openStore opens a store under a temporary directory and closes it when the
// test ends. The close is what makes the cleanup work: sqlite holds the file
// open, and Windows refuses to remove a file another handle still has, so a
// store left open fails t.TempDir's RemoveAll rather than the assertion.
func openStore(ctx context.Context, t *testing.T, dsn string) *Store {
	t.Helper()
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return st
}

func TestRecordAndListEvents(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	if err := st.RecordExecEvent(ctx, "ex_1", testCaller, "exec.created", "created", map[string]any{"harnessId": "codex"}); err != nil {
		t.Fatalf("record event: %v", err)
	}
	events, err := st.ListEvents(ctx, ExecEventFilter{ExecID: "ex_1", Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events) != 1 || events[0].Type != "exec.created" || events[0].Details["harnessId"] != "codex" {
		t.Fatalf("events = %#v", events)
	}
}

func TestPrimaryTerminalLaunchedMarker(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "harness.db")
	st := openStore(ctx, t, dbPath)
	launched, err := st.PrimaryTerminalLaunched(ctx)
	if err != nil {
		t.Fatalf("primary launched: %v", err)
	}
	if launched {
		t.Fatalf("expected primary not launched initially")
	}
	if err := st.MarkPrimaryTerminalLaunched(ctx); err != nil {
		t.Fatalf("mark primary launched: %v", err)
	}
	// Marking twice must be idempotent (upsert).
	if err := st.MarkPrimaryTerminalLaunched(ctx); err != nil {
		t.Fatalf("mark primary launched again: %v", err)
	}
	// A freshly reopened store (simulating a sandbox restart) must observe the
	// durable marker.
	reopened := openStore(ctx, t, dbPath)
	launched, err = reopened.PrimaryTerminalLaunched(ctx)
	if err != nil {
		t.Fatalf("primary launched after reopen: %v", err)
	}
	if !launched {
		t.Fatalf("expected primary launched after mark")
	}
}

func TestRecordAndListHarnessHooks(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	_, err := st.RecordHarnessHook(ctx, HarnessHookRecord{
		TerminalID: "agt_1",
		Provider:   "codex",
		Event:      "PreToolUse",
		Payload:    json.RawMessage(`{"tool_name":"Bash"}`),
	})
	if err != nil {
		t.Fatalf("record hook: %v", err)
	}
	hooks, err := st.ListHarnessHooks(ctx, HarnessHookFilter{TerminalID: "agt_1", Limit: 10})
	if err != nil {
		t.Fatalf("list hooks: %v", err)
	}
	if len(hooks) != 1 || hooks[0].Provider != "codex" || hooks[0].Event != "PreToolUse" {
		t.Fatalf("hooks = %#v", hooks)
	}
	if string(hooks[0].Payload) != `{"tool_name":"Bash"}` {
		t.Fatalf("payload = %s", hooks[0].Payload)
	}
}

func TestExecRecordIsDurableAndImmutable(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	created := time.Now().UTC()
	rec := execs.Exec{
		ID:        "ex_1",
		Command:   []string{"codex", "say hello"},
		Workdir:   "/workspace",
		TTY:       true,
		CreatedAt: created,
		Metadata:  map[string]string{"harnessId": "codex", "primary": "true"},
	}
	if err := st.SaveExecRecord(ctx, rec); err != nil {
		t.Fatalf("save record: %v", err)
	}
	// Observing status must not touch the immutable record.
	exited := time.Now().UTC()
	code := int64(0)
	if err := st.ObserveExec(ctx, execs.Exec{ID: "ex_1", Status: execs.StatusExited, ExitedAt: &exited, ExitCode: &code}); err != nil {
		t.Fatalf("observe: %v", err)
	}
	// A second save with different metadata must be ignored (immutable).
	if err := st.SaveExecRecord(ctx, execs.Exec{ID: "ex_1", Command: []string{"other"}, Metadata: map[string]string{"harnessId": "changed"}}); err != nil {
		t.Fatalf("second save: %v", err)
	}
	records, err := st.LoadExecRecords(ctx)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	got := records[0]
	if got.Metadata["harnessId"] != "codex" || got.Metadata["primary"] != "true" {
		t.Fatalf("metadata not durable/immutable: %v", got.Metadata)
	}
	if len(got.Command) != 2 || got.Command[0] != "codex" {
		t.Fatalf("command = %v", got.Command)
	}
	// Status is joined from the latest ExecState observation.
	if got.Status != execs.StatusExited {
		t.Fatalf("status = %q, want exited (joined from ExecState)", got.Status)
	}
}

func TestObserveExecRecordsTransitions(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	createdAt := time.Now().UTC()
	status := execs.Exec{ID: "ex_1", Status: execs.StatusRunning, CreatedAt: createdAt}
	if err := st.ObserveExec(ctx, status); err != nil {
		t.Fatalf("observe running: %v", err)
	}
	exitedAt := time.Now().UTC()
	code := int64(7)
	status.Status = execs.StatusFailed
	status.ExitedAt = &exitedAt
	status.ExitCode = &code
	if err := st.ObserveExec(ctx, status); err != nil {
		t.Fatalf("observe failed: %v", err)
	}
	events, err := st.ListEvents(ctx, ExecEventFilter{ExecID: "ex_1", Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		seen[event.Type] = true
	}
	for _, typ := range []string{"exec.observed", "exec.status.changed", "exec.exited"} {
		if !seen[typ] {
			t.Fatalf("missing event %s in %#v", typ, events)
		}
	}
}

func TestResourceSamplesRespectRetention(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	for i := range 3 {
		_, err := st.RecordResourceSample(ctx, ResourceSample{
			TerminalID: "agt_1",
			SampledAt:  time.Unix(int64(i), 0).UTC(),
			Source:     "test",
			Data:       []byte(`{"index":` + string(rune('0'+i)) + `}`),
		}, 2)
		if err != nil {
			t.Fatalf("record sample %d: %v", i, err)
		}
	}
	samples, err := st.ListResourceSamples(ctx, "agt_1", 10)
	if err != nil {
		t.Fatalf("list samples: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("len(samples) = %d, want 2: %#v", len(samples), samples)
	}
	if samples[0].SampledAt.Unix() != 1 || samples[1].SampledAt.Unix() != 2 {
		t.Fatalf("samples not oldest-to-newest retained tail: %#v", samples)
	}
}

func TestExecLogChunksAreOrderedAndDeletable(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	base := time.Now().UTC()
	for i := range 3 {
		if err := st.AppendExecLogChunk(ctx, "exec_1", base.Add(time.Duration(i)*time.Minute), "zstd", []byte{byte(i)}, 10); err != nil {
			t.Fatalf("append chunk %d: %v", i, err)
		}
	}
	// A second exec's chunks must not leak into the first exec's read.
	if err := st.AppendExecLogChunk(ctx, "exec_2", base, "zstd", []byte{9}, 1); err != nil {
		t.Fatalf("append other exec chunk: %v", err)
	}
	chunks, err := st.ListExecLogChunks(ctx, "exec_1")
	if err != nil {
		t.Fatalf("list chunks: %v", err)
	}
	if len(chunks) != 3 {
		t.Fatalf("len(chunks) = %d, want 3: %#v", len(chunks), chunks)
	}
	for i, chunk := range chunks {
		if chunk.Data[0] != byte(i) {
			t.Fatalf("chunks[%d] = %#v, want oldest-first order", i, chunk)
		}
	}
	if err := st.DeleteExecLog(ctx, "exec_1"); err != nil {
		t.Fatalf("delete log: %v", err)
	}
	chunks, err = st.ListExecLogChunks(ctx, "exec_1")
	if err != nil {
		t.Fatalf("list chunks after delete: %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("len(chunks) after delete = %d, want 0", len(chunks))
	}
	remaining, err := st.ListExecLogChunks(ctx, "exec_2")
	if err != nil {
		t.Fatalf("list other exec chunks: %v", err)
	}
	if len(remaining) != 1 {
		t.Fatalf("deleting exec_1 must not remove exec_2's chunks: %#v", remaining)
	}
}

func TestExecLogChunksPruneBeyondRetention(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	now := time.Now().UTC()
	if err := st.AppendExecLogChunk(ctx, "exec_1", now.Add(-execs.HistoryRetention-time.Hour), "zstd", []byte{1}, 1); err != nil {
		t.Fatalf("append stale chunk: %v", err)
	}
	if err := st.AppendExecLogChunk(ctx, "exec_1", now, "zstd", []byte{2}, 1); err != nil {
		t.Fatalf("append fresh chunk: %v", err)
	}
	chunks, err := st.ListExecLogChunks(ctx, "exec_1")
	if err != nil {
		t.Fatalf("list chunks: %v", err)
	}
	if len(chunks) != 1 || chunks[0].Data[0] != 2 {
		t.Fatalf("chunks = %#v, want only the fresh chunk retained", chunks)
	}
}

// Deleting an exec's record removes its identity and observed status together,
// so nothing reads it back, and leaves its events: those are history.
func TestDeleteExecRecordKeepsEvents(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	exec := execs.Exec{ID: "ex_1", Command: []string{"codex"}, Status: execs.StatusRunning, CreatedAt: time.Now().UTC()}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record: %v", err)
	}
	if err := st.ObserveExec(ctx, exec); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if err := st.DeleteExecRecord(ctx, "ex_1"); err != nil {
		t.Fatalf("delete record: %v", err)
	}
	records, err := st.LoadExecRecords(ctx)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("records = %#v, want none", records)
	}
	var states int64
	if err := st.read.Model(&ExecState{}).Where("exec_id = ?", "ex_1").Count(&states).Error; err != nil {
		t.Fatalf("count states: %v", err)
	}
	if states != 0 {
		t.Fatalf("observed status survived the delete")
	}
	events, err := st.ListEvents(ctx, ExecEventFilter{ExecID: "ex_1", Limit: 10})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("deleting the record removed the exec's events")
	}
}

// A store written before DeleteExecRecord existed still holds the records of
// execs it deleted. Opening it purges those, and nothing that might be live: a
// purge cannot be undone, so either sign of an id created again keeps it.
func TestOpenPurgesRecordsOfDeletedExecs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "harness.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// Every step waits for the clock to pass the one before: the purge orders
	// events by time, and Windows' clock can date two quick steps the same.
	var last time.Time
	tick := func() {
		for !time.Now().UTC().After(last) {
			time.Sleep(100 * time.Microsecond)
		}
	}
	done := func() { last = time.Now().UTC() }
	event := func(id, typ string) {
		tick()
		if err := st.RecordExecEvent(ctx, id, testCaller, typ, typ, nil); err != nil {
			t.Fatalf("record event: %v", err)
		}
		done()
	}
	// observe upserts the status row as an exec's run would, started at
	// startedAt; a left-behind record is re-observed with its old run's start.
	observe := func(id string, startedAt time.Time, status execs.Status) {
		tick()
		if err := st.ObserveExec(ctx, execs.Exec{ID: id, Status: status, CreatedAt: startedAt, StartedAt: &startedAt}); err != nil {
			t.Fatalf("observe: %v", err)
		}
		done()
	}
	create := func(id string) time.Time {
		tick()
		startedAt := time.Now().UTC()
		if err := st.SaveExecRecord(ctx, execs.Exec{ID: id, Command: []string{"codex"}, CreatedAt: startedAt}); err != nil {
			t.Fatalf("save record: %v", err)
		}
		event(id, "exec.created")
		observe(id, startedAt, execs.StatusRunning)
		return startedAt
	}

	// Deleted, then re-read from its left-behind record: neither the
	// observation events that produced nor an attach ending is a sign of life.
	ghostStarted := create("ex_deleted")
	event("ex_deleted", "exec.deleted")
	observe("ex_deleted", ghostStarted, execs.StatusLost)
	event("ex_deleted", "exec.status.changed")
	// Closed with a client attached: its attach ends after the deletion.
	event("ex_deleted", "exec.attach.closed")
	// Deleted and created again under the same id, with every event.
	create("primary")
	event("primary", "exec.deleted")
	create("primary")
	// Created again, but the exec.created write was lost: the status row,
	// upserted from the new exec, still says so.
	create("ex_created_quietly")
	event("ex_created_quietly", "exec.deleted")
	tick()
	observe("ex_created_quietly", time.Now().UTC(), execs.StatusRunning)
	// Created again, and it is the status row that never landed.
	create("ex_observed_quietly")
	event("ex_observed_quietly", "exec.deleted")
	event("ex_observed_quietly", "exec.started")
	// Never deleted.
	create("ex_live")

	// What an older agent's store looks like: the purge never ran.
	if err := st.write.Where("key = ?", deletedExecRecordsPurgedKey).Delete(&AgentState{}).Error; err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	st = openStore(ctx, t, dbPath)
	records, err := st.LoadExecRecords(ctx)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	got := map[string]bool{}
	for _, record := range records {
		got[record.ID] = true
	}
	want := map[string]bool{"primary": true, "ex_created_quietly": true, "ex_observed_quietly": true, "ex_live": true}
	if len(got) != len(want) {
		t.Fatalf("records = %v, want %v", got, want)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("records = %v, want %v", got, want)
		}
	}
	var states []ExecState
	if err := st.read.Find(&states).Error; err != nil {
		t.Fatalf("load states: %v", err)
	}
	for _, state := range states {
		if state.ExecID == "ex_deleted" {
			t.Fatal("the deleted exec's observed status survived the purge")
		}
	}
	if len(states) != len(want) {
		t.Fatalf("states = %d, want %d", len(states), len(want))
	}
}

// restamp spreads a table's rows one second apart in the order they were
// written, and writes each row's new time back through the pointers given, so a
// test that asserts what a time bound keeps does not depend on how finely the
// host's clock ticks: a bound at a time two rows share keeps both of them.
func restamp(ctx context.Context, t *testing.T, st *Store, table string, out ...*time.Time) {
	t.Helper()
	var ids []string
	if err := st.read.WithContext(ctx).Raw("select id from " + table + " order by rowid").Scan(&ids).Error; err != nil {
		t.Fatalf("read %s order: %v", table, err)
	}
	if len(out) > 0 && len(out) != len(ids) {
		t.Fatalf("%s has %d rows, restamping %d", table, len(ids), len(out))
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range ids {
		at := base.Add(time.Duration(i) * time.Second)
		// Through the same table the store writes, so the text SQLite compares
		// is written the way the store writes it.
		if err := st.write.WithContext(ctx).Table(table).Where("id = ?", id).Update("created_at", at).Error; err != nil {
			t.Fatalf("restamp %s: %v", table, err)
		}
		if i < len(out) {
			*out[i] = at
		}
	}
}

// A terminal wait finds the first hook it named that was recorded after a
// point, behind any number it did not name, and is woken when one is recorded
// (ADR 0137 §3).
func TestFirstHarnessHookSinceAndSignal(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	record := func(terminalID, event string) HarnessHookRecord {
		t.Helper()
		signal := st.HarnessHookSignal()
		hook, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: terminalID, Provider: "claude", Event: event})
		if err != nil {
			t.Fatalf("record hook: %v", err)
		}
		select {
		case <-signal:
		default:
			t.Fatalf("recording %s did not signal", event)
		}
		return hook
	}
	first := record("exec_1", "UserPromptSubmit")
	record("exec_2", "Stop")
	// More hooks it did not name than any page would hold.
	for range 600 {
		record("exec_1", "PreToolUse")
	}
	stop := record("exec_1", "Stop")
	record("exec_1", "Stop")

	got, err := st.FirstHarnessHookSince(ctx, "exec_1", first.CreatedAt, []string{"Stop", "Notification"})
	if err != nil {
		t.Fatalf("first hook since: %v", err)
	}
	if got == nil || got.ID != stop.ID {
		t.Fatalf("hook = %+v, want this terminal's first Stop after the prompt, behind the tool calls", got)
	}
	if none, err := st.FirstHarnessHookSince(ctx, "exec_1", first.CreatedAt, []string{"SessionEnd"}); err != nil || none != nil {
		t.Fatalf("hook = %+v, %v; want none for an event never recorded", none, err)
	}
}

// Resume points and hook stamps share one clock that never repeats, so a hook
// recorded in the same wall-clock tick as the point, or as the hook before it,
// still comes after it. Windows' clock ticks coarsely enough for both.
func TestHarnessHookClockNeverRepeats(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "clock.db"))
	since := st.HarnessHookResumePoint()
	var last time.Time
	for i := range 50 {
		hook, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "exec_1", Provider: "claude", Event: "Stop"})
		if err != nil {
			t.Fatalf("record hook: %v", err)
		}
		got, err := st.FirstHarnessHookSince(ctx, "exec_1", since, []string{"Stop"})
		if err != nil {
			t.Fatalf("first hook since: %v", err)
		}
		if got == nil || got.ID != hook.ID {
			t.Fatalf("hook %d after the last resume point = %+v, want %s", i, got, hook.ID)
		}
		if !hook.CreatedAt.After(last) {
			t.Fatalf("hook %d stamped %v, not after %v", i, hook.CreatedAt, last)
		}
		last, since = hook.CreatedAt, hook.CreatedAt
	}
	if point := st.HarnessHookResumePoint(); !point.After(last) {
		t.Fatalf("resume point %v, not after the last hook %v", point, last)
	}
}

func TestListHarnessHooksFiltersAndReadsForward(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "hooks.db"))
	record := func(provider, event string) HarnessHookRecord {
		t.Helper()
		rec, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "agt_1", Provider: provider, Event: event, Payload: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatalf("record hook: %v", err)
		}
		return rec
	}
	first := record("claude-code", "SessionStart")
	second := record("claude-code", "PreToolUse")
	third := record("codex-cli", "PreToolUse")
	fourth := record("claude-code", "Stop")
	// The store stamps each record with the wall clock, and four written in a
	// row are only distinguishable if the clock advanced between them: Windows
	// ticks about every 15ms and stamps all four the same. Order among equal
	// timestamps is not a property this trail has, so give them times a second
	// apart and test the ordering the trail does promise.
	restamp(ctx, t, st, "harness_hook_logs", &first.CreatedAt, &second.CreatedAt, &third.CreatedAt, &fourth.CreatedAt)

	events := func(hooks []HarnessHookRecord) []string {
		out := make([]string, 0, len(hooks))
		for _, h := range hooks {
			out = append(out, h.Provider+"/"+h.Event)
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		filter HarnessHookFilter
		want   []string
	}{
		{name: "provider", filter: HarnessHookFilter{Provider: "codex-cli"}, want: []string{"codex-cli/PreToolUse"}},
		{name: "event", filter: HarnessHookFilter{Event: "PreToolUse"}, want: []string{"claude-code/PreToolUse", "codex-cli/PreToolUse"}},
		// The most recent N, still oldest first.
		{name: "latest two", filter: HarnessHookFilter{Limit: 2}, want: []string{"codex-cli/PreToolUse", "claude-code/Stop"}},
		// A follower reads forward from a bound: the earliest N at or after it.
		{name: "forward from the second", filter: HarnessHookFilter{Since: first.CreatedAt.Add(time.Nanosecond), Ascending: true, Limit: 2}, want: []string{"claude-code/PreToolUse", "codex-cli/PreToolUse"}},
		// Inclusive, and in a zone far from UTC: rows are recorded in UTC.
		{name: "since is inclusive in any zone", filter: HarnessHookFilter{Since: third.CreatedAt.In(time.FixedZone("UTC+14", 14*60*60)), Ascending: true}, want: []string{"codex-cli/PreToolUse", "claude-code/Stop"}},
		// Paging back: the latest N at or before a bound, inclusive.
		{name: "back from the third", filter: HarnessHookFilter{Until: third.CreatedAt.In(time.FixedZone("UTC+14", 14*60*60)), Limit: 2}, want: []string{"claude-code/PreToolUse", "codex-cli/PreToolUse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks, err := st.ListHarnessHooks(ctx, tc.filter)
			if err != nil {
				t.Fatalf("list hooks: %v", err)
			}
			if got := events(hooks); !slices.Equal(got, tc.want) {
				t.Fatalf("hooks = %v, want %v", got, tc.want)
			}
		})
	}
}

// Events recorded within one tick of the host's clock share a timestamp, and
// list in the order they were recorded all the same, whole or cut by a limit.
func TestListEventsOrdersSharedTimestampsAsRecorded(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "events.db"))
	var recorded []string
	for i := range 20 {
		message := fmt.Sprintf("event %d", i)
		if err := st.RecordExecEvent(ctx, "ex_1", testCaller, "exec.started", message, nil); err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, message)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.write.Model(&ExecEvent{}).Where("exec_id = ?", "ex_1").Update("created_at", at).Error; err != nil {
		t.Fatal(err)
	}
	newestFirst := slices.Clone(recorded)
	slices.Reverse(newestFirst)
	for _, tc := range []struct {
		name   string
		filter ExecEventFilter
		want   []string
	}{
		{"oldest first", ExecEventFilter{Ascending: true}, recorded},
		{"newest first", ExecEventFilter{}, newestFirst},
		{"the oldest five", ExecEventFilter{Since: at, Ascending: true, Limit: 5}, recorded[:5]},
		{"the newest five", ExecEventFilter{Until: at, Limit: 5}, newestFirst[:5]},
	} {
		events, err := st.ListEvents(ctx, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, event := range events {
			got = append(got, event.Message)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Events that share a timestamp list by rowid, and SQLite does not promise that
// a VACUUM keeps rowids. The SQLite driver in use keeps the rows in order,
// whether or not deleted rows left gaps, and numbers a later event after them.
// This test fails if a new version of the driver stops doing so.
func TestListEventsKeepsItsOrderAcrossAVacuum(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "events.db"))
	record := func(message string) {
		t.Helper()
		if err := st.RecordExecEvent(ctx, "ex_1", testCaller, "exec.started", message, nil); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() []string {
		t.Helper()
		// One timestamp for every event, so that rowid alone orders them.
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := st.write.Model(&ExecEvent{}).Where("exec_id = ?", "ex_1").Update("created_at", at).Error; err != nil {
			t.Fatal(err)
		}
		events, err := st.ListEvents(ctx, ExecEventFilter{Ascending: true, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		var messages []string
		for _, event := range events {
			messages = append(messages, event.Message)
		}
		return messages
	}
	var want []string
	for i := range 500 {
		message := fmt.Sprintf("event %d", i)
		record(message)
		if i%3 != 0 {
			want = append(want, message)
		}
	}
	if err := st.write.Exec("DELETE FROM exec_events WHERE (rowid - 1) % 3 = 0").Error; err != nil {
		t.Fatal(err)
	}
	if got := listed(); !slices.Equal(got, want) {
		t.Fatalf("before the VACUUM = %v, want %v", got, want)
	}
	if err := st.write.Exec("VACUUM").Error; err != nil {
		t.Fatal(err)
	}
	record("after")
	want = append(want, "after")
	if got := listed(); !slices.Equal(got, want) {
		t.Fatalf("after the VACUUM = %v, want %v", got, want)
	}
}

// Exec events across every exec, the way an audit read asks for them.
func TestListEventsAcrossExecsFiltersAndReadsForward(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "events.db"))
	for _, e := range []struct{ exec, typ string }{
		{"ex_1", "exec.created"}, {"ex_1", "exec.started"}, {"ex_2", "exec.created"}, {"ex_2", "exec.stopped"},
	} {
		if err := st.RecordExecEvent(ctx, e.exec, testCaller, e.typ, e.typ, nil); err != nil {
			t.Fatalf("record event: %v", err)
		}
	}
	restamp(ctx, t, st, "exec_events")
	names := func(events []Event) []string {
		out := make([]string, 0, len(events))
		for _, e := range events {
			out = append(out, e.TerminalID+"/"+e.Type)
		}
		return out
	}
	all, err := st.ListEvents(ctx, ExecEventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(all); !slices.Equal(got, []string{"ex_2/exec.stopped", "ex_2/exec.created", "ex_1/exec.started", "ex_1/exec.created"}) {
		t.Fatalf("every exec, newest first = %v", got)
	}
	created, err := st.ListEvents(ctx, ExecEventFilter{Type: "exec.created", Ascending: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(created); !slices.Equal(got, []string{"ex_1/exec.created", "ex_2/exec.created"}) {
		t.Fatalf("created, oldest first = %v", got)
	}
	forward, err := st.ListEvents(ctx, ExecEventFilter{Since: all[1].CreatedAt, Ascending: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(forward); !slices.Equal(got, []string{"ex_2/exec.created", "ex_2/exec.stopped"}) {
		t.Fatalf("forward from ex_2's create = %v", got)
	}
	back, err := st.ListEvents(ctx, ExecEventFilter{Until: all[1].CreatedAt, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(back); !slices.Equal(got, []string{"ex_2/exec.created", "ex_1/exec.started"}) {
		t.Fatalf("back from ex_2's create = %v", got)
	}
}

// A hook is recorded under the name its harness used and, when Claude Code has
// one for the same thing, under that too (ADR 0146). The harness's own name is
// never rewritten, and an event Claude Code has no word for gets no canonical
// name rather than a copy of its own.
func TestRecordHarnessHookResolvesTheCanonicalName(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "canonical.db"))
	for _, tc := range []struct {
		provider, event, wantCanonical string
	}{
		{"claude-code", "Stop", "Stop"},
		{"claude-code", "PreModelSwitch", "PreModelSwitch"},
		{"codex-cli", "Stop", "Stop"},
		{"codex-cli", "Interrupt", ""},
		{"a-third-party-harness", "Frobnicate", ""},
	} {
		rec, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "agt_1", Provider: tc.provider, Event: tc.event})
		if err != nil {
			t.Fatalf("record %s/%s: %v", tc.provider, tc.event, err)
		}
		if rec.Event != tc.event {
			t.Errorf("%s/%s event = %q, want it recorded unchanged", tc.provider, tc.event, rec.Event)
		}
		if rec.CanonicalEvent != tc.wantCanonical {
			t.Errorf("%s/%s canonical = %q, want %q", tc.provider, tc.event, rec.CanonicalEvent, tc.wantCanonical)
		}
		read, err := st.ListHarnessHooks(ctx, HarnessHookFilter{ID: rec.ID})
		if err != nil || len(read) != 1 {
			t.Fatalf("read back %s: %+v, %v", rec.ID, read, err)
		}
		if read[0].CanonicalEvent != tc.wantCanonical {
			t.Errorf("%s/%s stored canonical = %q, want %q", tc.provider, tc.event, read[0].CanonicalEvent, tc.wantCanonical)
		}
	}
}

// A wait and a filter each take either name (ADR 0146 §6), so a caller need
// not know which harness the terminal runs to name the event that ends a turn.
func TestHarnessHookQueriesMatchEitherName(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "eithername.db"))
	since := st.HarnessHookResumePoint()
	interrupt, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "exec_1", Provider: "codex-cli", Event: "Interrupt"})
	if err != nil {
		t.Fatalf("record interrupt: %v", err)
	}
	stop, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "exec_1", Provider: "codex-cli", Event: "Stop"})
	if err != nil {
		t.Fatalf("record stop: %v", err)
	}
	// Named canonically, and named as the harness emits it: the same hook.
	for _, name := range []string{"Stop"} {
		got, err := st.FirstHarnessHookSince(ctx, "exec_1", since, []string{name})
		if err != nil || got == nil || got.ID != stop.ID {
			t.Fatalf("wait for %s = %+v, %v; want %s", name, got, err, stop.ID)
		}
	}
	// An event with no canonical name is still waitable under its own.
	got, err := st.FirstHarnessHookSince(ctx, "exec_1", since, []string{"Interrupt"})
	if err != nil || got == nil || got.ID != interrupt.ID {
		t.Fatalf("wait for Interrupt = %+v, %v; want %s", got, err, interrupt.ID)
	}
	for _, tc := range []struct {
		name    string
		wantIDs []string
	}{
		{"Stop", []string{stop.ID}},
		{"Interrupt", []string{interrupt.ID}},
	} {
		hooks, err := st.ListHarnessHooks(ctx, HarnessHookFilter{Event: tc.name})
		if err != nil {
			t.Fatalf("list %s: %v", tc.name, err)
		}
		if len(hooks) != len(tc.wantIDs) || hooks[0].ID != tc.wantIDs[0] {
			t.Fatalf("list %s = %+v, want %v", tc.name, hooks, tc.wantIDs)
		}
	}
}

// Hooks recorded before the column existed are filled on the next open, so a
// query by canonical name finds them too (ADR 0146 §7). Nothing is rewritten:
// the harness's own name is left exactly as it was recorded.
func TestOpenBackfillsCanonicalHookEvents(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "backfill.db")
	st := openStore(ctx, t, path)
	mapped, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "agt_1", Provider: "codex-cli", Event: "Stop"})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	unmapped, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "agt_1", Provider: "codex-cli", Event: "Interrupt"})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	// Back to how a store looked before any of this existed: no canonical
	// names, and no stamp saying the mapping was ever applied.
	if err := st.write.WithContext(ctx).Model(&HarnessHookLog{}).
		Where("1 = 1").Update("canonical_event", "").Error; err != nil {
		t.Fatalf("clear canonical: %v", err)
	}
	if err := st.write.WithContext(ctx).
		Where("key = ?", canonicalHookEventsBackfilledKey).
		Delete(&AgentState{}).Error; err != nil {
		t.Fatalf("clear backfill stamp: %v", err)
	}
	cleared, err := st.ListHarnessHooks(ctx, HarnessHookFilter{TerminalID: "agt_1"})
	if err != nil {
		t.Fatalf("list cleared: %v", err)
	}
	for _, hook := range cleared {
		if hook.CanonicalEvent != "" {
			t.Fatalf("hook %s still canonical %q; the test never exercises the backfill", hook.ID, hook.CanonicalEvent)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened := openStore(ctx, t, path)
	hooks, err := reopened.ListHarnessHooks(ctx, HarnessHookFilter{TerminalID: "agt_1"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byID := map[string]HarnessHookRecord{}
	for _, hook := range hooks {
		byID[hook.ID] = hook
	}
	if got := byID[mapped.ID]; got.CanonicalEvent != "Stop" || got.Event != "Stop" {
		t.Errorf("mapped hook = %+v, want event and canonical both Stop", got)
	}
	if got := byID[unmapped.ID]; got.CanonicalEvent != "" || got.Event != "Interrupt" {
		t.Errorf("unmapped hook = %+v, want event Interrupt and no canonical name", got)
	}
	// And the backfill made it findable by its canonical name.
	found, err := reopened.ListHarnessHooks(ctx, HarnessHookFilter{Event: "Stop"})
	if err != nil || len(found) != 1 || found[0].ID != mapped.ID {
		t.Fatalf("list Stop after backfill = %+v, %v; want %s", found, err, mapped.ID)
	}
}

// A blank event name matches nothing. It used to be harmless — `event` is
// always populated, so `event IN (”)` found nothing — but a canonical name is
// empty for every event Claude Code has no word for, so an unfiltered blank
// would end a wait on the next Interrupt. The API sets no minLength on a
// wait's names and pflag reads `--hook Stop,` as two, so this arrives from a
// typo rather than from malice.
func TestFirstHarnessHookSinceIgnoresBlankEventNames(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "blank.db"))
	since := st.HarnessHookResumePoint()
	if _, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "exec_1", Provider: "codex-cli", Event: "Interrupt"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	for _, events := range [][]string{{""}, {"  "}, {"", "  "}} {
		got, err := st.FirstHarnessHookSince(ctx, "exec_1", since, events)
		if err != nil {
			t.Fatalf("wait for %q: %v", events, err)
		}
		if got != nil {
			t.Errorf("wait for %q found %s/%s; a blank name must match nothing", events, got.Provider, got.Event)
		}
	}
	// A blank beside a real name leaves the real one working.
	stop, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "exec_1", Provider: "codex-cli", Event: "Stop"})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	got, err := st.FirstHarnessHookSince(ctx, "exec_1", since, []string{"Stop", ""})
	if err != nil || got == nil || got.ID != stop.ID {
		t.Fatalf("wait for [Stop, \"\"] = %+v, %v; want %s", got, err, stop.ID)
	}
}

// An event filter is ANDed with the filters beside it, never ORed across them.
// The clause holds two columns joined by OR, and GORM only parenthesizes such
// an expression when it is combined with another — so a filter that reached
// the query unwrapped would return every terminal's and every provider's hooks
// of that name.
func TestListHarnessHooksEventFilterDoesNotEscapeItsOtherFilters(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "scoped.db"))
	record := func(terminalID, provider, event string) HarnessHookRecord {
		t.Helper()
		rec, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: terminalID, Provider: provider, Event: event})
		if err != nil {
			t.Fatalf("record: %v", err)
		}
		return rec
	}
	mine := record("exec_1", "codex-cli", "Stop")
	record("exec_2", "codex-cli", "Stop")
	record("exec_1", "claude-code", "Stop")

	for _, tc := range []struct {
		name   string
		filter HarnessHookFilter
		wantID string
	}{
		{"provider narrows it", HarnessHookFilter{Event: "Stop", Provider: "codex-cli", TerminalID: "exec_1"}, mine.ID},
		{"terminal narrows it", HarnessHookFilter{Event: "Stop", TerminalID: "exec_1", Provider: "codex-cli"}, mine.ID},
	} {
		hooks, err := st.ListHarnessHooks(ctx, tc.filter)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(hooks) != 1 || hooks[0].ID != tc.wantID {
			t.Errorf("%s: got %d hooks %+v, want only %s", tc.name, len(hooks), hooks, tc.wantID)
		}
	}
}

// The backfill is stamped with the mapping's fingerprint, so an unchanged
// table is not re-scanned on every agent start — the rows it would scan are
// the ones with no canonical name, and those are never removed.
func TestBackfillIsSkippedWhenTheMappingHasNotChanged(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stamp.db")
	st := openStore(ctx, t, path)
	if _, err := st.RecordHarnessHook(ctx, HarnessHookRecord{TerminalID: "agt_1", Provider: "codex-cli", Event: "Stop"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	var stamp AgentState
	if err := st.write.WithContext(ctx).Where("key = ?", canonicalHookEventsBackfilledKey).Take(&stamp).Error; err != nil {
		t.Fatalf("read stamp: %v", err)
	}
	if stamp.Value != harness.CanonicalHookEventsVersion() {
		t.Fatalf("stamp = %q, want the mapping's fingerprint %q", stamp.Value, harness.CanonicalHookEventsVersion())
	}
	// Clearing a row's canonical name without clearing the stamp leaves it
	// alone: the store has already applied this table, and says so.
	if err := st.write.WithContext(ctx).Model(&HarnessHookLog{}).
		Where("1 = 1").Update("canonical_event", "").Error; err != nil {
		t.Fatalf("clear canonical: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened := openStore(ctx, t, path)
	hooks, err := reopened.ListHarnessHooks(ctx, HarnessHookFilter{TerminalID: "agt_1"})
	if err != nil || len(hooks) != 1 {
		t.Fatalf("list = %+v, %v", hooks, err)
	}
	if hooks[0].CanonicalEvent != "" {
		t.Errorf("canonical = %q; an unchanged mapping must not re-scan", hooks[0].CanonicalEvent)
	}
}

// A run observed before the runtime column existed ran on the shim, the only
// runtime there was: the column is added with that default, and a rex run's
// runtime and block are kept (ADR 26-12-08-817 §12).
func TestExecRuntimeColumnReadsOldRowsAsShim(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runtime.db")
	st := openStore(ctx, t, path)
	for _, exec := range []execs.Exec{
		{ID: "ex_old", Unit: "discobox-exec-ex_old", Status: execs.StatusRunning, Command: []string{"bash"}},
		{ID: "ex_rex", Unit: "discobox-exec-ex_rex", Runtime: execs.RuntimeRex, BlockID: "block:1", Status: execs.StatusRunning, Command: []string{"bash"}},
	} {
		if err := st.SaveExecRecord(ctx, exec); err != nil {
			t.Fatal(err)
		}
		if err := st.ObserveExec(ctx, exec); err != nil {
			t.Fatal(err)
		}
	}
	// ex_old's row as it was written before the columns existed.
	if err := st.write.WithContext(ctx).Exec("ALTER TABLE exec_states DROP COLUMN runtime").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.write.WithContext(ctx).Exec("ALTER TABLE exec_states DROP COLUMN block_id").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(ctx, t, path)
	rex := execs.Exec{ID: "ex_rex", Unit: "discobox-exec-ex_rex", Runtime: execs.RuntimeRex, BlockID: "block:1", Status: execs.StatusRunning}
	if err := reopened.ObserveExec(ctx, rex); err != nil {
		t.Fatal(err)
	}
	records, err := reopened.LoadExecRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]execs.Exec{}
	for _, record := range records {
		byID[record.ID] = record
	}
	if got := byID["ex_old"]; got.Runtime != execs.RuntimeShim || got.BlockID != "" {
		t.Errorf("old row: runtime %q, block %q", got.Runtime, got.BlockID)
	}
	if got := byID["ex_rex"]; got.Runtime != execs.RuntimeRex || got.BlockID != "block:1" {
		t.Errorf("rex row: runtime %q, block %q", got.Runtime, got.BlockID)
	}
}

// The exec signal is closed by a change to an exec's recorded state, and not
// by an observation that finds it as it was: every read of the execs
// observes each one again, and a watch woken by its own read would read
// again for ever.
func TestExecSignalOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	signaled := func(what string, write func() error) bool {
		t.Helper()
		signal := st.ExecSignal()
		if err := write(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		select {
		case <-signal:
			return true
		default:
			return false
		}
	}
	// Times with nanoseconds, as a clock gives them, so an observation read
	// back from the table is compared at the precision it was written.
	created := time.Date(2026, 12, 15, 9, 0, 0, 123456789, time.UTC)
	started := created.Add(1500 * time.Millisecond)
	exec := execs.Exec{ID: "exec_1", Status: execs.StatusRunning, Unit: "discobox-exec-exec_1", PID: 42, CreatedAt: created, StartedAt: &started}

	if !signaled("first observation", func() error { return st.ObserveExec(ctx, exec) }) {
		t.Fatal("the first observation of an exec did not signal")
	}
	if signaled("same observation", func() error { return st.ObserveExec(ctx, exec) }) {
		t.Fatal("observing an exec as it was signaled")
	}
	exec.Title = "vim"
	if signaled("title only", func() error { return st.ObserveExec(ctx, exec) }) {
		t.Fatal("a title, which the store does not keep, signaled")
	}
	exited, code := started.Add(time.Minute), int64(0)
	exec.Status, exec.ExitedAt, exec.ExitCode = execs.StatusExited, &exited, &code
	if !signaled("exit", func() error { return st.ObserveExec(ctx, exec) }) {
		t.Fatal("an exec's exit did not signal")
	}
	if !signaled("event", func() error {
		return st.RecordExecEvent(ctx, exec.ID, testCaller, "exec.stop.requested", "stop requested", nil)
	}) {
		t.Fatal("an event in an exec's trail did not signal")
	}
	if !signaled("delete", func() error { return st.DeleteExecRecord(ctx, exec.ID) }) {
		t.Fatal("deleting an exec's record did not signal")
	}
}

// An exec observed as it already is commits nothing. Every listing observes
// every exec in the box's history, settled ones included, so a write per
// unchanged observation is a write per exec per listing.
func TestObserveUnchangedExecDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	created := time.Date(2026, 12, 15, 9, 0, 0, 123456789, time.UTC)
	exited, code := created.Add(time.Minute), int64(0)
	exec := execs.Exec{ID: "exec_1", Status: execs.StatusExited, Unit: "discobox-exec-exec_1", CreatedAt: created, ExitedAt: &exited, ExitCode: &code}
	if err := st.ObserveExec(ctx, exec); err != nil {
		t.Fatalf("first observation: %v", err)
	}
	// data_version, read on one pinned connection, moves when any other
	// connection commits to the database.
	sqlDB, err := st.read.DB()
	if err != nil {
		t.Fatalf("read pool: %v", err)
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("pin connection: %v", err)
	}
	defer conn.Close()
	dataVersion := func() int64 {
		t.Helper()
		var v int64
		if err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v); err != nil {
			t.Fatalf("data_version: %v", err)
		}
		return v
	}
	before := dataVersion()
	for range 3 {
		if err := st.ObserveExec(ctx, exec); err != nil {
			t.Fatalf("observe again: %v", err)
		}
	}
	if after := dataVersion(); after != before {
		t.Fatalf("observing an unchanged exec committed a write: data_version %d -> %d", before, after)
	}
}

// That an exec ran is kept across the observations of later runs, which have no
// start of their own, and across a restart of the agent.
func TestObservedExecKeepsThatItRan(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "agent.db")
	st := openStore(ctx, t, dsn)
	started := time.Now().UTC()
	run := execs.Exec{ID: "ex_ran", Unit: "u", Status: execs.StatusExited, StartedAt: &started, CreatedAt: started}
	if err := st.SaveExecRecord(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := st.ObserveExec(ctx, run); err != nil {
		t.Fatal(err)
	}

	relaunch := run
	relaunch.Unit, relaunch.Status, relaunch.StartedAt = "u-g2", execs.StatusFailed, nil
	if err := st.ObserveExec(ctx, relaunch); err != nil {
		t.Fatal(err)
	}

	reopened := openStore(ctx, t, dsn)
	got, ok, err := reopened.LoadExecRecord(ctx, run.ID)
	if err != nil || !ok || !got.HasRun() || got.StartedAt != nil {
		t.Fatalf("record = %+v, %t, %v; want a failed run of an exec that had run", got, ok, err)
	}
}

// What is past the retention goes whichever exec it is of, in as many batches
// as it takes, and what is not stays.
func TestDeleteBeforeGoesByAge(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	cutoff := time.Now().UTC().Add(-execs.HistoryRetention)
	var events []ExecEvent
	var chunks []ExecLogChunk
	add := func(name string, at time.Time) {
		events = append(events, ExecEvent{ID: name, ExecID: "exec_kept", Type: "exec.attach.opened", CreatedAt: at})
		chunks = append(chunks, ExecLogChunk{ID: name, ExecID: "exec_kept", BucketStart: at, Codec: "zstd"})
	}
	for i := range 2*pruneBatch + 1 {
		add(fmt.Sprintf("old_%d", i), cutoff.Add(-time.Duration(i+1)*time.Second))
	}
	add("recent", cutoff.Add(time.Minute))
	if err := st.write.CreateInBatches(&events, 100).Error; err != nil {
		t.Fatalf("create events: %v", err)
	}
	if err := st.write.CreateInBatches(&chunks, 100).Error; err != nil {
		t.Fatalf("create chunks: %v", err)
	}
	if err := st.DeleteExecEventsBefore(ctx, cutoff); err != nil {
		t.Fatalf("delete events: %v", err)
	}
	if err := st.DeleteExecLogsBefore(ctx, cutoff); err != nil {
		t.Fatalf("delete chunks: %v", err)
	}
	for _, model := range []any{&ExecEvent{}, &ExecLogChunk{}} {
		var ids []string
		if err := st.read.Model(model).Pluck("id", &ids).Error; err != nil {
			t.Fatalf("list %T: %v", model, err)
		}
		if len(ids) != 1 || ids[0] != "recent" {
			t.Errorf("%T: %d rows left, want only the recent one", model, len(ids))
		}
	}
}

// A settled exec appends no more transcript, so the prune an append makes
// never reaches it: the manager's prune takes its record, state, events and
// transcript, and they stay gone when the store opens again.
func TestSettledExecPastRetentionIsPruned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "harness.db")
	st := openStore(ctx, t, path)
	now := time.Now().UTC()
	created := now.Add(-execs.HistoryRetention - 2*time.Hour)
	exited, code := created.Add(time.Hour), int64(0)
	old := execs.Exec{ID: "exec_old", Command: []string{"true"}, Status: execs.StatusExited, CreatedAt: created, ExitedAt: &exited, ExitCode: &code}
	if err := st.SaveExecRecord(ctx, old); err != nil {
		t.Fatalf("save record: %v", err)
	}
	if err := st.ObserveExec(ctx, old); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if err := st.write.Model(&ExecEvent{}).Where("exec_id = ?", old.ID).Update("created_at", exited).Error; err != nil {
		t.Fatalf("age events: %v", err)
	}
	if err := st.AppendExecLogChunk(ctx, old.ID, now, "zstd", []byte{1}, 1); err != nil {
		t.Fatalf("append old chunk: %v", err)
	}
	// Aged after the append, which would otherwise prune its own chunk.
	if err := st.write.Model(&ExecLogChunk{}).Where("exec_id = ?", old.ID).Update("bucket_start", created).Error; err != nil {
		t.Fatalf("age chunk: %v", err)
	}
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{WorkingRoot: t.TempDir(), RuntimeDir: t.TempDir(), Audit: st, Logs: st})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	pruned, err := manager.Prune(ctx, now.Add(-execs.HistoryRetention), func(execs.Exec) bool { return false })
	if err != nil || pruned != 1 {
		t.Fatalf("prune = %d, %v, want 1 exec", pruned, err)
	}
	if records, err := st.LoadExecRecords(ctx); err != nil || len(records) != 0 {
		t.Fatalf("records in memory = %v, %v, want none", records, err)
	}
	st = openStore(ctx, t, path)
	for _, model := range []any{&ExecRecord{}, &ExecState{}, &ExecEvent{}, &ExecLogChunk{}} {
		var rows int64
		if err := st.read.Model(model).Where("exec_id = ?", old.ID).Count(&rows).Error; err != nil {
			t.Fatalf("count %T: %v", model, err)
		}
		if rows != 0 {
			t.Errorf("%T: %d rows of an exec settled past the retention, want 0", model, rows)
		}
	}
}

// An earlier agent recorded some runs as ended without saying when. One that
// started long ago is aged by when it was last observed, not by its start.
func TestUndatedEndIsAgedByItsObservation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "harness.db")
	st := openStore(ctx, t, path)
	now := time.Now().UTC()
	cutoff := now.Add(-execs.HistoryRetention)
	started := cutoff.Add(-7 * 24 * time.Hour)
	for id, observed := range map[string]time.Time{"exec_yesterday": now.Add(-24 * time.Hour), "exec_old": cutoff.Add(-time.Hour)} {
		exec := execs.Exec{ID: id, Command: []string{"true"}, Status: execs.StatusLost, CreatedAt: started, StartedAt: &started}
		if err := st.SaveExecRecord(ctx, exec); err != nil {
			t.Fatalf("save record: %v", err)
		}
		if err := st.ObserveExec(ctx, exec); err != nil {
			t.Fatalf("observe: %v", err)
		}
		if err := st.write.Model(&ExecState{}).Where("exec_id = ?", id).Update("observed_at", observed).Error; err != nil {
			t.Fatalf("age the observation: %v", err)
		}
	}
	// The next agent reads what the earlier one left.
	st = openStore(ctx, t, path)
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{WorkingRoot: t.TempDir(), RuntimeDir: t.TempDir(), Audit: st, Logs: st})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if pruned, err := manager.Prune(ctx, cutoff, func(execs.Exec) bool { return false }); err != nil || pruned != 1 {
		t.Fatalf("prune = %d, %v, want 1 exec", pruned, err)
	}
	records, err := st.LoadExecRecords(ctx)
	if err != nil || len(records) != 1 || records[0].ID != "exec_yesterday" {
		t.Fatalf("records = %+v, %v, want the one last observed yesterday", records, err)
	}
	// Reading it by ID records its end, and not as an exit that happened now.
	yesterday := now.Add(-24 * time.Hour)
	if exec, ok := manager.Get(ctx, "exec_yesterday"); !ok || exec.ExitedAt == nil || !exec.ExitedAt.Equal(yesterday) {
		t.Fatalf("get = %+v, %v, want it ended at %v", exec, ok, yesterday)
	}
	var state ExecState
	if err := st.read.First(&state, "exec_id = ?", "exec_yesterday").Error; err != nil || state.ExitedAt == nil || !state.ExitedAt.Equal(yesterday) {
		t.Fatalf("recorded state = %+v, %v, want it ended at %v", state, err, yesterday)
	}
	exits, err := st.ListEvents(ctx, ExecEventFilter{ExecID: "exec_yesterday", Type: "exec.exited"})
	if err != nil || len(exits) != 0 {
		t.Fatalf("exit events = %+v, %v, want none", exits, err)
	}
}

// The search for old chunks reads an index alone. Without that, each prune
// reads the table, whose rows hold the transcripts themselves.
func TestOldChunksAreFoundFromAnIndex(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	var plan []struct{ Detail string }
	if err := st.read.Raw("EXPLAIN QUERY PLAN SELECT rowid FROM exec_log_chunks WHERE bucket_start < ? LIMIT 500", time.Now().UTC()).Scan(&plan).Error; err != nil {
		t.Fatalf("explain: %v", err)
	}
	if len(plan) != 1 || !strings.Contains(plan[0].Detail, "COVERING INDEX idx_exec_log_chunks_exec_bucket") {
		t.Fatalf("plan = %+v, want a covering index", plan)
	}
}
