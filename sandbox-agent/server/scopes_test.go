package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// getAsPool makes a request as the control plane does, with a bearer token.
func getAsPool(t *testing.T, router http.Handler, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(resp, req)
	return resp
}

// A service is an exec and the tool list says how to start one, so neither
// answers a token that could not read or write an exec — the status poll's
// above all, which the pool holds for every sandbox it hosts.
func TestServicesAndToolsAreGatedLikeExecs(t *testing.T) {
	publicKey, signToken := sandboxAgentTestSigner(t)
	router, err := NewRouter(testConfig(t, publicKey))
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	base := "/api/projects/project-1/sandboxes/sandbox-1"
	do := func(method, path string, scopes ...string) int {
		t.Helper()
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), method, base+path, nil)
		req.Header.Set("Authorization", "Bearer "+signToken("project-1", "sandbox-1", "worker-1", scopes...))
		router.ServeHTTP(resp, req)
		return resp.Code
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/services"},
		{http.MethodGet, "/services/web"},
		{http.MethodGet, "/services/web/logs"},
		// Named like the status route, and still a service.
		{http.MethodGet, "/services/status"},
		{http.MethodGet, "/tools"},
	} {
		if code := do(tc.method, tc.path, ScopeStatusRead, ScopeExecWrite); code != http.StatusForbidden {
			t.Errorf("%s %s without exec:read = %d, want 403", tc.method, tc.path, code)
		}
		if code := do(tc.method, tc.path, ScopeExecRead); code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Errorf("%s %s with exec:read = %d, want it let through", tc.method, tc.path, code)
		}
	}
	for _, action := range []string{"start", "stop", "restart"} {
		if code := do(http.MethodPost, "/services/web/"+action, ScopeStatusRead, ScopeExecRead); code != http.StatusForbidden {
			t.Errorf("POST service %s without exec:write = %d, want 403", action, code)
		}
	}
	// An exec named like one of these routes is still an exec.
	for _, id := range []string{"tools", "services"} {
		if code := do(http.MethodDelete, "/execs/"+id, ScopeStatusRead, ScopeExecRead); code != http.StatusForbidden {
			t.Errorf("DELETE exec %q without exec:write = %d, want 403", id, code)
		}
	}
}
