package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type testAuthorizer struct {
	ok    bool
	err   error
	calls *int
}

func (a testAuthorizer) Authorize(*http.Request) (bool, error) {
	(*a.calls)++
	return a.ok, a.err
}

func TestAuthorizationAllowsFirstAuthorizerThatMatches(t *testing.T) {
	firstCalls := 0
	secondCalls := 0
	handler := Authorization(
		testAuthorizer{ok: true, calls: &firstCalls},
		testAuthorizer{ok: true, calls: &secondCalls},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1", nil))

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNoContent)
	}
	if firstCalls != 1 || secondCalls != 0 {
		t.Fatalf("calls = first %d second %d, want first 1 second 0", firstCalls, secondCalls)
	}
}

func TestAuthorizationTriesNextAuthorizerWhenOneDoesNotApply(t *testing.T) {
	firstCalls := 0
	secondCalls := 0
	handler := Authorization(
		testAuthorizer{ok: false, calls: &firstCalls},
		testAuthorizer{ok: true, calls: &secondCalls},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1", nil))

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNoContent)
	}
	if firstCalls != 1 || secondCalls != 1 {
		t.Fatalf("calls = first %d second %d, want first 1 second 1", firstCalls, secondCalls)
	}
}

func TestAuthorizationStopsOnAuthorizerError(t *testing.T) {
	firstCalls := 0
	secondCalls := 0
	handler := Authorization(
		testAuthorizer{err: errors.New("denied"), calls: &firstCalls},
		testAuthorizer{ok: true, calls: &secondCalls},
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1", nil))

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	if firstCalls != 1 || secondCalls != 0 {
		t.Fatalf("calls = first %d second %d, want first 1 second 0", firstCalls, secondCalls)
	}
}

func TestAuthenticatedAuthorizerAllowsOnlyExplicitPaths(t *testing.T) {
	principal := Principal{Type: PrincipalTypeUser, UserID: "user-1"}
	for _, path := range []string{
		"/api/harness-definitions",
		"/api/harness-definitions/example",
		"/api/projects",
		"/api/providers/catalog",
		"/shutdown",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
			req = req.WithContext(WithPrincipal(req.Context(), principal))
			ok, err := (AuthenticatedAuthorizer{}).Authorize(req)
			if err != nil {
				t.Fatalf("authorize: %v", err)
			}
			if !ok {
				t.Fatalf("authorized = false, want true")
			}
		})
	}
}

func TestAuthenticatedAuthorizerDoesNotAuthorizeUnlistedPaths(t *testing.T) {
	principal := Principal{Type: PrincipalTypeUser, UserID: "user-1"}
	for _, path := range []string{
		"/api/projects/project-1",
		"/api/projects/project-1/sandboxes",
		"/api/pool-agent/pool-1/status",
		"/api/workers/worker-1/status",
		"/api/providers",
		"/api/providers/catalog/provider-1",
		"/unknown",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
			req = req.WithContext(WithPrincipal(req.Context(), principal))
			ok, err := (AuthenticatedAuthorizer{}).Authorize(req)
			if err != nil {
				t.Fatalf("authorize: %v", err)
			}
			if ok {
				t.Fatalf("authorized = true, want false")
			}
		})
	}
}

