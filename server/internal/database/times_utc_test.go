package database_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/x/gormdb"
)

// A server that ran in a zone other than UTC stored times with its own offset,
// and SQLite compares stored times as text. The upgrade rewrites every stored
// time to UTC, so a wake stored as 10:00-07:00 is due at 17:00Z, not at
// 10:00Z, and the database holds no time with another offset afterwards.
func TestMigrateRewritesStoredTimesToUTC(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	for _, row := range []any{
		&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"},
		&model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "docker", Name: "Docker"},
		&model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: "provider-1"}},
		&model.Sandbox{ID: "sbx_1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "box"},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatalf("create %T: %v", row, err)
		}
	}
	// What a server at UTC-7 wrote, as text, the way its driver formatted it.
	for _, stmt := range []string{
		`UPDATE sandboxes SET wake_at = '2026-12-12 10:00:00-07:00', updated_at = '2026-12-12 09:00:00.5-07:00' WHERE id = 'sbx_1'`,
		`INSERT INTO reconcile_dirty (resource_type, resource_id, seq, not_before, attempts, marked_at, created_at, updated_at) VALUES ('sandboxPower', 'project-1/sbx_1', 1, '2026-12-12 10:00:00-07:00', 0, '2026-12-12 09:00:00-07:00', '2026-12-12 09:00:00-07:00', '2026-12-12 09:00:00-07:00')`,
	} {
		if err := db.Write.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("upgrade migrate: %v", err)
	}

	var wake string
	if err := db.Write.Raw(`SELECT CAST(wake_at AS TEXT) FROM sandboxes WHERE id = 'sbx_1'`).Row().Scan(&wake); err != nil {
		t.Fatal(err)
	}
	if wake != "2026-12-12 17:00:00+00:00" {
		t.Errorf("wake_at = %q, want 2026-12-12 17:00:00+00:00", wake)
	}
	// The timer is not due an hour before its instant, and is due at it.
	for at, want := range map[time.Time]int64{
		time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC): 0,
		time.Date(2026, 12, 12, 17, 0, 0, 0, time.UTC): 1,
	} {
		var due int64
		if err := db.Write.Raw(`SELECT count(*) FROM reconcile_dirty WHERE resource_type = 'sandboxPower' AND not_before <= ?`, at).Row().Scan(&due); err != nil {
			t.Fatal(err)
		}
		if due != want {
			t.Errorf("timers due at %s: %d, want %d", at.Format(time.RFC3339), due, want)
		}
	}
	assertNoNonUTCTimes(t, db)
}

// assertNoNonUTCTimes fails for any stored time, in any time column of any
// table, that names a zone other than UTC.
func assertNoNonUTCTimes(t *testing.T, db *database.DB) {
	t.Helper()
	var tables []string
	if err := db.Write.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, table := range tables {
		var columns []struct {
			Name string
			Type string
		}
		if err := db.Write.Raw(`SELECT name, type FROM pragma_table_info(?)`, table).Scan(&columns).Error; err != nil {
			t.Fatal(err)
		}
		for _, c := range columns {
			if strings.ToLower(c.Type) != "datetime" {
				continue
			}
			var values []string
			q := `SELECT CAST("` + c.Name + `" AS TEXT) FROM "` + table + `" WHERE typeof("` + c.Name + `") = 'text'`
			if err := db.Write.Raw(q).Scan(&values).Error; err != nil {
				t.Fatal(err)
			}
			for _, v := range values {
				checked++
				if _, err := time.Parse(gormdb.TimeFormat, v); err == nil && !strings.HasSuffix(v, "+00:00") {
					t.Errorf("%s.%s holds %q, not UTC", table, c.Name, v)
				}
				if strings.Contains(v, "T") || strings.HasSuffix(v, "Z") {
					t.Errorf("%s.%s holds %q, not in gormdb.TimeFormat", table, c.Name, v)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no stored time was checked")
	}
}
