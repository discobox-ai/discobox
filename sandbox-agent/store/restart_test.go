package store

import (
	"context"
	"path/filepath"
	"reflect"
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
		if event.Type == "exec.restart.registered" || event.Type == "exec.restart.removed" {
			types = append(types, event.Type)
		}
	}
	// Events with equal timestamps are ordered by ID.
	slices.Sort(types)
	return types
}

func loadRestart(ctx context.Context, t *testing.T, st *Store, execID string) *execs.RestartCommand {
	t.Helper()
	records, err := st.LoadExecRecords(ctx)
	if err != nil {
		t.Fatalf("load records: %v", err)
	}
	for _, record := range records {
		if record.ID == execID {
			return record.Restart
		}
	}
	t.Fatalf("exec %s has no record", execID)
	return nil
}

// A resume record is the exec's: it replaces the last, a repeat records
// nothing, a removal removes it, and it outlives the store being closed and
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
		t.Fatalf("resume record before any report = %+v, want none", got)
	}
	first := &execs.RestartCommand{Argv: []string{"discobox-harness-run", "--resume-session", "one"}, Cwd: "/workspace", UID: 1000, Scope: "claude-code"}
	second := first.Clone()
	second.Argv[2] = "two"
	for _, restart := range []*execs.RestartCommand{first, first, second} {
		if err := st.SetExecRestartCommand(ctx, "ex_1", restart, "registered"); err != nil {
			t.Fatalf("set resume record: %v", err)
		}
	}
	if got := loadRestart(ctx, t, st, "ex_1"); !reflect.DeepEqual(got, second) {
		t.Fatalf("resume record = %+v, want the newest %+v", got, second)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	st = openStore(ctx, t, dbPath)
	if got := loadRestart(ctx, t, st, "ex_1"); !reflect.DeepEqual(got, second) {
		t.Fatalf("resume record after reopen = %+v, want %+v", got, second)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", nil, "resumed"); err != nil {
		t.Fatalf("remove resume record: %v", err)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", nil, "owner exited"); err != nil {
		t.Fatalf("remove resume record again: %v", err)
	}
	if got := loadRestart(ctx, t, st, "ex_1"); got != nil {
		t.Fatalf("resume record after removal = %+v, want none", got)
	}
	want := []string{"exec.restart.registered", "exec.restart.registered", "exec.restart.removed"}
	if got := restartEvents(ctx, t, st, "ex_1"); !slices.Equal(got, want) {
		t.Fatalf("restart events = %q, want %q", got, want)
	}
}

// Deleting an exec deletes its resume record, so an exec created later under
// the same id does not inherit it.
func TestDeleteExecRecordDeletesRestartCommand(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "agent.db"))
	exec := execs.Exec{ID: "ex_1", Command: []string{"/bin/bash", "-l"}, CreatedAt: time.Now().UTC()}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record: %v", err)
	}
	if err := st.SetExecRestartCommand(ctx, "ex_1", &execs.RestartCommand{Argv: []string{"claude", "--resume", "x"}, UID: 1000}, "registered"); err != nil {
		t.Fatalf("set resume record: %v", err)
	}
	if err := st.DeleteExecRecord(ctx, "ex_1"); err != nil {
		t.Fatalf("delete record: %v", err)
	}
	if err := st.SaveExecRecord(ctx, exec); err != nil {
		t.Fatalf("save record again: %v", err)
	}
	if got := loadRestart(ctx, t, st, "ex_1"); got != nil {
		t.Fatalf("recreated exec's resume record = %+v, want none", got)
	}
}
