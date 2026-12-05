package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// seedPlannerStatsFixture creates competing indexes with equal query terms.
// The planner initially chooses the last-created index. ANALYZE tells it
// that sandbox_id is much more selective than project_id.
func seedPlannerStatsFixture(t *testing.T, write *gorm.DB) {
	t.Helper()
	for _, statement := range []string{
		`CREATE TABLE planner_stats_fixture (project_id TEXT, sandbox_id TEXT, payload TEXT)`,
		`CREATE INDEX planner_stats_by_sandbox ON planner_stats_fixture (sandbox_id)`,
		`CREATE INDEX planner_stats_by_project ON planner_stats_fixture (project_id)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1200)
			INSERT INTO planner_stats_fixture (project_id, sandbox_id, payload)
			SELECT 'prj-1', 'sbx-' || (i % 600), 'payload' FROM n`,
	} {
		if err := write.Exec(statement).Error; err != nil {
			t.Fatalf("seed planner statistics fixture: %v", err)
		}
	}
}

func plannerStatsFixturePlan(t *testing.T, handle *gorm.DB) string {
	t.Helper()
	var plan []struct{ Detail string }
	if err := handle.Raw(`EXPLAIN QUERY PLAN SELECT * FROM planner_stats_fixture
		WHERE project_id = ? AND sandbox_id = ?`, "prj-1", "sbx-7").Scan(&plan).Error; err != nil {
		t.Fatalf("explain: %v", err)
	}
	var details []string
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	return strings.Join(details, "; ")
}

// TestPlannerStatsRefreshReachesReads checks the hourly analysis on a fresh
// install: the first analysis, after Migrate, finds every table empty; once
// a table has grown, the next one analyzes it, though only the read pool has
// queried it, and a read connection that was open before plans with the new
// statistics.
func TestPlannerStatsRefreshReachesReads(t *testing.T) {
	ctx := context.Background()
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	db.KeepPlannerStats(ctx)
	seedPlannerStatsFixture(t, db.Write)
	// A read connection open before the analysis, as a running server has.
	if got := plannerStatsFixturePlan(t, db.Read); strings.Contains(got, "planner_stats_by_sandbox") {
		t.Fatalf("query plan before the analysis = %q; the test no longer shows the statistics are stale", got)
	}

	if err := newPlannerStats(db.pools).analyze(ctx); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if got := plannerStatsFixturePlan(t, db.Read); !strings.Contains(got, "planner_stats_by_sandbox") {
		t.Fatalf("read query plan after the analysis = %q, want it to use planner_stats_by_sandbox", got)
	}
}

// TestPlannerStatsKeepsInMemoryDatabase checks an analysis of an in-memory
// database, whose read and write pools are its one connection: renewing the
// read pool's connections there would close the database itself.
func TestPlannerStatsKeepsInMemoryDatabase(t *testing.T) {
	ctx := context.Background()
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	seedPlannerStatsFixture(t, db.Write)
	db.KeepPlannerStats(ctx)
	var count int64
	if err := db.Read.Raw("SELECT COUNT(*) FROM planner_stats_fixture").Scan(&count).Error; err != nil || count != 1200 {
		t.Fatalf("fixture rows after the analysis = %d (%v), want the 1200 written", count, err)
	}
	if got := plannerStatsFixturePlan(t, db.Read); !strings.Contains(got, "planner_stats_by_sandbox") {
		t.Fatalf("query plan after the analysis = %q, want it to use planner_stats_by_sandbox", got)
	}
}

// TestPlannerStatsSQLiteOnly checks which databases this package keeps
// statistics for: SQLite only.
func TestPlannerStatsSQLiteOnly(t *testing.T) {
	for driver, want := range map[gormdb.Driver]bool{
		gormdb.DriverSQLite:   true,
		gormdb.DriverTurso:    false,
		gormdb.DriverPostgres: false,
	} {
		if got := newPlannerStats(&gormdb.Pools{Driver: driver}) != nil; got != want {
			t.Errorf("keeps statistics for %s = %v, want %v", driver, got, want)
		}
	}
}

// TestOpenWritesNoPlannerStats checks opening a database writes nothing:
// discobox-secret-dump opens a server's database only to read it.
func TestOpenWritesNoPlannerStats(t *testing.T) {
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var tables int64
	if err := db.Read.Raw("SELECT COUNT(*) FROM sqlite_master").Scan(&tables).Error; err != nil || tables != 0 {
		t.Fatalf("schema objects after opening = %d (%v), want none", tables, err)
	}
	if db.statsDone != nil {
		t.Fatal("New started the statistics refresh; only KeepPlannerStats may")
	}
}

// TestCloseStopsPlannerStats checks Close ends the hourly analysis before it
// closes the pools it runs on.
func TestCloseStopsPlannerStats(t *testing.T) {
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	db.KeepPlannerStats(context.Background())
	done := db.statsDone
	if done == nil {
		t.Fatal("KeepPlannerStats started no statistics refresh for a SQLite database")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("Close returned with the statistics refresh still running")
	}
}
