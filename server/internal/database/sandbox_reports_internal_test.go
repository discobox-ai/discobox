package database

import (
	"path/filepath"
	"testing"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A release before this one stored a sandbox's times as the sandbox sent them,
// and SQLite's driver cannot read a year of five digits back. A start clears
// such a time and keeps the others, rather than failing on it.
func TestMigrateClearsReportTimesThatCannotBeRead(t *testing.T) {
	db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	write := db.Write.WithContext(t.Context())
	pool := "pool-1"
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "docker"},
		&model.Pool{ID: pool, ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: "provider-1"}},
		&model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: pool, CreatedByUserID: "user-1", Name: "one"},
		&model.SandboxAgentReport{SandboxID: "sandbox-1"},
		&model.SandboxResourceReport{SandboxID: "sandbox-1"},
		&model.SandboxStateWatermark{SandboxID: "sandbox-1"},
	} {
		if err := write.Create(row).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := write.Exec(`UPDATE sandboxes SET resources = '{}', resources_observed_at = '10000-01-01 00:59:59+00:00',
		agent_status_observed_at = '2026-12-31 10:00:00+00:00'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	var columns model.SandboxReportColumns
	if err := write.First(&columns, "id = ?", "sandbox-1").Error; err != nil {
		t.Fatal(err)
	}
	if columns.ResourcesObservedAt != nil || columns.AgentStatusObservedAt == nil {
		t.Fatalf("resources observed at %v, status at %v, want only the first cleared", columns.ResourcesObservedAt, columns.AgentStatusObservedAt)
	}
}
