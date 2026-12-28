package database_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The by-variable indexes from before SSH identities are replaced by ones
// that leave SSH identities out, beside ones keying an SSH identity by its
// secret (ADR 26-12-12-398 §4): a database that has the old ones, with rows
// in them, keeps its rows, and then holds two SSH identities on one target
// while still refusing two plain bindings, or rows, of one variable. The old
// names stay, over the successors' condition, so a server of the release
// before finds them and does not make the old indexes again.
func TestMigrateKeysSSHIdentitiesByTheirSecret(t *testing.T) {
	db, err := database.New(database.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keysSSHIdentitiesByTheirSecret(t, db)
}

func TestMigrateKeysSSHIdentitiesByTheirSecretOnPostgres(t *testing.T) {
	db, err := database.New(database.Config{Driver: gormdb.DriverPostgres, DSN: database.PostgresTarget(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keysSSHIdentitiesByTheirSecret(t, db)
}

func keysSSHIdentitiesByTheirSecret(t *testing.T, db *database.DB) {
	t.Helper()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	// The database as main left it: no ssh_identity columns, and the
	// by-variable indexes over every plain use binding and every row.
	for _, stmt := range []string{
		"DROP INDEX idx_secret_binding_variable",
		"DROP INDEX idx_secret_binding_ssh_identity",
		"DROP INDEX idx_sandbox_secret_variable",
		"DROP INDEX idx_sandbox_secret_ssh_identity",
		"DROP INDEX idx_secret_binding_plain_use",
		"DROP INDEX idx_sandbox_secret_env",
		"ALTER TABLE secret_bindings DROP COLUMN ssh_identity",
		"ALTER TABLE sandbox_secrets DROP COLUMN ssh_identity",
		"CREATE UNIQUE INDEX idx_secret_binding_plain_use ON secret_bindings (target_kind, target_id, env_name) WHERE use AND NOT adds",
		"CREATE UNIQUE INDEX idx_sandbox_secret_env ON sandbox_secrets (sandbox_id, env_name)",
		"INSERT INTO projects (id, owner_user_id, name) VALUES ('project-1', 'user-1', 'Project')",
		`INSERT INTO secret_bindings (id, project_id, secret_id, target_kind, target_id, use, delegate, env_name, adds, raw, parent_id, request_id, created_by, revision)
			VALUES ('bind-gh', 'project-1', 'sec-gh', 'sandbox', 'sb-1', true, false, 'GH_TOKEN', false, '', '', '', 'user-1', 1)`,
		`INSERT INTO sandbox_secrets (id, project_id, sandbox_id, binding_id, secret_id, env_name, sentinel, raw, raw_delivered_revision)
			VALUES ('ss-gh', 'project-1', 'sb-1', 'bind-gh', 'sec-gh', 'GH_TOKEN', 'SENTINEL-GH', '', 0)`,
	} {
		if err := db.Write.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for range 2 {
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	migrator := db.Write.Migrator()
	keptNames(t, db)
	for _, made := range []struct {
		model any
		name  string
	}{
		{&model.SecretBinding{}, "idx_secret_binding_variable"},
		{&model.SecretBinding{}, "idx_secret_binding_ssh_identity"},
		{&model.SandboxSecret{}, "idx_sandbox_secret_variable"},
		{&model.SandboxSecret{}, "idx_sandbox_secret_ssh_identity"},
	} {
		if !migrator.HasIndex(made.model, made.name) {
			t.Fatalf("no %s after the upgrade", made.name)
		}
	}
	var kept model.SecretBinding
	if err := db.Write.First(&kept, "id = ?", "bind-gh").Error; err != nil || kept.EnvName != "GH_TOKEN" || kept.SSHIdentity {
		t.Fatalf("binding after the upgrade = %+v, %v; want GH_TOKEN's, a variable's", kept, err)
	}

	binding := func(id, secretID, env string, ssh bool) *model.SecretBinding {
		return &model.SecretBinding{ID: id, ProjectID: "project-1", SecretID: secretID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, EnvName: env, SSHIdentity: ssh}
	}
	for _, row := range []*model.SecretBinding{binding("bind-key-1", "sec-key-1", "", true), binding("bind-key-2", "sec-key-2", "", true)} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatalf("a second SSH identity on one discobox was refused: create %s: %v", row.ID, err)
		}
	}
	if err := db.Write.Create(binding("bind-key-1-again", "sec-key-1", "", true)).Error; err == nil {
		t.Fatal("a second plain SSH identity of one key on one discobox was stored")
	}
	if err := db.Write.Create(binding("bind-gh-2", "sec-other", "GH_TOKEN", false)).Error; err == nil {
		t.Fatal("a second plain use binding in one variable was stored")
	}

	row := func(id, secretID, env string, ssh bool) *model.SandboxSecret {
		return &model.SandboxSecret{ID: id, ProjectID: "project-1", SandboxID: "sb-1", SecretID: secretID, EnvName: env, SSHIdentity: ssh, Sentinel: "SENTINEL-" + id}
	}
	for _, r := range []*model.SandboxSecret{row("ss-key-1", "sec-key-1", "", true), row("ss-key-2", "sec-key-2", "", true)} {
		if err := db.Write.Create(r).Error; err != nil {
			t.Fatalf("a second SSH identity's row on one discobox was refused: create %s: %v", r.ID, err)
		}
	}
	if err := db.Write.Create(row("ss-key-1-again", "sec-key-1", "", true)).Error; err == nil {
		t.Fatal("a second row of one SSH identity on one discobox was stored")
	}
	if err := db.Write.Create(row("ss-gh-2", "sec-other", "GH_TOKEN", false)).Error; err == nil {
		t.Fatal("a second row of one variable on one discobox was stored")
	}

	// A server of the release before, started now in a rollback: its
	// AutoMigrate, of its own models, finds both names, and so makes neither
	// old index again over the two SSH identities above, which would fail on
	// them.
	keptNames(t, db)
	if err := db.Write.AutoMigrate(&previousSecretBinding{}, &previousSandboxSecret{}); err != nil {
		t.Fatalf("the release before's AutoMigrate with two SSH identities on one discobox: %v", err)
	}
	keptNames(t, db)
	for _, made := range []struct {
		model any
		name  string
	}{
		{&model.SecretBinding{}, "idx_secret_binding_variable"},
		{&model.SecretBinding{}, "idx_secret_binding_ssh_identity"},
		{&model.SandboxSecret{}, "idx_sandbox_secret_variable"},
		{&model.SandboxSecret{}, "idx_sandbox_secret_ssh_identity"},
	} {
		if !migrator.HasIndex(made.model, made.name) {
			t.Fatalf("no %s after the release before's AutoMigrate", made.name)
		}
	}
	var identities int64
	if err := db.Write.Model(&model.SecretBinding{}).Where("target_id = ? AND ssh_identity", "sb-1").Count(&identities).Error; err != nil || identities != 2 {
		t.Fatalf("SSH identities on one discobox after the release before's AutoMigrate = %d, %v; want 2", identities, err)
	}
	if err := db.Write.Model(&model.SandboxSecret{}).Where("sandbox_id = ? AND ssh_identity", "sb-1").Count(&identities).Error; err != nil || identities != 2 {
		t.Fatalf("SSH identities' rows on one discobox after the release before's AutoMigrate = %d, %v; want 2", identities, err)
	}
	// This release's own migration, run again after it, keeps them too.
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate with two SSH identities on one discobox: %v", err)
	}
	keptNames(t, db)
}

// previousSecretBinding and previousSandboxSecret are the indexed columns of
// SecretBinding and SandboxSecret as the release before this one declares
// them: what its AutoMigrate makes when an index of theirs is missing by name.
type previousSecretBinding struct {
	ID         string `gorm:"primaryKey;type:text"`
	ProjectID  string `gorm:"column:project_id;not null;type:text;index"`
	SecretID   string `gorm:"column:secret_id;not null;type:text;index;uniqueIndex:idx_secret_binding_delegate,priority:3,where:delegate"`
	TargetKind string `gorm:"column:target_kind;not null;type:text;index:idx_secret_binding_target,priority:1;uniqueIndex:idx_secret_binding_plain_use,priority:1,where:use AND NOT adds;uniqueIndex:idx_secret_binding_delegate,priority:1,where:delegate"`
	TargetID   string `gorm:"column:target_id;not null;type:text;index:idx_secret_binding_target,priority:2;uniqueIndex:idx_secret_binding_plain_use,priority:2,where:use AND NOT adds;uniqueIndex:idx_secret_binding_delegate,priority:2,where:delegate"`
	EnvName    string `gorm:"column:env_name;not null;type:text;default:'';uniqueIndex:idx_secret_binding_plain_use,priority:3,where:use AND NOT adds"`
}

func (previousSecretBinding) TableName() string { return "secret_bindings" }

type previousSandboxSecret struct {
	ID        string `gorm:"primaryKey;type:text"`
	ProjectID string `gorm:"column:project_id;not null;type:text;index"`
	SandboxID string `gorm:"column:sandbox_id;not null;type:text;uniqueIndex:idx_sandbox_secret_env,priority:1"`
	BindingID string `gorm:"column:binding_id;not null;type:text;default:'';index"`
	SecretID  string `gorm:"column:secret_id;not null;type:text;index"`
	EnvName   string `gorm:"column:env_name;not null;type:text;uniqueIndex:idx_sandbox_secret_env,priority:2"`
	Sentinel  string `gorm:"column:sentinel;not null;type:text;uniqueIndex"`
}

func (previousSandboxSecret) TableName() string { return "sandbox_secrets" }

// keptNames fails unless both retired by-variable index names are there,
// each over its successor's condition, which leaves SSH identities out.
func keptNames(t *testing.T, db *database.DB) {
	t.Helper()
	migrator := db.Write.Migrator()
	for _, kept := range []struct {
		model any
		name  string
	}{{&model.SecretBinding{}, "idx_secret_binding_plain_use"}, {&model.SandboxSecret{}, "idx_sandbox_secret_env"}} {
		if !migrator.HasIndex(kept.model, kept.name) {
			t.Fatalf("no %s after the upgrade: a server of the release before would make it again, over every row", kept.name)
		}
		definition, err := database.IndexDefinition(db.Write, kept.name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(definition, "ssh_identity") {
			t.Fatalf("%s = %q; want the successor's condition, which leaves SSH identities out", kept.name, definition)
		}
	}
}

// A server of the release before, run on an upgraded database that held no
// SSH identity yet, may have made an old index again over every row, as
// AutoMigrate does once the name is gone: the next upgrade replaces it.
func TestMigrateReplacesAnOldVariableIndexMadeAgain(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	for _, stmt := range []string{
		"DROP INDEX idx_secret_binding_plain_use",
		"DROP INDEX idx_sandbox_secret_env",
		"CREATE UNIQUE INDEX idx_secret_binding_plain_use ON secret_bindings (target_kind, target_id, env_name) WHERE use AND NOT adds",
		"CREATE UNIQUE INDEX idx_sandbox_secret_env ON sandbox_secrets (sandbox_id, env_name)",
	} {
		if err := db.Write.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	keptNames(t, db)
}
