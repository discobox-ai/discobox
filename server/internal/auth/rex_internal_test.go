package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A project's Rex endpoint is its members' alone, on its control and its data
// connections both, as the project's API is; "default" names the caller's
// default project there too; and no discobox reaches it, as no role route
// names it (ADR 26-12-08-817 §9).
func TestARexEndpointIsItsProjectsMembersAlone(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDefaultProjectForUser(ctx, "user-1", "proj-1"); err != nil {
		t.Fatal(err)
	}
	member := Principal{Type: PrincipalTypeUser, UserID: "user-1"}
	outsider := Principal{Type: PrincipalTypeUser, UserID: "user-2"}
	for _, tc := range []struct {
		name     string
		caller   Principal
		path     string
		want     int
		wantPath string
	}{
		{"a member's control", member, "/rex/proj-1/api/control", http.StatusNoContent, "/rex/proj-1/api/control"},
		{"a member's data", member, "/rex/proj-1/api/data", http.StatusNoContent, "/rex/proj-1/api/data"},
		{"a member's default project", member, "/rex/default/api/control", http.StatusNoContent, "/rex/proj-1/api/control"},
		{"another project's control", member, "/rex/proj-2/api/control", http.StatusForbidden, ""},
		{"an outsider's control", outsider, "/rex/proj-1/api/control", http.StatusForbidden, ""},
		{"an outsider's data", outsider, "/rex/proj-1/api/data", http.StatusForbidden, ""},
		{"a discobox of the project", roleLead, "/rex/proj-1/api/control", http.StatusForbidden, ""},
		{"a discobox's default project", roleLead, "/rex/default/api/data", http.StatusForbidden, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			handler := Authorization(
				SandboxRoleAuthorizer{Store: st},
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
