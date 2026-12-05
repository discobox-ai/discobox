package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"
)

// The fixture has competing equality indexes. The group has one value
// across all rows, while each item appears twice. Keeping these indexes
// in the fixture makes the test independent of the product schema.
const selectivePlannerIndex = "planner_fixture_item"

func createPlannerFixture(t *testing.T, write *gorm.DB) {
	t.Helper()
	for _, statement := range []string{
		"CREATE TABLE planner_fixture (group_id INTEGER NOT NULL, item_id INTEGER NOT NULL)",
		"CREATE INDEX planner_fixture_group ON planner_fixture (group_id)",
		"CREATE INDEX " + selectivePlannerIndex + " ON planner_fixture (item_id)",
	} {
		if err := write.Exec(statement).Error; err != nil {
			t.Fatalf("create planner fixture: %v", err)
		}
	}
}

func seedPlannerFixture(t *testing.T, write *gorm.DB, groupCardinality, itemCardinality int) {
	t.Helper()
	if err := write.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1200)
		INSERT INTO planner_fixture (group_id, item_id)
		SELECT i % ?, i % ? FROM n`, groupCardinality, itemCardinality).Error; err != nil {
		t.Fatalf("seed planner fixture: %v", err)
	}
}

func plannerFixturePlan(t *testing.T, handle *gorm.DB) string {
	t.Helper()
	var plan []struct{ Detail string }
	if err := handle.Raw(`EXPLAIN QUERY PLAN SELECT * FROM planner_fixture
		WHERE group_id = ? AND item_id = ?`, 0, 0).Scan(&plan).Error; err != nil {
		t.Fatalf("explain: %v", err)
	}
	var details []string
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	return strings.Join(details, "; ")
}

// TestPlannerStatsRefreshReachesReads proves an open reader replans after
// the hourly analysis when the relative selectivity of two indexes changes.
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
	seedPlannerFixture(t, db.Write, 600, 1)
	db.KeepPlannerStats(ctx)
	if err := db.Write.Exec("DELETE FROM planner_fixture").Error; err != nil {
		t.Fatalf("clear planner fixture: %v", err)
	}
	seedPlannerFixture(t, db.Write, 1, 600)
	// This read opens the connection using the statistics for the old data.
	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, "planner_fixture_group") {
		t.Fatalf("query plan before the refresh = %q, want it to use planner_fixture_group", got)
	}

	if err := newPlannerStats(db.pools).analyze(ctx); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, selectivePlannerIndex) {
		t.Fatalf("read query plan after the analysis = %q, want it to use %s", got, selectivePlannerIndex)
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
	seedPlannerFixture(t, db.Write, 1, 600)
	db.KeepPlannerStats(ctx)
	var count int64
	if err := db.Read.Raw("SELECT COUNT(*) FROM planner_fixture").Scan(&count).Error; err != nil || count != 1200 {
		t.Fatalf("fixture rows after the analysis = %d (%v), want the 1200 written", count, err)
	}
	if got := plannerFixturePlan(t, db.Read); !strings.Contains(got, selectivePlannerIndex) {
		t.Fatalf("query plan after the analysis = %q, want it to use %s", got, selectivePlannerIndex)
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
