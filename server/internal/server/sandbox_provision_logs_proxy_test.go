package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// The provisioning log reaches a running sandbox's agent with exec:read, as
// an inspect, which never starts one (ADR 26-11-25-752 §5).
func TestProvisionLogsReachARunningSandbox(t *testing.T) {
	router, stubs, reached := inventoryReadFixture(t, model.SandboxRuntimeStateRunning, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/sandboxes/sandbox-1/provision/logs") {
			http.Error(w, "wrong route "+r.Method+" "+r.URL.Path, http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: status\ndata: {}\n\n"))
	})
	resp := getProvisionLogs(router)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "event: status") {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if *reached != 1 {
		t.Fatalf("pool reached %d times", *reached)
	}
	if !slices.Equal(stubs.sandboxScopes, []string{poolagentauth.ScopeExecRead}) {
		t.Fatalf("scopes = %v", stubs.sandboxScopes)
	}
	if !slices.Equal(stubs.sandboxUses, []services.SandboxUse{services.SandboxInspect}) {
		t.Fatalf("uses = %+v; want an inspect, which never starts a sandbox", stubs.sandboxUses)
	}
}

// A sandbox that is not running is refused with a conflict: starting it
// would begin a run that writes the log asked for.
func TestProvisionLogsRefuseASandboxThatIsNotRunning(t *testing.T) {
	router, stubs, reached := inventoryReadFixture(t, model.SandboxRuntimeStateStopped, notRunningAnswer)
	resp := getProvisionLogs(router)
	if *reached != 1 {
		t.Fatalf("pool reached %d times", *reached)
	}
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "is not running") {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if len(stubs.inventoryReads) != 0 {
		t.Fatal("answered from the inventory")
	}
}

// getProvisionLogs reads the route at its own path: it has no legacy
// spelling under /api.
func getProvisionLogs(router http.Handler) *httptest.ResponseRecorder {
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, scopedUserRequest(context.Background(), http.MethodGet, "/projects/"+testDefaultProjectID+"/sandboxes/sandbox-1/agent/provision/logs", nil, poolagentauth.ScopeExecRead))
	return resp
}
