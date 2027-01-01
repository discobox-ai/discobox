package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkloadRoleRequiresOwnership(t *testing.T) {
	authorizer := WorkloadRoleAuthorizer{Store: roleStore(t)}
	for _, route := range workloadRole {
		if !strings.HasPrefix(route.path, "sandboxes/*") {
			continue
		}
		t.Run(route.method+"/"+route.path, func(t *testing.T) {
			if !route.owned {
				t.Fatal("sandbox subroute has no ownership check")
			}
			for _, owner := range []string{"user-1", "oidc:other"} {
				path := strings.Replace(route.path, "*", "sbx-persons", 1)
				path = strings.ReplaceAll(path, "**", "nested/path")
				path = strings.ReplaceAll(path, "*", "resource")
				if route.service != "" {
					path += "?service=" + route.service
				}
				method := route.method
				if method == anyMethod {
					method = http.MethodGet
				}
				ctx := WithPrincipal(t.Context(), Principal{Type: PrincipalTypeWorkload, UserID: owner, ProjectID: "proj-1"})
				req := httptest.NewRequestWithContext(ctx, method, "/api/projects/default/"+path, nil)
				allowed, err := authorizer.Authorize(req)
				if owner == "user-1" && (!allowed || err != nil) {
					t.Fatalf("owner denied: %v", err)
				}
				if owner != "user-1" && (allowed || err == nil) {
					t.Fatalf("other creator was not denied: allowed = %v, err = %v", allowed, err)
				}
			}
		})
	}
}

// A workload protects a sandbox it created but never clears protection,
// which is a person's alone (ADR 26-12-21-993 §3).
func TestWorkloadRoleCannotClearProtection(t *testing.T) {
	authorizer := WorkloadRoleAuthorizer{Store: roleStore(t)}
	for _, tc := range []struct {
		path    string
		allowed bool
	}{
		{"sandboxes/sbx-persons/protect", true},
		{"sandboxes/sbx-persons/unprotect", false},
	} {
		ctx := WithPrincipal(t.Context(), Principal{Type: PrincipalTypeWorkload, UserID: "user-1", ProjectID: "proj-1"})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/projects/default/"+tc.path, nil)
		allowed, err := authorizer.Authorize(req)
		if allowed != tc.allowed {
			t.Errorf("%s: allowed = %v (err %v), want %v", tc.path, allowed, err, tc.allowed)
		}
	}
}

// A workload reads no processes, of its own sandboxes or of a pool, and no
// pool's snapshots (ADR 27-01-01-163 §4).
func TestWorkloadRoleReadsNoProcessesOrSnapshots(t *testing.T) {
	authorizer := WorkloadRoleAuthorizer{Store: roleStore(t)}
	for _, path := range []string{"sandboxes/sbx-persons/processes", "pools/pool-1/processes", "pools/pool-1/snapshots"} {
		ctx := WithPrincipal(t.Context(), Principal{Type: PrincipalTypeWorkload, UserID: "user-1", ProjectID: "proj-1"})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/projects/default/"+path, nil)
		if allowed, err := authorizer.Authorize(req); allowed || err == nil {
			t.Errorf("%s: allowed = %v, err = %v, want it refused", path, allowed, err)
		}
	}
}
