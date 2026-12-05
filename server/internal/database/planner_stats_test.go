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
// one group and many items, so the item index is more selective.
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
	createPlannerFixture(t, db.Write)
	seedPlannerFixture(t, db.Write, 1, 600)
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

	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, selectivePlannerIndex) {
		t.Fatalf("query plan = %q, want it to use %s", got, selectivePlannerIndex)
	}
}
