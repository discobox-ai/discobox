package server

import (
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/service"
	services "github.com/discobox-ai/discobox/server/internal/services"
	transport "github.com/discobox-ai/discobox/server/internal/transport"
)

// runningReadFixture is a router over one sandbox in the given runtime
// state, whose pool answers every request with poolAnswer.
func runningReadFixture(t *testing.T, runtimeState string, poolAnswer http.HandlerFunc) (http.Handler, *routerTestServices, *int) {
	t.Helper()
	stubs := newRouterTestServices()
	stubs.sandboxes["sandbox-1"] = model.Sandbox{
		ID:              "sandbox-1",
		ProjectID:       testDefaultProjectID,
		CreatedByUserID: service.DefaultUserID,
		Name:            "sandbox",
		PoolID:          "pool-1",
		RuntimeState:    runtimeState,
	}
	reached := new(int)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached++
		poolAnswer(w, r)
	}))
	t.Cleanup(upstream.Close)
	stubs.sandboxLease = transport.NewHTTPClientLeaseWithBaseURLAndAuth(upstream.Client(), upstream.URL, "worker-token", func() {})
	stubs.sandboxLease.ForwardAuthTokenProvider = func(context.Context) (string, error) { return "sandbox-agent-token", nil }
	router, err := NewRouter(services.Services{
		Projects:       stubs,
		HarnessConfigs: stubs,
		Sandboxes:      stubs,
		Providers:      stubs,
		Pools:          stubs,
		Jobs:           stubs,
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	return router, stubs, reached
}

func liveAnswer(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"live":true}`))
}

// The pool agent's refusal of a read of a sandbox it found not running.
func notRunningAnswer(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(poolapimodel.SandboxNotRunningHeader, "stopped")
	http.Error(w, "discobox sandbox-1 is stopped: what is read here is inside it, and reading it does not start it", http.StatusConflict)
}

// runningReadRoutes are the reads only a running sandbox answers.
var runningReadRoutes = []struct{ path, scope string }{
	{"/execs", poolagentauth.ScopeExecRead},
	{"/execs?caller=ssh-key%3Akey_1", poolagentauth.ScopeExecRead},
	{"/execs/exec-1", poolagentauth.ScopeExecRead},
	// An exec named like a route below it is still an exec.
	{"/execs/screen", poolagentauth.ScopeExecRead},
	{"/execs/exec-1/screen", poolagentauth.ScopeExecRead},
	{"/services", poolagentauth.ScopeExecRead},
	{"/services/web", poolagentauth.ScopeExecRead},
	{"/tools", poolagentauth.ScopeExecRead},
	{"/agent/provision/logs", poolagentauth.ScopeExecRead},
	{"/agent/status", poolagentauth.ScopeStatusRead},
	{"/agent/status?only=ports", poolagentauth.ScopeStatusRead},
}

func getSandboxRoute(router http.Handler, method, path string, scopes ...string) *httptest.ResponseRecorder {
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, scopedUserRequest(context.Background(), method, "/api/projects/"+testDefaultProjectID+"/sandboxes/sandbox-1"+path, nil, scopes...))
	return resp
}

// A read of a sandbox its pool agent finds not running is refused, in the JSON
// shape these routes fail in, and never starts it (ADR 26-12-31-025 §6). The
// row's state decides nothing: it can be behind either way.
func TestAReadOfASandboxThatIsNotRunningIsRefused(t *testing.T) {
	for _, tc := range runningReadRoutes {
		t.Run(tc.path, func(t *testing.T) {
			router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateStopped, notRunningAnswer)
			resp := getSandboxRoute(router, http.MethodGet, tc.path, tc.scope)
			if resp.Code != http.StatusConflict || strings.TrimSpace(resp.Body.String()) != `{"error":"discobox sandbox-1 is not running"}` {
				t.Fatalf("status = %d, body = %s; want the server's refusal", resp.Code, resp.Body.String())
			}
			if got := resp.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q", got)
			}
			if *reached != 1 || !slices.Equal(stubs.notRunning, []string{"sandbox-1"}) {
				t.Fatalf("pool reached %d times, refused for %v; want once, for sandbox-1", *reached, stubs.notRunning)
			}
			if !slices.Equal(stubs.sandboxScopes, []string{tc.scope}) {
				t.Fatalf("scopes = %v, want %s", stubs.sandboxScopes, tc.scope)
			}
			if use := stubs.sandboxUses[0].Kind; use != sandbox.UseInspect && use != sandbox.UseObserve {
				t.Fatalf("use = %s, which starts a stopped sandbox", use)
			}
		})
	}
}

// A sandbox that an action has just started is running before its row says
// so. Its reads reach it.
func TestARunningSandboxWhoseRowStillSaysStoppedIsReadLive(t *testing.T) {
	router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateStopped, liveAnswer)
	resp := getSandboxRoute(router, http.MethodGet, "/execs/exec-1", poolagentauth.ScopeExecRead)
	if resp.Code != http.StatusOK || resp.Body.String() != `{"live":true}` {
		t.Fatalf("status = %d, body = %s; want the sandbox's own answer", resp.Code, resp.Body.String())
	}
	if *reached != 1 || len(stubs.notRunning) != 0 {
		t.Fatalf("pool reached %d times, refused %d times", *reached, len(stubs.notRunning))
	}
}

// A sandbox recorded as stopped whose pool cannot be asked is refused the same
// way.
func TestAStoppedSandboxOnAnUnreachablePoolIsRefusedAsNotRunning(t *testing.T) {
	router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateStopped, liveAnswer)
	stubs.poolUnreachable = true
	resp := getSandboxRoute(router, http.MethodGet, "/services", poolagentauth.ScopeExecRead)
	if resp.Code != http.StatusConflict || !slices.Equal(stubs.notRunning, []string{"sandbox-1"}) {
		t.Fatalf("status = %d, refused for %v; want a 409 for sandbox-1", resp.Code, stubs.notRunning)
	}
	if *reached != 0 || stubs.sandboxLeases != 0 {
		t.Fatalf("pool reached %d times, %d leases; want neither", *reached, stubs.sandboxLeases)
	}
}

// A running sandbox answers for itself.
func TestARunningSandboxIsReadLive(t *testing.T) {
	for _, tc := range runningReadRoutes {
		t.Run(tc.path, func(t *testing.T) {
			router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateRunning, liveAnswer)
			resp := getSandboxRoute(router, http.MethodGet, tc.path, tc.scope)
			if resp.Code != http.StatusOK || resp.Body.String() != `{"live":true}` {
				t.Fatalf("status = %d, body = %s; want the sandbox's own answer", resp.Code, resp.Body.String())
			}
			if *reached != 1 || len(stubs.notRunning) != 0 {
				t.Fatalf("pool reached %d times, refused %d times", *reached, len(stubs.notRunning))
			}
		})
	}
}

// Only the marked refusal is replaced. A 409 that means something else — the
// sandbox agent's own, for an exec with no terminal — is the answer.
func TestAConflictThatIsNotTheNotRunningRefusalIsRelayed(t *testing.T) {
	router, stubs, _ := runningReadFixture(t, model.SandboxRuntimeStateRunning, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"sandbox exec has no terminal"}`, http.StatusConflict)
	})
	resp := getSandboxRoute(router, http.MethodGet, "/execs/exec-1/screen", poolagentauth.ScopeExecRead)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "no terminal") {
		t.Fatalf("status = %d, body = %s; want the sandbox agent's conflict relayed", resp.Code, resp.Body.String())
	}
	if len(stubs.notRunning) != 0 {
		t.Fatal("an unmarked conflict was answered as a sandbox that is not running")
	}
}