func TestDefaultUserAuthenticatorGrantsAllScopes(t *testing.T) {
	principal, ok, err := (DefaultUserAuthenticator{UserID: "user-1"}).Authenticate(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects", nil))
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if !ok {
		t.Fatal("authenticate ok = false, want true")
	}
	if principal.Type != PrincipalTypeUser || principal.UserID != "user-1" {
		t.Fatalf("principal = %#v", principal)
	}
	if !principal.HasScope("sandbox:read") || !principal.HasScope("sandbox:write") || !principal.HasScope("sandbox:http") || !principal.HasScope("terminal:read") || !principal.HasScope("terminal:write") || !principal.HasScope("exec:read") || !principal.HasScope("exec:write") {
		t.Fatalf("default principal scopes = %#v, want all scopes", principal.Scopes)
	}
}

// SSH's only client is the CLI, so /ssh/connect is for the operator alone.
func TestSSHConnectAuthorizerAdmitsOnlyTheCLIsUser(t *testing.T) {
	for _, tc := range []struct {
		name      string
		principal Principal
		want      bool
	}{
		{"the default user", Principal{Type: PrincipalTypeUser, UserID: "user-default", Scopes: []string{ScopeAll}}, true},
		{"a person", Principal{Type: PrincipalTypePerson, UserID: PersonUserID("https://issuer.example", "priya")}, false},
		{"a workload", Principal{Type: PrincipalTypeWorkload, UserID: "oidc:issuer:job"}, false},
		{"a pool agent", Principal{Type: PrincipalTypePool, PoolID: "pool-1"}, false},
		{"a sandbox", Principal{Type: PrincipalTypeSandbox, SandboxID: "sbx-1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(WithPrincipal(context.Background(), tc.principal), http.MethodGet, SSHConnectPath, nil)
			ok, err := (SSHConnectAuthorizer{}).Authorize(req)
			if ok != tc.want || (err == nil) != tc.want {
				t.Fatalf("Authorize = %v, %v; want admitted %v", ok, err, tc.want)
			}
		})
	}
	other := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects", nil)
	if ok, err := (SSHConnectAuthorizer{}).Authorize(other); ok || err != nil {
		t.Fatalf("Authorize(/projects) = %v, %v; want it not to apply", ok, err)
	}
}

// A request carrying Discobot's removed header is refused before any
// authenticator sees it, whatever the header's value and whatever other
// credential the request has. The public paths still answer.
func TestTheRemovedDiscobotHeaderIsRefusedBeforeEveryAuthenticator(t *testing.T) {
	served := false
	handler := Authentication(DefaultUserAuthenticator{UserID: "default-user"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served = true
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		name, path string
		header     http.Header
		want       int
	}{
		{"no assertion", "/api/projects", http.Header{}, http.StatusNoContent},
		{"an assertion", "/api/projects", http.Header{"X-Discobot-Assertion": {"v4.public.legacy"}}, http.StatusUnauthorized},
		{"an empty one", "/api/projects", http.Header{"X-Discobot-Assertion": {""}}, http.StatusUnauthorized},
		{"an empty one first", "/api/projects", http.Header{"X-Discobot-Assertion": {"", "v4.public.legacy"}}, http.StatusUnauthorized},
		{"with a bearer", "/api/projects", http.Header{"X-Discobot-Assertion": {"v4.public.legacy"}, "Authorization": {"Bearer token"}}, http.StatusUnauthorized},
		{"on a public path", "/healthz", http.Header{"X-Discobot-Assertion": {"v4.public.legacy"}}, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served = false
			request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tc.path, nil)
			request.Header = tc.header
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.want || served != (tc.want == http.StatusNoContent) {
				t.Fatalf("status = %d, served = %v; want %d", recorder.Code, served, tc.want)
			}
			if tc.want == http.StatusUnauthorized && !strings.Contains(recorder.Body.String(), "Discobot sign-in was removed") {
				t.Fatalf("body = %q, want it to say Discobot sign-in was removed", recorder.Body.String())
			}
		})
	}
}

func TestAuthorizationResolvesOnlyAnEntireDefaultProjectSegment(t *testing.T) {
	for _, tc := range []struct {
		path, rewritten string
		status          int
	}{
		{"/api/projects/default/sandboxes/s/agent/execs/a%2Fb?cursor=%2f", "/api/projects/p/sandboxes/s/agent/execs/a%2Fb?cursor=%2f", http.StatusNoContent},
		{"/api/projects/%64efault/events", "/api/projects/p/events", http.StatusNoContent},
		{"/api/projects/default%2Fextra/events", "", http.StatusForbidden},
	} {
		t.Run(tc.path, func(t *testing.T) {
			calls := 0
			handler := Authorization(testAuthorizer{ok: true, calls: &calls})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != tc.rewritten {
					t.Errorf("dispatch URI = %q, want %q", r.RequestURI, tc.rewritten)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			ctx := context.WithValue(t.Context(), defaultProjectIDContextKey{}, "p")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, tc.path, nil))
			if response.Code != tc.status {
				t.Fatalf("status = %d, want %d", response.Code, tc.status)
			}
		})
	}
}
