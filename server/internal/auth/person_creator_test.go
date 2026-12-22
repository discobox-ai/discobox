package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A discobox a person created follows that person: it is refused once they no
// longer hold project_member, and what it holds open is held to their role.
func TestADiscoboxFollowsTheRoleOfThePersonWhoCreatedIt(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	person := PersonUserID("https://issuer.example", "person")
	sandbox := &model.Sandbox{ID: "sbx-persons-own", Name: "own", DiscoboxAPI: true, ProjectID: "proj-1", PoolID: "pool-1", CreatedByUserID: person}
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: person, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	// A project keeps an admin, so one other holds the role throughout.
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: PersonUserID("https://issuer.example", "other"), Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	caller := Principal{Type: PrincipalTypeSandbox, SandboxID: sandbox.ID, ProjectID: "proj-1", UserID: person}
	call := func() (int, *http.Request) {
		r := httptest.NewRequestWithContext(WithPrincipal(ctx, caller), http.MethodGet, "/api/projects/proj-1/events", nil)
		_, err := SandboxRoleAuthorizer{Store: st}.Authorize(r)
		if err == nil {
			return http.StatusOK, r
		}
		var status interface{ StatusCode() int }
		if as, ok := err.(interface{ StatusCode() int }); ok {
			status = as
			return status.StatusCode(), r
		}
		t.Fatalf("error %v carries no status", err)
		return 0, r
	}

	got, r := call()
	if got != http.StatusOK {
		t.Fatalf("a project_admin's discobox = %d, want 200", got)
	}
	// What it holds open is filtered by the creator's role, and ends with it.
	subject, ok := heldSubjectFromContext(r.Context())
	if !ok || subject.UserID != person || subject.FilteredBy != model.ProjectRoleAdmin {
		t.Fatalf("held subject = %+v, %v, want the creator's, filtered by project_admin", subject, ok)
	}

	if _, err := st.SetProjectMember(ctx, "proj-1", person, model.ProjectRoleView); err != nil {
		t.Fatal(err)
	}
	if got, _ := call(); got != http.StatusForbidden {
		t.Fatalf("the discobox of a person demoted to project_view = %d, want 403", got)
	}
	if _, err := st.SetProjectMember(ctx, "proj-1", person, model.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}
	if got, r := call(); got != http.StatusOK {
		t.Fatalf("a project_member's discobox = %d, want 200", got)
	} else if subject, _ := heldSubjectFromContext(r.Context()); subject.FilteredBy != model.ProjectRoleMember {
		t.Fatalf("the stream's filter = %q, want project_member", subject.FilteredBy)
	}
	if err := st.RemoveProjectMember(ctx, "proj-1", person); err != nil {
		t.Fatal(err)
	}
	if got, _ := call(); got != http.StatusForbidden {
		t.Fatalf("the discobox of a person removed from the project = %d, want 403", got)
	}
}
