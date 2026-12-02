package database_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/x/gormdb"
)

type sqliteIndex struct {
	table   string
	name    string
	unique  bool
	partial bool
	columns []string
}

func migratedIndexes(t *testing.T) (*database.DB, []sqliteIndex) {
	t.Helper()
	db, err := database.New(database.Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db"),
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	var tables []string
	if err := db.Write.Raw("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'").Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	var out []sqliteIndex
	for _, table := range tables {
		var list []struct {
			Name    string
			Unique  bool
			Partial bool
		}
		if err := db.Write.Raw(fmt.Sprintf("PRAGMA index_list(%q)", table)).Scan(&list).Error; err != nil {
			t.Fatal(err)
		}
		for _, l := range list {
			var cols []struct{ Name string }
			if err := db.Write.Raw(fmt.Sprintf("PRAGMA index_info(%q)", l.Name)).Scan(&cols).Error; err != nil {
				t.Fatal(err)
			}
			idx := sqliteIndex{table: table, name: l.Name, unique: l.Unique, partial: l.Partial}
			for _, c := range cols {
				idx.columns = append(idx.columns, c.Name)
			}
			out = append(out, idx)
		}
	}
	return db, out
}

// A non-unique index whose columns lead another full index on the same table
// only costs writes: the planner can use the longer one for every lookup.
func TestMigratedSchemaHasNoIndexThatLeadsAnother(t *testing.T) {
	_, indexes := migratedIndexes(t)
	var redundant []string
	for _, a := range indexes {
		if a.unique || a.partial {
			continue
		}
		for _, b := range indexes {
			if a.table != b.table || a.name == b.name || b.partial || len(b.columns) <= len(a.columns) {
				continue
			}
			if slices.Equal(b.columns[:len(a.columns)], a.columns) {
				redundant = append(redundant, fmt.Sprintf("%s(%s) leads %s", a.name, strings.Join(a.columns, ","), b.name))
				break
			}
		}
	}
	if len(redundant) > 0 {
		t.Errorf("redundant indexes:\n  %s", strings.Join(redundant, "\n  "))
	}
}

// Listing a project's sandboxes orders by created_at; an index over
// (project_id, created_at) answers it without sorting in a temp B-tree.
func TestSandboxListingNeedsNoTempSort(t *testing.T) {
	db, _ := migratedIndexes(t)
	var plan []struct{ Detail string }
	if err := db.Write.Raw("EXPLAIN QUERY PLAN SELECT id FROM sandboxes WHERE project_id = ? ORDER BY created_at ASC", "p").Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	for _, step := range plan {
		if strings.Contains(step.Detail, "TEMP B-TREE") {
			t.Errorf("sandbox listing plan sorts in a temp B-tree: %+v", plan)
		}
	}
}

// Every index the models stopped declaring, on the columns it had: what a
// database made before they were retired still carries.
var retiredIndexColumns = []struct{ table, name, column string }{
	{"projects", "idx_projects_owner_user_id", "owner_user_id"},
	{"harness_configs", "idx_harness_configs_project_id", "project_id"},
	{"pools", "idx_pools_project_id", "project_id"},
	{"sandboxes", "idx_sandboxes_project_id", "project_id"},
	{"secrets", "idx_secrets_project_id", "project_id"},
	{"sandbox_secrets", "idx_sandbox_secrets_sandbox_id", "sandbox_id"},
	{"ssh_keys", "idx_ssh_keys_project_id", "project_id"},
	{"project_skills_sources", "idx_project_skills_sources_project_id", "project_id"},
	{"project_gateways", "idx_project_gateways_project_id", "project_id"},
	{"projects", "idx_projects_default", "default_project"},
	{"pools", "idx_pools_ready", "ready"},
	{"pools", "idx_pools_schedulable", "schedulable"},
	{"pools", "idx_pools_degraded", "degraded"},
	{"pools", "idx_pools_desired_state", "desired_state"},
	{"pools", "idx_pools_state", "state"},
	{"sandboxes", "idx_sandboxes_desired_state", "desired_state"},
	{"sandboxes", "idx_sandboxes_state", "state"},
	{"secrets", "idx_secrets_anonymous", "anonymous"},
	{"secret_requests", "idx_secret_requests_project_id", "project_id"},
	{"secret_requests", "idx_secret_requests_sandbox_id", "sandbox_id"},
}

// A database from before the indexes were retired comes out of Migrate
// without them, keeping the composites that replace them, and a second
// Migrate changes nothing.
func TestMigrateDropsRetiredIndexes(t *testing.T) {
	var covered []string
	for _, retired := range retiredIndexColumns {
		covered = append(covered, retired.name)
	}
	if !slices.Equal(covered, database.RetiredIndexes) {
		t.Fatalf("retiredIndexColumns names %v, but the retired indexes are %v", covered, database.RetiredIndexes)
	}
	db, _ := migratedIndexes(t)
	for _, retired := range retiredIndexColumns {
		if err := db.Write.Exec(fmt.Sprintf("CREATE INDEX %q ON %q (%q)", retired.name, retired.table, retired.column)).Error; err != nil {
			t.Fatalf("recreate %s: %v", retired.name, err)
		}
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate database with retired indexes: %v", err)
	}
	after := indexNames(t, db)
	for _, retired := range retiredIndexColumns {
		if slices.Contains(after, retired.name) {
			t.Errorf("%s survived Migrate", retired.name)
		}
	}
	for _, kept := range []string{"idx_sandbox_project_created", "idx_sandbox_pool_wake", "idx_secret_request_sandbox_status", "idx_sandbox_project_name", "idx_secret_bindings_project_id"} {
		if !slices.Contains(after, kept) {
			t.Errorf("%s missing after Migrate; have %v", kept, after)
		}
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	if again := indexNames(t, db); !slices.Equal(again, after) {
		t.Errorf("second Migrate changed the indexes:\n  before %v\n  after  %v", after, again)
	}
}

func indexNames(t *testing.T, db *database.DB) []string {
	t.Helper()
	var names []string
	if err := db.Write.Raw("SELECT name FROM sqlite_master WHERE type = 'index' ORDER BY name").Scan(&names).Error; err != nil {
		t.Fatal(err)
	}
	return names
}

// The store's queries each find their rows through the index meant for them,
// with no temp B-tree to sort: the plans the retired indexes used to answer.
func TestStoreQueriesUseTheirComposites(t *testing.T) {
	db, _ := migratedIndexes(t)
	for _, tc := range []struct {
		name, query, index string
		args               []any
	}{
		{
			// store.ListSandboxIDsWithDueWake.
			name:  "wake sweep",
			query: "SELECT id FROM sandboxes WHERE project_id = ? AND pool_id = ? AND desired_state = ? AND wake_at IS NOT NULL AND wake_at <= ? ORDER BY id ASC",
			args:  []any{"p", "pool", "present", "2026-12-02"},
			index: "idx_sandbox_pool_wake",
		},
		{
			// store.denySandboxSecretRequestsTx.
			name:  "a sandbox's pending secret requests",
			query: "SELECT id FROM secret_requests WHERE project_id = ? AND sandbox_id = ? AND status = ?",
			args:  []any{"p", "sbx", "pending"},
			index: "idx_secret_request_sandbox_status",
		},
		{
			// store.ListSecretRequests.
			name:  "a project's secret requests",
			query: "SELECT id FROM secret_requests WHERE project_id = ? AND status = ? ORDER BY created_at ASC",
			args:  []any{"p", "pending"},
			index: "idx_secret_request_sandbox_status",
		},
		{
			// store.ListSecretBindings with no filter.
			name:  "a project's secret bindings",
			query: "SELECT id FROM secret_bindings WHERE project_id = ? ORDER BY created_at ASC, id ASC",
			args:  []any{"p"},
			index: "idx_secret_bindings_project_id",
		},
		{
			// store.ListSecrets.
			name:  "a project's named secrets",
			query: "SELECT id FROM secrets WHERE project_id = ? AND anonymous = ?",
			args:  []any{"p", false},
			index: "idx_secret_project_name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var plan []struct{ Detail string }
			if err := db.Write.Raw("EXPLAIN QUERY PLAN "+tc.query, tc.args...).Scan(&plan).Error; err != nil {
				t.Fatal(err)
			}
			details := make([]string, 0, len(plan))
			for _, step := range plan {
				details = append(details, step.Detail)
			}
			joined := strings.Join(details, "; ")
			if !strings.Contains(joined, "USING INDEX "+tc.index+" ") && !strings.Contains(joined, "USING COVERING INDEX "+tc.index+" ") {
				t.Errorf("plan does not use %s: %s", tc.index, joined)
			}
		})
	}
}
