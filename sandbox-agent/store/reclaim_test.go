package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Deleting an exec's transcript gives the file back its pages, in the
// background, on the agent's store and on no other opener's (ADR 26-12-21-349
// §§2, 4).
func TestDeletingATranscriptShrinksTheFileForItsOwner(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sandbox-agent.db")
	agent := openStore(ctx, t, path)
	agent.KeepReclaimed(ctx)
	shim := openStore(ctx, t, path)

	fillTranscript(t, shim, "exec_1")
	if err := shim.DeleteExecLog(ctx, "exec_1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if free := storePragma(t, agent, "freelist_count"); free == 0 {
		t.Fatal("a store that does not own the file gave its pages back")
	}

	fillTranscript(t, agent, "exec_2")
	if err := agent.write.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)
	if err := agent.DeleteExecLog(ctx, "exec_2"); err != nil {
		t.Fatal(err)
	}
	// The free list empties first, and the file is shorter once a checkpoint
	// has run, with the store still open.
	deadline := time.Now().Add(10 * time.Second)
	for storePragma(t, agent, "freelist_count") != 0 || fileSize(t, path) > before/2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d pages still free after a delete, in a file of %d bytes that had %d",
				storePragma(t, agent, "freelist_count"), fileSize(t, path), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The hourly prune's deletes of old transcript chunks give the file back its
// pages too, without an exec being deleted.
func TestPruningOldChunksShrinksTheFile(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sandbox-agent.db")
	agent := openStore(ctx, t, path)
	agent.KeepReclaimed(ctx)

	// An append trims its own exec's old chunks, so they are aged after.
	fillTranscript(t, agent, "exec_kept")
	old := time.Now().UTC().Add(-30 * 24 * time.Hour)
	if err := agent.write.Exec("UPDATE exec_log_chunks SET bucket_start = ?", old).Error; err != nil {
		t.Fatal(err)
	}
	if err := agent.write.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)
	if err := agent.DeleteExecLogsBefore(ctx, old.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for storePragma(t, agent, "freelist_count") != 0 || fileSize(t, path) > before/2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d pages still free after a prune, in a file of %d bytes that had %d",
				storePragma(t, agent, "freelist_count"), fileSize(t, path), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A store from before is converted as the agent starts, not as it is opened.
func TestTheAgentConvertsAStoreFromBefore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sandbox-agent.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), "PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	st := openStore(ctx, t, path)
	fillTranscript(t, st, "exec_1")
	fillTranscript(t, st, "exec_2")
	if err := st.DeleteExecLog(ctx, "exec_1"); err != nil {
		t.Fatal(err)
	}
	if mode := storePragma(t, st, "auto_vacuum"); mode != 0 {
		t.Fatalf("auto_vacuum = %d after Open, want 0", mode)
	}
	st.KeepReclaimed(ctx)
	if mode := storePragma(t, st, "auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum = %d once the agent started, want 2 (INCREMENTAL)", mode)
	}
	if free := storePragma(t, st, "freelist_count"); free != 0 {
		t.Fatalf("%d pages free once the agent started, want none", free)
	}
	if chunks, err := st.ListExecLogChunks(ctx, "exec_2"); err != nil || len(chunks) != 50 {
		t.Fatalf("%d chunks of the exec kept, %v; want 50", len(chunks), err)
	}
}

func fillTranscript(t *testing.T, st *Store, execID string) {
	t.Helper()
	at := time.Now().UTC()
	for i := range 50 {
		if err := st.AppendExecLogChunk(t.Context(), execID, at.Add(time.Duration(i)*time.Second), "zstd", make([]byte, 16<<10), 16<<10); err != nil {
			t.Fatal(err)
		}
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func storePragma(t *testing.T, st *Store, name string) int64 {
	t.Helper()
	var value int64
	if err := st.write.Raw("PRAGMA " + name).Scan(&value).Error; err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}
