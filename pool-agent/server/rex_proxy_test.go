package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// The box's Rex route is forwarded on attach's scope, told by its whole
// route, and starts a stopped sandbox as attach does (ADR 26-12-08-817 §9).
func TestTheRexRouteIsForwardedAsAttachIs(t *testing.T) {
	const base = "/api/project/p/pool/w/sandboxes/sb_1"
	for _, tc := range []struct {
		method, path, want string
	}{
		{http.MethodGet, "/rex/api/control", ScopeExecWrite},
		{http.MethodGet, "/rex/api/data", ScopeExecWrite},
		{http.MethodPost, "/rex/api/control", ""},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, base+tc.path, nil)
		if got := sandboxAgentRequiredScope(req); got != tc.want {
			t.Errorf("%s %s: scope = %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
	for _, path := range []string{"/rex/api/other", "/rex/api/control/extra", "/execs/rex/api/control"} {
		if rexRoute(base + path) {
			t.Errorf("GET %s is taken for the Rex route", path)
		}
	}
	runtime := &ensureRecorder{err: sandboxruntime.ErrNoContainer}
	router := chi.NewRouter()
	registerSandboxProxyRoutes(router, &sandboxService{runtime: runtime})
	for _, path := range []string{"/rex/api/control", "/rex/api/data"} {
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, markedRequest(t, http.MethodGet, base+path, UseAction))
		if resp.Code == http.StatusNotFound || resp.Code == http.StatusMethodNotAllowed {
			t.Errorf("GET %s: status = %d, the route is not registered", path, resp.Code)
		}
	}
	if runtime.ensured != 2 {
		t.Fatalf("ensured %d times, want each route to start the sandbox", runtime.ensured)
	}
}
