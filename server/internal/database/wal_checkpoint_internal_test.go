package database

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/x/gormdb"
)

// TestWALCheckpointCopiesWhatCommitsLeft checks a timed checkpoint copies
// into the database file what commits below SQLite's automatic threshold
// left in the WAL, logs what it copied, and leaves the automatic checkpoint
// on as the bound on a burst.
func TestWALCheckpointCopiesWhatCommitsLeft(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "discobox.db")
	pools, err := gormdb.Open(gormdb.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + path})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	wal := newWALCheckpoints(pools)
	if wal == nil {
		t.Fatal("no checkpointer for a SQLite file")
	}
	logged := &logLines{}
	wal.logf, wal.slow = logged.logf, 0
	if err := pools.Write.Exec("CREATE TABLE filler (body BLOB)").Error; err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := wal.checkpoint(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	before := fileSize(t, path)

	// About 200 pages of 4 KiB, well under the automatic threshold.
	if err := pools.Write.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 200)
		INSERT INTO filler (body) SELECT randomblob(4000) FROM n`).Error; err != nil {
		t.Fatalf("fill: %v", err)
	}
	if after := fileSize(t, path); after != before {
		t.Fatalf("database file went from %d to %d bytes at the commit, want it left in the WAL", before, after)
	}
	if err := wal.checkpoint(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if after := fileSize(t, path); after < before+200*4000 {
		t.Fatalf("database file is %d bytes after the checkpoint, want the filler copied in", after)
	}
	lines := logged.all()
	if len(lines) != 2 || !strings.Contains(lines[1], "WAL checkpoint took") || strings.Contains(lines[1], "copied 0 of") {
		t.Fatalf("logged %q, want each checkpoint, the second copying frames", lines)
	}

	var pages int
	if err := pools.Write.Raw("PRAGMA wal_autocheckpoint").Scan(&pages).Error; err != nil || pages != 1000 {
		t.Fatalf("wal_autocheckpoint = %d (%v), want SQLite's 1000 left on", pages, err)
	}
}

// TestWALCheckpointsOnlySQLiteFiles checks an in-memory database, whose one
// connection is its read pool too, has nothing to checkpoint.
func TestWALCheckpointsOnlySQLiteFiles(t *testing.T) {
	pools, err := gormdb.Open(gormdb.Config{Driver: gormdb.DriverSQLite, DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	if newWALCheckpoints(pools) != nil {
		t.Fatal("a checkpointer for an in-memory database")
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}