// Everything that is not one of those reads still reaches the pool of a
// stopped sandbox, which is what starts it.
func TestActionsAndUnboundedReadsStillReachAStoppedSandbox(t *testing.T) {
	for _, tc := range []struct{ method, path, scope string }{
		{http.MethodPost, "/execs", poolagentauth.ScopeExecWrite},
		{http.MethodDelete, "/execs/exec-1", poolagentauth.ScopeExecWrite},
		{http.MethodPost, "/execs/exec-1/input", poolagentauth.ScopeExecWrite},
		{http.MethodPost, "/execs/exec-1/start", poolagentauth.ScopeExecWrite},
		{http.MethodPost, "/services/web/start", poolagentauth.ScopeExecWrite},
		{http.MethodGet, "/execs/exec-1/logs", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/execs/exec-1/events", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/execs/exec-1/resources", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/execs/exec-1/resources/history", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/services/web/logs", poolagentauth.ScopeExecRead},
		{http.MethodPost, "/execs/exec-1/wait", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/exec-events", poolagentauth.ScopeExecRead},
		{http.MethodGet, "/harness-hooks", poolagentauth.ScopeExecRead},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateStopped, liveAnswer)
			resp := getSandboxRoute(router, tc.method, tc.path, tc.scope)
			if resp.Code != http.StatusOK || *reached != 1 {
				t.Fatalf("status = %d, pool reached %d times; want it proxied", resp.Code, *reached)
			}
			if len(stubs.notRunning) != 0 {
				t.Fatalf("refused for %v", stubs.notRunning)
			}
		})
	}
}

