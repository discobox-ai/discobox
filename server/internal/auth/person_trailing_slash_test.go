package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A member loads a port's root through the project's port proxy, and a
// trailing slash reaches no route that is not a proxy of its whole path.
func TestAPersonAuthorizesATrailingSlashOnlyOnARouteThatProxiesItsPath(t *testing.T) {
	st := roleStore(t)
	ctx := context.Background()
	const issuer = "https://issuer.example"
	person := PersonUserID(issuer, "person")
	if _, err := st.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: "proj-1", UserID: person, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	authorize := func(method, path string) error {
		req := httptest.NewRequestWithContext(WithPrincipal(ctx, Principal{Type: PrincipalTypePerson, UserID: person}), method, path, nil)
		_, err := PersonAuthorizer{Store: st}.Authorize(req)
		return err
	}
	for _, path := range []string{
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000/",
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000/a/b/",
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000/a",
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000",
	} {
		if err := authorize(http.MethodGet, path); err != nil && !isNotOwned(err) {
			t.Errorf("GET %s: %v", path, err)
		}
	}
	for _, path := range []string{
		"/api/projects/proj-1/",
		"/api/projects/proj-1/sandboxes/",
		"/api/projects/proj-1/sandboxes/sbx-1/",
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000//",
		"/api/projects/proj-1/sandboxes/sbx-1/http//3000/",
		"/api/projects/proj-1/sandboxes/sbx-1/http/3000/../",
	} {
		if err := authorize(http.MethodGet, path); err == nil {
			t.Errorf("GET %s was authorized", path)
		}
	}
}

// isNotOwned is a refusal that comes after the route matched: the sandbox is
// not in this test's database, so it is not the person's.
func isNotOwned(err error) bool {
	var status interface{ StatusCode() int }
	if as, ok := err.(interface{ StatusCode() int }); ok {
		status = as
	}
	return status != nil && status.StatusCode() == http.StatusNotFound
}
