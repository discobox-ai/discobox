package database_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/gormdb"
)

// An upgrade moves the skills each sandbox was created with out of the
// sandboxes row and into a row of their own (ADR 26-12-02-624 §2): a read of
// the sandbox gives back the same skills, so its fingerprint, and the
// container built from it, stay as they were, and the column is gone. A
// sandbox whose skill names were never recorded gets them, since a read loads
// the skills only of a sandbox that names some; one whose skills do not decode
// fails no start. A second start changes nothing.
func TestMigrateMovesSandboxSkillsToTheirOwnTable(t *testing.T) {
	ctx := context.Background()
	db := openFileDatabase(t, filepath.Join(t.TempDir(), "discobox.db"))
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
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
	skills := sandboxconfig.Skills{
		"b": {Skill: "# b"},
		"a": {Skill: "# a", Files: []sandboxconfig.SkillFile{{Path: "run.sh", Content: []byte("#!/bin/sh\n"), Executable: true}}},
	}
	encoded, err := json.Marshal(skills)
	if err != nil {
		t.Fatal(err)
	}
	// The schema of a server from before, with the skills in the sandboxes
	// row: "named" as every create since names were recorded wrote it,
	// "unnamed" with its names missing, "plain" with no skills at all.
	if err := db.Write.Exec("ALTER TABLE sandboxes ADD COLUMN skills text").Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"named", "unnamed", "broken", "plain"} {
		if err := db.Write.Create(&model.Sandbox{ID: "sbx-" + name, ProjectID: "project-1", CreatedByUserID: "user-1", PoolID: "pool-1", Name: name}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Write.Exec(`UPDATE sandboxes SET skills = ?, skill_names = '["a","b"]' WHERE id = 'sbx-named'`, string(encoded)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(`UPDATE sandboxes SET skills = ?, skill_names = NULL WHERE id = 'sbx-unnamed'`, string(encoded)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(`UPDATE sandboxes SET skills = '{"a": not json', skill_names = NULL WHERE id = 'sbx-broken'`).Error; err != nil {
		t.Fatal(err)
	}
	want := model.SandboxManifest{Skills: skills}.Fingerprint()

	for range 2 {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("upgrade migrate: %v", err)
		}
		if db.Write.Migrator().HasColumn("sandboxes", "skills") {
			t.Fatal("sandboxes.skills survived the upgrade")
		}
		var moved int64
		if err := db.Write.Model(&model.SandboxSkills{}).Count(&moved).Error; err != nil {
			t.Fatal(err)
		}
		if moved != 3 {
			t.Fatalf("sandbox_skills holds %d rows; want 3, one for each sandbox with skills", moved)
		}
		st := store.New(db.Write, db.Read)
		for _, id := range []string{"sbx-named", "sbx-unnamed"} {
			got, err := st.GetSandbox(ctx, "project-1", id, store.WithSandboxSkills())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Skills, skills) || !reflect.DeepEqual(got.SkillNames, []string{"a", "b"}) {
				t.Fatalf("%s after the upgrade: skills %#v, names %v; want them as they were", id, got.Skills, got.SkillNames)
			}
			if fingerprint := got.Fingerprint(); fingerprint != want {
				t.Fatalf("%s fingerprint = %s, want %s: its container would be rebuilt", id, fingerprint, want)
			}
		}
		// Skills that do not decode fail no start: they are copied as they
		// are, and the sandbox reads without them, as it did before.
		for _, id := range []string{"sbx-plain", "sbx-broken"} {
			got, err := st.GetSandbox(ctx, "project-1", id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Skills != nil || got.SkillNames != nil {
				t.Fatalf("%s after the upgrade: skills %#v, names %v; want none", id, got.Skills, got.SkillNames)
			}
		}
	}
}

// A new SQLite database runs auto_vacuum = INCREMENTAL from its first page,
// and one from before is converted by its upgrade, with its free pages given
// back (ADR 26-12-21-349). Every later start gives back what was freed since.
func TestMigrateRunsSQLiteWithIncrementalAutoVacuum(t *testing.T) {
	ctx := context.Background()
	fresh := openFileDatabase(t, filepath.Join(t.TempDir(), "discobox.db"))
	if err := fresh.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if mode := pragmaInt(t, fresh, "auto_vacuum"); mode != 2 {
		t.Fatalf("a new database's auto_vacuum = %d, want 2 (INCREMENTAL)", mode)
	}

	// A database from before: no auto_vacuum, and pages freed by a delete
	// still in the file.
	old := openFileDatabase(t, fileWithoutAutoVacuum(t))
	fillAndEmpty(t, old)
	if mode := pragmaInt(t, old, "auto_vacuum"); mode != 0 {
		t.Fatalf("the old database's auto_vacuum = %d before the upgrade, want 0", mode)
	}
	if err := old.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if mode := pragmaInt(t, old, "auto_vacuum"); mode != 2 {
		t.Fatalf("an upgraded database's auto_vacuum = %d, want 2 (INCREMENTAL)", mode)
	}
	if free := pragmaInt(t, old, "freelist_count"); free != 0 {
		t.Fatalf("an upgraded database keeps %d free pages, want none", free)
	}

	// From then on, each start gives back what was freed since the last.
	fillAndEmpty(t, old)
	if err := old.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if free := pragmaInt(t, old, "freelist_count"); free != 0 {
		t.Fatalf("a start keeps %d free pages, want none", free)
	}
}

// fillAndEmpty leaves a database with free pages: a table filled and emptied.
func fillAndEmpty(t *testing.T, db *database.DB) {
	t.Helper()
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS filler (body text)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 200) INSERT INTO filler SELECT printf('%.8000c', 'x') FROM n",
		"DELETE FROM filler",
	} {
		if err := db.Write.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if free := pragmaInt(t, db, "freelist_count"); free == 0 {
		t.Fatal("the database has no free pages to give back")
	}
}

// A VACUUM that fails does not fail the start, and the next start tries again
// (ADR 26-12-21-349 §5). A table whose stored definition calls a function
// SQLite does not have loads, but cannot be created again in the copy a VACUUM
// makes.
func TestMigrateStartsWhenTheConversionFails(t *testing.T) {
	path := fileWithoutAutoVacuum(t)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1) // writable_schema is the connection's
	for _, stmt := range []string{
		"CREATE TABLE broken (body text)",
		"PRAGMA writable_schema = ON",
		"UPDATE sqlite_master SET sql = 'CREATE TABLE broken (body text CHECK (no_such_function(body)))' WHERE name = 'broken'",
	} {
		if _, err := raw.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db := openFileDatabase(t, path)
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatalf("a start whose VACUUM fails: %v", err)
	}
	if mode := pragmaInt(t, db, "auto_vacuum"); mode != 0 {
		t.Fatalf("auto_vacuum = %d after a failed VACUUM, want 0", mode)
	}

	if err := db.Write.Exec("DROP TABLE broken").Error; err != nil {
		t.Fatal(err)
	}
	// An event prune while the server runs does not try again.
	if err := db.ReclaimFreePages(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mode := pragmaInt(t, db, "auto_vacuum"); mode != 0 {
		t.Fatalf("auto_vacuum = %d after a prune, want 0 until the next start", mode)
	}
	next := openFileDatabase(t, path)
	if err := next.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mode := pragmaInt(t, next, "auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum = %d after the next start, want 2 (INCREMENTAL)", mode)
	}
}

// fileWithoutAutoVacuum is a SQLite file from before gormdb created files in
// INCREMENTAL mode.
func fileWithoutAutoVacuum(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "discobox.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), "PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	return path
}

func openFileDatabase(t *testing.T, path string) *database.DB {
	t.Helper()
	db, err := database.New(database.Config{
		Driver: gormdb.DriverSQLite,
		DSN:    "sqlite3://" + path,
	})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close database: %v", err)
		}
	})
	return db
}

func pragmaInt(t *testing.T, db *database.DB, pragma string) int64 {
	t.Helper()
	var value int64
	if err := db.Write.Raw("PRAGMA " + pragma).Scan(&value).Error; err != nil {
		t.Fatalf("PRAGMA %s: %v", pragma, err)
	}
	return value
}
