package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/x/gormdb"
)

// TestSQLitePlannerPicksSelectiveIndexAfterRestart opens a populated SQLite
// database the way a restarted server does (New, Migrate, KeepPlannerStats)
// and checks the planner has the statistics to prefer the selective index:
// the lookup index narrows almost everything, while the group index narrows
// nothing.
func TestSQLitePlannerPicksSelectiveIndexAfterRestart(t *testing.T) {
	ctx := context.Background()
	cfg := Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
	}

	db, err := New(cfg)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	seedPlannerRows(t, db.Write)
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	db, err = New(cfg)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate reopened database: %v", err)
	}
	db.KeepPlannerStats(ctx)

	if got := plannerRowsPlan(t, db.Read); !strings.Contains(got, "planner_rows_lookup") {
		t.Fatalf("query plan = %q, want it to use planner_rows_lookup", got)
	}
}
