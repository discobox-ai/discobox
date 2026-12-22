package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/auth/discobot"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A project's Rex endpoint is its members' alone, on its control and its data
// connections both, as the project's API is; "default" names the caller's
// default project there too; and no discobox reaches it, as no role route
// names it (ADR 26-12-08-817 §9).
func TestARexEndpointIsItsProjectsMembersAlone(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: "user-1", Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDefaultProjectForUser(ctx, "user-1", "proj-1", nil); err != nil {
		t.Fatal(err)
	}
	member := Principal{Type: PrincipalTypeUser, UserID: "user-1"}
	operator := Principal{Type: PrincipalTypeUser, UserID: "user-2"}
	outsider := Principal{Type: PrincipalTypePerson, UserID: PersonUserID("https://issuer.example", "outsider")}
	for _, tc := range []struct {
		name     string
		caller   Principal
		path     string
		want     int
		wantPath string
	}{
		{"a member's control", member, "/api/rex/proj-1/api/control", http.StatusNoContent, "/api/rex/proj-1/api/control"},
		{"a member's data", member, "/api/rex/proj-1/api/data", http.StatusNoContent, "/api/rex/proj-1/api/data"},
		{"a member's default project", member, "/api/rex/default/api/control", http.StatusNoContent, "/api/rex/proj-1/api/control"},
		{"another project's control", member, "/api/rex/proj-2/api/control", http.StatusForbidden, ""},
		{"the operator, no member", operator, "/api/rex/proj-1/api/control", http.StatusNoContent, "/api/rex/proj-1/api/control"},
		{"an outsider's control", outsider, "/api/rex/proj-1/api/control", http.StatusNotFound, ""},
		{"an outsider's data", outsider, "/api/rex/proj-1/api/data", http.StatusNotFound, ""},
		{"a discobox of the project", roleLead, "/api/rex/proj-1/api/control", http.StatusForbidden, ""},
		{"a discobox's default project", roleLead, "/api/rex/default/api/data", http.StatusForbidden, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			handler := Authorization(
				SandboxRoleAuthorizer{Store: st},
				PersonAuthorizer{Store: st},
				ProjectAuthorizer{Store: st},
				AuthenticatedAuthorizer{},
			)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = r.URL.Path
				w.WriteHeader(http.StatusNoContent)
			}))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequestWithContext(WithPrincipal(ctx, tc.caller), http.MethodGet, tc.path, nil))
			if recorder.Code != tc.want || seen != tc.wantPath {
				t.Fatalf("status = %d at %q, want %d at %q", recorder.Code, seen, tc.want, tc.wantPath)
			}
		})
	}
}

// What acts for a Rex client after its connection was admitted asks the
// same question again (Member): a user who left the project, or a discobot
// assertion for another, is refused with Authorize's 403, which the endpoint
// ends the client on.
func TestMembershipIsAskedAgainAsAuthorizeAsks(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: "user-1", Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	authorizer := ProjectAuthorizer{Store: st}
	forbidden := func(err error) bool {
		var status interface{ StatusCode() int }
		return errors.As(err, &status) && status.StatusCode() == http.StatusForbidden
	}
	if err := authorizer.Member(ctx, "proj-1", Principal{Type: PrincipalTypeUser, UserID: "user-1"}); err != nil {
		t.Fatalf("a member: %v", err)
	}
	for name, tc := range map[string]struct {
		project string
		caller  Principal
	}{
		"a person with no role":     {"proj-1", Principal{Type: PrincipalTypePerson, UserID: PersonUserID("https://issuer.example", "outsider")}},
		"an assertion for another":  {"proj-1", Principal{Type: PrincipalTypeUser, UserID: "usr_x", Issuer: discobot.Issuer, ProjectID: "proj-2"}},
		"a discobox of the project": {"proj-1", roleLead},
	} {
		if err := authorizer.Member(ctx, tc.project, tc.caller); !forbidden(err) {
			t.Errorf("%s: %v, want a 403", name, err)
		}
	}
	if err := authorizer.Member(ctx, "proj-1", Principal{Type: PrincipalTypeUser, UserID: "usr_x", Issuer: discobot.Issuer, ProjectID: "proj-1"}); err != nil {
		t.Fatalf("an assertion for the project: %v", err)
	}
	// A project deleted takes its members with it.
	if err := st.CreateProject(ctx, &model.Project{ID: "proj-gone", Name: "gone"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-gone", UserID: "user-1", Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if err := authorizer.Member(ctx, "proj-gone", Principal{Type: PrincipalTypeUser, UserID: "user-1"}); err != nil {
		t.Fatalf("a member: %v", err)
	}
	if err := st.DeleteProject(ctx, "proj-gone"); err != nil {
		t.Fatal(err)
	}
	if err := authorizer.Member(ctx, "proj-gone", Principal{Type: PrincipalTypeUser, UserID: "user-1"}); !forbidden(err) {
		t.Fatalf("a member of a deleted project: %v, want a 403", err)
	}
}
