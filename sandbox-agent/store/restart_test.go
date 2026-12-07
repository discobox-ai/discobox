package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

func restartEvents(ctx context.Context, t *testing.T, st *Store, execID string) []string {
	t.Helper()
	events, err := st.ListEvents(ctx, ExecEventFilter{ExecID: execID, Limit: 100})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var types []string
	for _, event := range events {
		if event.Type == "exec.restart.registered" || event.Type == "exec.restart.cleared" {
			types = append(types, event.Type)
		}
	}
	// Events with equal timestamps are ordered by ID.
	slices.Sort(types)
	return types
}

func loadRestart(ctx context.Context, t *testing.T, st *Store, execID string) []string {
	t.Helper()
	records, err := st.LoadExecRecords(ctx)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	for _, record := range records {
		if record.ID == execID {
			return record.RestartCommand
		}
	}
	t.Fatalf("exec %s has no record", execID)
	return nil
}

// A registration is the exec's: it replaces the last, a repeat records
// nothing, a clear removes it, and it outlives the store being closed and
// opened again, which is what an agent or box restart does to it.
func TestExecRestartCommandIsKeptAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	exec := execs.Exec{ID: "ex_1", Command: []string{"/bin/bash", "-l"}, CreatedAt: time.Now().UTC(), Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record: %v", err)
	}
	if got := loadRestart(ctx, t, st, "ex_1"); got != nil {
		t.Fatalf("restart command before any registration = %q, want none", got)
	}
	first := []string{"discobox-harness-run", "--resume-session", "one"}
	second := []string{"discobox-harness-run", "--resume-session", "two"}
	for _, command := range [][]string{first, first, second} {
		if err := st.SetExecRestartCommand(ctx, "ex_1", "claude-code", command); err != nil {
			t.Fatalf("set restart command: %v", err)
		}
	}
	if got := loadRestart(ctx, t, st, "ex_1"); !slices.Equal(got, second) {
		t.Fatalf("restart command = %q, want the newest %q", got, second)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	st = openStore(ctx, t, dbPath)
	if got := loadRestart(ctx, t, st, "ex_1"); !slices.Equal(got, second) {
		t.Fatalf("restart command after reopen = %q, want %q", got, second)
	}
	records, err := st.LoadExecRecords(ctx)
	if err != nil || len(records) != 1 || records[0].RestartCommandScope != "claude-code" {
		t.Fatalf("records = %+v, %v; want the registration's scope kept", records, err)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", "claude-code", nil); err != nil {
		t.Fatalf("clear restart command: %v", err)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", "claude-code", nil); err != nil {
		t.Fatalf("clear restart command again: %v", err)
	}
	if got := loadRestart(ctx, t, st, "ex_1"); got != nil {
		t.Fatalf("restart command after clear = %q, want none", got)
	}
	want := []string{"exec.restart.cleared", "exec.restart.registered", "exec.restart.registered"}
	if got := restartEvents(ctx, t, st, "ex_1"); !slices.Equal(got, want) {
		t.Fatalf("restart events = %q, want %q", got, want)
	}
}

// Deleting an exec deletes its registration, so an exec created later under
// the same id does not inherit it.
func TestDeleteExecRecordDeletesRestartCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "agent.db"))
	exec := execs.Exec{ID: "ex_1", Command: []string{"/bin/bash", "-l"}, CreatedAt: time.Now().UTC()}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record: %v", err)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", "claude-code", []string{"claude", "--resume", "x"}); err != nil {
		t.Fatalf("set restart command: %v", err)
	}
	if err := st.DeleteExecRecord(ctx, "ex_1"); err != nil {
		t.Fatalf("delete record: %v", err)
	}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record again: %v", err)
	}
	if got := loadRestart(ctx, t, st, "ex_1"); got != nil {
		t.Fatalf("recreated exec's restart command = %q, want none", got)
	}
}
