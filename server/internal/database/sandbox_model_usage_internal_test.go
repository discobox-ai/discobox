package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// An upgrade moves each sandbox's model usage out of its row and empties the
// column, which it keeps for a server of the release before. A usage that
// server records afterwards is moved by the next start, unless the total was
// reported later.
func TestMigrateMovesModelUsageToTotals(t *testing.T) {
	engines := map[string]func(t *testing.T) *DB{
		"sqlite": func(t *testing.T) *DB {
			db, err := New(Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			return db
		},
		"postgres": func(t *testing.T) *DB { return openPostgres(t, postgresTarget(t)) },
	}
	for engine, open := range engines {
		t.Run(engine, func(t *testing.T) { testMigrateMovesModelUsage(t, open(t)) })
	}
}

func testMigrateMovesModelUsage(t *testing.T, db *DB) {
	ctx := context.Background()
	migrate := func() {
		t.Helper()
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	record := func(id string, usage any) {
		t.Helper()
		if err := db.Write.Exec("UPDATE sandboxes SET model_usage = ? WHERE id = ?", usage, id).Error; err != nil {
			t.Fatal(err)
		}
	}
	totals := func() map[string]string {
		t.Helper()
		var rows []model.SandboxModelUsageTotal
		if err := db.Write.Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		held := map[string]string{}
		for _, row := range rows {
			held[row.SandboxID] = string(row.Usage)
		}
		var left int64
		if err := db.Write.Table("sandboxes").Where("model_usage IS NOT NULL").Count(&left).Error; err != nil || left != 0 {
			t.Fatalf("sandboxes still holding a usage = %d, %v", left, err)
		}
		return held
	}

	migrate()
	if db.Write.Migrator().HasColumn("sandboxes", "model_usage") {
		t.Fatal("a new database has the retired sandboxes.model_usage")
	}
	for _, row := range []any{
		&model.User{ID: "user-1"},
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "provider-1"}},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"used", "broken", "unused"} {
		if err := db.Write.Create(&model.Sandbox{ID: id, ProjectID: "project-1", CreatedByUserID: "user-1", PoolID: "pool-1", Name: id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Write.Exec("ALTER TABLE sandboxes ADD COLUMN model_usage text").Error; err != nil {
		t.Fatal(err)
	}

	const (
		first  = `{"models":[{"model":"m","requests":1}],"reportedAt":"2026-12-31T10:00:00.5Z"}`
		second = `{"models":[{"model":"m","requests":2}],"reportedAt":"2026-12-31T10:00:30Z"}`
	)
	record("used", first)
	record("broken", `{"models": not json`)
	migrate()
	if got := totals(); len(got) != 2 || got["used"] != first || got["broken"] != `{"models": not json` {
		t.Fatalf("totals after the upgrade = %v", got)
	}

	// A server of the release before records a later report, and then one
	// that is older than the total.
	record("used", second)
	record("broken", second)
	migrate()
	if got := totals(); got["used"] != second || got["broken"] != second {
		t.Fatalf("totals after an older server's later report = %v, want that report", got)
	}
	record("used", first)
	migrate()
	migrate()
	if got := totals(); got["used"] != second {
		t.Fatalf("totals after an older server's earlier report = %v, want the later one kept", got)
	}

	// The usage emptied on this release after an older server recorded one: the
	// older one does not come back.
	const emptied = `{"models":[],"reportedAt":"2026-12-31T10:01:00Z"}`
	if err := db.Write.Save(&model.SandboxModelUsageTotal{SandboxID: "used", Usage: model.RawJSON(emptied)}).Error; err != nil {
		t.Fatal(err)
	}
	record("used", second)
	// An older server deletes a sandbox and leaves the total it does not know.
	if err := db.Write.Delete(&model.Sandbox{ID: "broken"}).Error; err != nil {
		t.Fatal(err)
	}
	migrate()
	if got := totals(); len(got) != 1 || got["used"] != emptied {
		t.Fatalf("totals = %v, want only the emptied usage of the sandbox that is left", got)
	}
	if !db.Write.Migrator().HasColumn("sandboxes", "model_usage") {
		t.Fatal("sandboxes.model_usage was dropped; a server of the release before still writes it")
	}
}