// The watch on a sandbox's execs and hooks is an observe, read with
// exec:read: it never starts a stopped sandbox, and the pool agent's refusal of
// one not running reaches the client as the conflict it is.
func TestTheWatchIsAnObserveAStoppedSandboxRefuses(t *testing.T) {
	router, stubs, reached := runningReadFixture(t, model.SandboxRuntimeStateStopped, notRunningAnswer)
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, scopedUserRequest(context.Background(), http.MethodGet,
		"/projects/"+testDefaultProjectID+"/sandboxes/sandbox-1/agent/watch", nil, poolagentauth.ScopeExecRead))
	if resp.Code != http.StatusConflict || *reached != 1 {
		t.Fatalf("status = %d, pool reached %d times; want the pool's 409 handed on", resp.Code, *reached)
	}
	if len(stubs.sandboxUses) != 1 || stubs.sandboxUses[0] != services.SandboxObserve {
		t.Fatalf("acquired as %+v, want an observe", stubs.sandboxUses)
	}
	if len(stubs.sandboxScopes) != 1 || stubs.sandboxScopes[0] != poolagentauth.ScopeExecRead {
		t.Fatalf("scopes = %v, want exec:read", stubs.sandboxScopes)
	}
	if len(stubs.notRunning) != 0 {
		t.Fatalf("refused for %v", stubs.notRunning)
	}
}

// A sandbox or a workload is sent a status without its resources, which hold
// the processes of the sandbox it is of: a command line can hold a secret (ADR
// 27-01-01-163 §4). Everything else is sent as the sandbox wrote it, a member
// this server does not know included. A person is sent all of it.
func TestAStatusIsSentToAProgramWithoutItsResources(t *testing.T) {
	const status = `{"future":{"n":12345678901234567890},"ports":[{"port":8080}],"resources":{"processes":[{"cmdline":"curl -H secret"}]}}`
	const without = `{"future":{"n":12345678901234567890},"ports":[{"port":8080}]}`
	gzipped := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				_, _ = w.Write([]byte(body))
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			zip := gzip.NewWriter(w)
			_, _ = zip.Write([]byte(body))
			_ = zip.Close()
		}
	}
	read := func(t *testing.T, principalType string, answer string) *httptest.ResponseRecorder {
		t.Helper()
		router, _, _ := runningReadFixture(t, model.SandboxRuntimeStateRunning, gzipped(answer))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/projects/"+testDefaultProjectID+"/sandboxes/sandbox-1/agent/status", nil)
		if principalType != auth.PrincipalTypeUser {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			Type: principalType, SandboxID: "sandbox-lead", ProjectID: testDefaultProjectID, UserID: service.DefaultUserID, Scopes: []string{poolagentauth.ScopeStatusRead},
		})))
		return resp
	}
	for _, program := range []string{auth.PrincipalTypeSandbox, auth.PrincipalTypeWorkload} {
		if resp := read(t, program, status); resp.Code != http.StatusOK || resp.Body.String() != without || resp.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: %d %q (%s), want %s", program, resp.Code, resp.Body, resp.Header().Get("Content-Encoding"), without)
		}
		if resp := read(t, program, strings.Replace(status, `"resources"`, `"Resources"`, 1)); strings.Contains(resp.Body.String(), "secret") {
			t.Errorf("%s was sent resources spelled another way: %s", program, resp.Body)
		}
		// One that cannot be read is not handed on.
		if resp := read(t, program, status+"trailing"); resp.Code < 500 || strings.Contains(resp.Body.String(), "secret") {
			t.Errorf("%s: an unreadable status = %d %s, want an error", program, resp.Code, resp.Body)
		}
	}
	if resp := read(t, auth.PrincipalTypeUser, status); resp.Code != http.StatusOK || resp.Body.String() != status {
		t.Errorf("a person: %d %s, want the status whole", resp.Code, resp.Body)
	}
}
