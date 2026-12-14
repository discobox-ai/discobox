package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The box's Rex route reads and types into the box's terminals, and needs
// what attaching to one needs (ADR 26-12-08-817 §9); told by its whole route.
func TestTheRexRouteNeedsAttachsScope(t *testing.T) {
	const base = "/api/projects/project-1/sandboxes/sandbox-1"
	for _, tc := range []struct {
		method, path, want string
	}{
		{http.MethodGet, "/rex/api/control", ScopeExecWrite},
		{http.MethodGet, "/rex/api/data", ScopeExecWrite},
		{http.MethodPost, "/execs/e/attach", ScopeExecWrite},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, base+tc.path, nil)
		if got := requiredRequestScope(req); got != tc.want {
			t.Errorf("%s %s requires %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
	for _, path := range []string{"/rex/api/other", "/rex/api/control/extra", "/execs/rex/api/control"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
		if rexRoute(routedPath(req)) {
			t.Errorf("GET %s is taken for the Rex route", path)
		}
	}
}
