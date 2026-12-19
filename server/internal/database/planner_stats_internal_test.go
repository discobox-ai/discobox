package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// createPlannerFixture uses a composite index whose leading column has just
// one value. With statistics, SQLite can use a skip-scan on the second
// column. Without statistics, SQLite assumes too few duplicates to do so.
func createPlannerFixture(t *testing.T, write *gorm.DB) {
	t.Helper()
	if err := write.Exec("CREATE TABLE planner_fixture (group_id INTEGER, item_id INTEGER)").Error; err != nil {
		t.Fatalf("create planner fixture: %v", err)
	}
	if err := write.Exec("CREATE INDEX planner_fixture_lookup ON planner_fixture (group_id, item_id)").Error; err != nil {
		t.Fatalf("create planner fixture index: %v", err)
	}
}

func seedPlannerFixture(t *testing.T, write *gorm.DB) {
	t.Helper()
	if err := write.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1200)
		INSERT INTO planner_fixture (group_id, item_id) SELECT 1, i FROM n`).Error; err != nil {
		t.Fatalf("seed planner fixture: %v", err)
	}
}

func plannerFixturePlan(t *testing.T, handle *gorm.DB) string {
	t.Helper()
	var plan []struct{ Detail string }
	if err := handle.Raw("EXPLAIN QUERY PLAN SELECT * FROM planner_fixture WHERE item_id = ?", 7).Scan(&plan).Error; err != nil {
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
	createPlannerFixture(t, db.Write)
	db.Maintain(ctx)
	seedPlannerFixture(t, db.Write)
	// A read connection open before the analysis, as a running server has.
	if got := plannerFixturePlan(t, db.Read); strings.Contains(got, "ANY(group_id)") {
		t.Fatalf("query plan before the analysis = %q; the test no longer shows the statistics are stale", got)
	}

	if err := newPlannerStats(db.pools).analyze(ctx); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, "ANY(group_id)") {
		t.Fatalf("read query plan after the analysis = %q, want a skip-scan", got)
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
	createPlannerFixture(t, db.Write)
	seedPlannerFixture(t, db.Write)
	db.Maintain(ctx)
	var count int64
	if err := db.Read.Raw("SELECT COUNT(*) FROM planner_fixture").Scan(&count).Error; err != nil || count != 1200 {
		t.Fatalf("fixture rows after the analysis = %d (%v), want the 1200 written", count, err)
	}
	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, "ANY(group_id)") {
		t.Fatalf("query plan after the analysis = %q, want a skip-scan", got)
	}
}

// TestSQLitePlannerPicksSelectiveIndexAfterRestart opens a populated SQLite
// database the way a restarted server does (New, Migrate, Maintain)
// and checks the planner has the statistics to prefer the selective index:
// the fixture query can skip-scan its composite index.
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
	seedPlannerFixture(t, db.Write)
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
	db.Maintain(ctx)

	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, "ANY(group_id)") {
		t.Fatalf("query plan after restart = %q, want a skip-scan", got)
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
	if db.stopUpkeep != nil {
		t.Fatal("New started the upkeep; only Maintain may")
	}
}

// TestCloseStopsUpkeep checks Close ends the timed checkpoints and the hourly
// analysis before it closes the pools they run on.
func TestCloseStopsUpkeep(t *testing.T) {
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	db.Maintain(context.Background())
	if db.stopUpkeep == nil {
		t.Fatal("Maintain started no upkeep for a SQLite database")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	stopped := make(chan struct{})
	go func() {
		db.upkeep.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Close returned with the upkeep still running")
	}
}
