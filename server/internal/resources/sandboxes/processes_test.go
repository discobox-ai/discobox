package sandboxes

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A sandbox's processes are asked of its pool's agent, as an observe, so the
// read starts nothing. What the agent cannot give is an error of its own kind,
// and never an empty list (ADR 27-01-01-163 §2).
func TestSandboxProcessesAreReadFromThePoolAgent(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	var answer http.HandlerFunc
	var path string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		answer(w, r)
	}))
	defer agent.Close()
	provider.agent = agent.URL

	answer = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"sandboxId":"sb-1","observedAt":"2027-01-01T12:00:00Z","windowSeconds":30,"processes":[{"pid":7,"command":"go","cpuUsec":1,"virtualBytes":2,"residentBytes":3}]}`))
	}
	processes, err := service.SandboxProcesses(metaCaller(), "project-1", "sb-1")
	if err != nil || processes.SandboxId != "sb-1" || processes.WindowSeconds.Or(0) != 30 || len(processes.Processes) != 1 || processes.Processes[0].Command != "go" {
		t.Fatalf("processes = %+v, %v", processes, err)
	}
	if path != "/api/project/project-1/pool/pool-1/sandboxes/sb-1/processes" {
		t.Errorf("asked %s", path)
	}
	if !slices.Equal(provider.scopes, []string{poolagentauth.ScopeProcessRead}) || provider.use != sandbox.UseObserve {
		t.Errorf("asked with %v as %v, want process:read as an observe", provider.scopes, provider.use)
	}

	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		status int
		says   string
	}{
		"a sandbox the agent finds not running, by its own state": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(poolapimodel.SandboxNotRunningHeader, "stopped")
			w.WriteHeader(http.StatusConflict)
		}, http.StatusConflict, "is still starting"},
		"an agent from before the route": {http.NotFound, http.StatusConflict, "too old"},
		"an agent that refuses": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"detail":"the token is for another sandbox"}`))
		}, http.StatusForbidden, "the token is for another sandbox"},
		"an answer that is no list": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}, http.StatusBadGateway, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			answer = tc.answer
			processes, err := service.SandboxProcesses(metaCaller(), "project-1", "sb-1")
			wantStatus(t, err, tc.status, tc.says)
			if processes != nil {
				t.Errorf("processes = %+v beside an error", processes)
			}
		})
	}
}

// A pool that is not reached, or does not answer, in the time the read allows
// is a 503 that names it, as on the reads of a whole pool.
func TestSandboxProcessesNameAPoolThatTookTooLong(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	agent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer agent.Close()
	provider.agent = agent.URL
	timeout := sandboxProcessesTimeout
	sandboxProcessesTimeout = 100 * time.Millisecond
	defer func() { sandboxProcessesTimeout = timeout }()
	for name, unreached := range map[string]bool{"not reached": true, "does not answer": false} {
		t.Run(name, func(t *testing.T) {
			provider.unreached.Store(unreached)
			_, err := service.SandboxProcesses(metaCaller(), "project-1", "sb-1")
			wantStatus(t, err, http.StatusServiceUnavailable, "pool pool-1 did not answer within 100ms")
		})
	}
}

// A sandbox or a workload is refused before its pool is asked, whatever its
// scopes, since a command line can hold a secret (§4).
func TestSandboxProcessesRefuseAProgram(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	agent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the pool was asked") }))
	defer agent.Close()
	provider.agent = agent.URL
	for _, principalType := range []string{auth.PrincipalTypeSandbox, auth.PrincipalTypeWorkload} {
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: principalType, SandboxID: "sb-lead", ProjectID: "project-1", UserID: "user-1", Scopes: []string{auth.ScopeAll}})
		_, err := service.SandboxProcesses(ctx, "project-1", "sb-1")
		wantStatus(t, err, http.StatusForbidden, "")
	}
}
