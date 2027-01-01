package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// Anyone who can view a project lists its pools' snapshots. A member reads the
// processes of their own discobox, and only an admin another's or a whole
// pool's, since a command line can hold a secret (ADR 27-01-01-163 §4).
func TestWhoReadsSnapshotsAndProcesses(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	const issuer = "https://issuer.example"
	for _, role := range []string{model.ProjectRoleView, model.ProjectRoleMember, model.ProjectRoleAdmin} {
		userID := PersonUserID(issuer, role)
		if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: userID, Role: role}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sbx-of-" + role, Name: "of-" + role, ProjectID: "proj-1", PoolID: "pool-1", CreatedByUserID: userID}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		role, path string
		want       bool
	}{
		{model.ProjectRoleView, "pools/pool-1/snapshots", true},
		{model.ProjectRoleView, "pools/pool-1/processes", false},
		{model.ProjectRoleView, "sandboxes/sbx-of-project_member/processes", false},
		{model.ProjectRoleMember, "pools/pool-1/snapshots", true},
		{model.ProjectRoleMember, "pools/pool-1/processes", false},
		{model.ProjectRoleMember, "sandboxes/sbx-of-project_member/processes", true},
		{model.ProjectRoleMember, "sandboxes/sbx-of-project_admin/processes", false},
		{model.ProjectRoleAdmin, "pools/pool-1/snapshots", true},
		{model.ProjectRoleAdmin, "pools/pool-1/processes", true},
		{model.ProjectRoleAdmin, "sandboxes/sbx-of-project_member/processes", true},
	} {
		person := Principal{Type: PrincipalTypePerson, UserID: PersonUserID(issuer, tc.role)}
		req := httptest.NewRequestWithContext(WithPrincipal(ctx, person), http.MethodGet, "/api/projects/proj-1/"+tc.path, nil)
		allowed, err := PersonAuthorizer{Store: st}.Authorize(req)
		if got := allowed && err == nil; got != tc.want {
			t.Errorf("%s reads %s: %v (%v), want %v", tc.role, tc.path, got, err, tc.want)
		}
	}
}
