package database_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/x/gormdb"
)

// TestSQLitePlannerPicksSelectiveIndexAfterRestart opens a populated SQLite
// database the way a restarted server does (New, Migrate, KeepPlannerStats)
// and checks the planner has the statistics to prefer the selective index:
// one project, many sandboxes, so project_id narrows nothing and sandbox_id
// narrows almost everything.
func TestSQLitePlannerPicksSelectiveIndexAfterRestart(t *testing.T) {
	ctx := context.Background()
	cfg := database.Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
	}

	db, err := database.New(cfg)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	// One write connection: the pragma holds for the inserts below.
	if err := db.Write.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if err := db.Write.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1200)
		INSERT INTO secret_requests (id, project_id, requested_by, sandbox_id, status)
		SELECT 'req-' || i, 'prj-1', 'p', 'sbx-' || (i % 600), CASE i % 3 WHEN 0 THEN 'pending' WHEN 1 THEN 'approved' ELSE 'denied' END FROM n`).Error; err != nil {
		t.Fatalf("seed secret requests: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	db, err = database.New(cfg)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate reopened database: %v", err)
	}
	db.KeepPlannerStats(ctx)

	var plan []struct {
		ID     int
		Parent int
		Detail string
	}
	if err := db.Read.Raw(`EXPLAIN QUERY PLAN SELECT * FROM secret_requests
		WHERE project_id = ? AND sandbox_id = ? AND status = ?`, "prj-1", "sbx-7", "pending").Scan(&plan).Error; err != nil {
		t.Fatalf("explain: %v", err)
	}
	var details []string
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	got := strings.Join(details, "; ")
	if !strings.Contains(got, "idx_secret_requests_sandbox_id") {
		t.Fatalf("query plan = %q, want it to use idx_secret_requests_sandbox_id", got)
	}
}
