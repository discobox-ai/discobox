package providers_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/gateways"
	"github.com/discobox-ai/discobox/server/internal/resources/projects"
	resourceproviders "github.com/discobox-ai/discobox/server/internal/resources/providers"
)

// Moving the default project holds the old and new default rows and every
// project the configuration file's applies lock. A startup apply on another
// server locks the projects it applies in ID order. The move must take its
// locks in that order too, or the two deadlock on PostgreSQL and one of them
// fails: a server's start, or a person's move (ADR 26-12-21-261 §7).
//
// The peer here holds project-1, which the file names by ID, as an apply on
// another server does first. The move from project-2 to project-3 then
// starts. Once the move waits on a lock, the peer locks project-2, the old
// default, as that apply does next. Both must finish.
func TestADefaultProjectMoveAndAPeersApplyDoNotDeadlock(t *testing.T) {
	ctx := context.Background()
	dsn := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DISCOBOX_TEST_POSTGRES_DSN for real row-lock races")
	}
	admin, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("configured_providers_%d", time.Now().UnixNano())
	if err := admin.Write.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	f := newConfiguredFixtureOn(t, dsn+sep+"search_path="+schema)

	// project-2 is the default, and project-3 is where it moves.
	if err := f.st.UpsertProject(ctx, &model.Project{ID: "project-3", OwnerUserID: "user-1", Name: "three"}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write.Create(&model.ProjectMember{ProjectID: "project-3", UserID: "user-1", Role: model.ProjectRoleAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SetDefaultProjectForUser(ctx, "user-1", "project-2", nil); err != nil {
		t.Fatal(err)
	}
	configured := resourceproviders.Configured{
		Default:   onDefault(boxd(`{"region":"fra"}`, "k")).Default,
		ByProject: map[string][]config.ConfiguredProvider{"project-1": {boxd(`{"region":"nyc"}`, "k")}},
	}
	providerService, _ := f.start(t, configured)
	gatewayService := gateways.NewService(f.st, nil, gateways.Configured{}, "user-1")
	projectService := projects.NewService(f.st, providerService, nil, nil, nil, gatewayService, func() {})
	operator := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})

	peer := f.db.Write.Begin()
	t.Cleanup(func() { peer.Rollback() })
	if err := peer.Exec("SELECT id FROM projects WHERE id = ? FOR UPDATE", "project-1").Error; err != nil {
		t.Fatal(err)
	}
	moved := make(chan error, 1)
	go func() {
		_, err := projectService.SetDefaultProject(operator, "project-3")
		moved <- err
	}()
	if !waitForProjectLockWaiter(t, admin) {
		t.Fatal("the move never waited on a project lock")
	}
	if err := peer.Exec("SELECT id FROM projects WHERE id = ? FOR UPDATE", "project-2").Error; err != nil {
		t.Fatalf("the peer's next lock = %v, want it granted", err)
	}
	if err := peer.Commit().Error; err != nil {
		t.Fatalf("peer commit = %v", err)
	}
	select {
	case err := <-moved:
		if err != nil {
			t.Fatalf("move = %v, want it done", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the move did not finish")
	}
	project, err := f.st.GetDefaultProjectForUser(ctx, "user-1")
	if err != nil || project.ID != "project-3" {
		t.Fatalf("default project = %v, %v; want project-3", project, err)
	}
	if row := f.only(t, "project-3"); row.ManagedBy != model.ProviderManagedByConfig {
		t.Fatalf("project-3's provider = %+v, want the default entry's", row)
	}
}

// waitForProjectLockWaiter reports whether a statement on the projects table
// is seen waiting on a lock within five seconds.
func waitForProjectLockWaiter(t *testing.T, admin *database.DB) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var count int64
		if err := admin.Read.Raw(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%projects%'`).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
