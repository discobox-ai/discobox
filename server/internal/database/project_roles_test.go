package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// An upgrade makes each project's creator its admin, and leaves no default to
// make an admin of a row that names no role (ADR 26-12-14-049 §8).
func TestMigrateProjectRoles(t *testing.T) {
	db, err := New(Config{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkProjectRoles(t, db, "datetime")
}

func TestMigrateProjectRolesOnPostgres(t *testing.T) {
	checkProjectRoles(t, openPostgres(t, postgresTarget(t)), "timestamptz")
}

func checkProjectRoles(t *testing.T, db *DB, timeType string) {
	t.Helper()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Create(&model.Project{ID: "p", OwnerUserID: "a", Name: "p"}).Error; err != nil {
		t.Fatal(err)
	}
	// The table an earlier release made.
	if err := db.Write.Migrator().DropTable(&model.ProjectMember{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Write.Exec(`CREATE TABLE project_members (project_id text, user_id text, role text NOT NULL DEFAULT 'member', created_at ` + timeType + `, updated_at ` + timeType + `, PRIMARY KEY (project_id, user_id))`).Error; err != nil {
		t.Fatal(err)
	}
	for user, role := range map[string]string{"a": "owner", "b": "member", "c": "project_view"} {
		if err := db.Write.Exec(`INSERT INTO project_members (project_id, user_id, role) VALUES ('p', ?, ?)`, user, role).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var members []model.ProjectMember
		if err := db.Write.Order("user_id").Find(&members).Error; err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, member := range members {
			got[member.UserID] = member.Role
		}
		want := map[string]string{"a": model.ProjectRoleAdmin, "b": model.ProjectRoleAdmin, "c": model.ProjectRoleView}
		for user, role := range want {
			if got[user] != role {
				t.Fatalf("role of %s = %q, want %q", user, got[user], role)
			}
		}
		if !db.Write.Migrator().HasIndex(&model.ProjectMember{}, "UserID") {
			t.Fatal("project_members lost its user_id index")
		}
		if err := db.Write.Exec(`INSERT INTO project_members (project_id, user_id) VALUES ('p', 'none')`).Error; err == nil {
			t.Fatal("a row that names no role was accepted")
		}
	}
}
