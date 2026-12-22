package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A workload reads the sign-in states, as it lists harness configs. A
// discobox doesn't: its creates never ask, and answer with a warning (ADR
// 26-12-22-640 §3).
func TestHarnessSignInStatesAreNotADiscoboxs(t *testing.T) {
	const path = "/api/projects/default/harness-sign-in-states"
	checkRole(t, []roleCase{{"read the sign-in states", roleLead, http.MethodGet, path, http.StatusForbidden}})

	ctx := WithPrincipal(t.Context(), Principal{Type: PrincipalTypeWorkload, UserID: "oidc:x:y", ProjectID: "proj-1"})
	allowed, err := WorkloadRoleAuthorizer{Store: roleStore(t)}.Authorize(httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	if err != nil || !allowed {
		t.Fatalf("a workload reading the sign-in states: allowed = %v, %v", allowed, err)
	}
}
