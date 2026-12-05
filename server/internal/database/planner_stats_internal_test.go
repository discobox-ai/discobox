package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// seedSecretRequests writes n requests of one project over n/2 sandboxes,
// so project_id narrows nothing and sandbox_id narrows almost everything.
func seedSecretRequests(t *testing.T, write *gorm.DB, n int) {
	t.Helper()
	if err := write.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if err := write.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO secret_requests (id, project_id, requested_by, sandbox_id, status)
		SELECT 'req-' || i, 'prj-1', 'p', 'sbx-' || (i % (? / 2)), 'pending' FROM n`, n, n).Error; err != nil {
		t.Fatalf("seed secret requests: %v", err)
	}
}

const secretRequestSkipScan = "SEARCH secret_requests USING INDEX idx_secret_request_sandbox_status (ANY(project_id) AND sandbox_id=? AND status=?)"

// Omitting project_id makes this query depend on statistics. SQLite scans the
// table until it learns there are many rows per project, then skips the leading
// index column to look up the selective sandbox and status.
func secretRequestPlan(t *testing.T, handle *gorm.DB) string {
	t.Helper()
	var plan []struct{ Detail string }
	if err := handle.Raw(`EXPLAIN QUERY PLAN SELECT * FROM secret_requests
		WHERE sandbox_id = ? AND status = ?`, "sbx-7", "pending").Scan(&plan).Error; err != nil {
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
	seedSecretRequests(t, db.Write, 1200)
	// A read connection open before the analysis, as a running server has.
	if got := secretRequestPlan(t, db.Read); !strings.Contains(got, "SCAN secret_requests") {
		t.Fatalf("query plan before the analysis = %q, want a table scan without statistics", got)
	}

	if err := newPlannerStats(db.pools).analyze(ctx); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if got := secretRequestPlan(t, db.Read); !strings.Contains(got, secretRequestSkipScan) {
		t.Fatalf("read query plan after the analysis = %q, want %q", got, secretRequestSkipScan)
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
	seedSecretRequests(t, db.Write, 1200)
	db.KeepPlannerStats(ctx)
	var count int64
	if err := db.Read.Raw("SELECT COUNT(*) FROM secret_requests").Scan(&count).Error; err != nil || count != 1200 {
		t.Fatalf("secret requests after the analysis = %d (%v), want the 1200 written", count, err)
	}
	if got := secretRequestPlan(t, db.Read); !strings.Contains(got, secretRequestSkipScan) {
		t.Fatalf("query plan after the analysis = %q, want %q", got, secretRequestSkipScan)
	}
}

// TestSQLitePlannerPicksSelectiveIndexAfterRestart opens a populated SQLite
// database the way a restarted server does (New, Migrate, KeepPlannerStats)
// and checks the planner has the statistics to prefer the selective index:
// one project, many sandboxes, so project_id narrows nothing and sandbox_id
// narrows almost everything.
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
	seedSecretRequests(t, db.Write, 1200)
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
	if got := secretRequestPlan(t, db.Read); !strings.Contains(got, "SCAN secret_requests") {
		t.Fatalf("query plan before startup analysis = %q, want a table scan without statistics", got)
	}
	db.KeepPlannerStats(ctx)
	if got := secretRequestPlan(t, db.Read); !strings.Contains(got, secretRequestSkipScan) {
		t.Fatalf("query plan after restart analysis = %q, want %q", got, secretRequestSkipScan)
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
