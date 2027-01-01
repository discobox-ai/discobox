package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/store"
)

type WorkloadRoleAuthorizer struct {
	Store *store.Store
}

var workloadRole = []struct {
	method  string
	path    string
	service string
	owned   bool
}{
	{method: http.MethodGet, path: "sandboxes"},
	{method: http.MethodPost, path: "sandboxes"},
	{method: http.MethodGet, path: "events"},
	{method: http.MethodGet, path: "sandboxes/*", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/git-origins/*/info/refs", service: "git-receive-pack", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/git-receive-pack", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/pin", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/complete-source-push", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/sources/*/pull", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/logs", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/events", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/screen", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/wait", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/input", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/start", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/attach", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/attach", owned: true},
	{method: http.MethodDelete, path: "sandboxes/*/agent/execs/*", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/stat", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/list", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/content", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/archive", owned: true},
	{method: http.MethodPut, path: "sandboxes/*/agent/files/content", owned: true},
	{method: http.MethodPut, path: "sandboxes/*/agent/files/archive", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/mkdir", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/remove", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/move", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/copy", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/metadata", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/start", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/stop", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/restart", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/repair", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/upgrade", owned: true},
	{method: http.MethodDelete, path: "sandboxes/*", owned: true},
	// Protecting a sandbox it created, as it may archive one (ADR
	// 26-12-21-993 §2). Clearing protection is a person's alone (§3).
	{method: http.MethodPost, path: "sandboxes/*/protect", owned: true},
	{method: http.MethodPatch, path: "sandboxes/*/meta", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/services", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/status", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*", owned: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*/logs", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/start", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/stop", owned: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/restart", owned: true},
	{method: anyMethod, path: "sandboxes/*/http/*", owned: true},
	{method: anyMethod, path: "sandboxes/*/http/*/**", owned: true},
	{method: http.MethodGet, path: "skills-sources"},
	{method: http.MethodGet, path: "pools"},
	{method: http.MethodGet, path: "pools/*"},
	{method: http.MethodGet, path: "harness-configs"},
	{method: http.MethodGet, path: "harness-configs/*"},
	{method: http.MethodGet, path: "harness-sign-in-states"},
}

func (a WorkloadRoleAuthorizer) Authorize(r *http.Request) (bool, error) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type != PrincipalTypeWorkload {
		return false, nil
	}
	denied := authorizationError{status: http.StatusForbidden, err: errors.New("workload role permission required")}
	if r.Method == http.MethodGet && r.URL.Path == "/api/providers/catalog" {
		return true, nil
	}
	project, rest, ok := projectRoute(r.URL.Path)
	if !ok || (project != "default" && project != principal.ProjectID) {
		return false, denied
	}
	for _, route := range workloadRole {
		if (route.method != anyMethod && route.method != r.Method) || !matchRolePath(route.path, rest, false) {
			continue
		}
		if route.service != "" && r.URL.Query().Get("service") != route.service {
			continue
		}
		if route.owned {
			sandboxID := strings.Split(rest, "/")[1]
			sandbox, err := a.Store.GetSandbox(r.Context(), principal.ProjectID, sandboxID)
			if errors.Is(err, store.ErrNotFound) || (err == nil && (sandbox.ID != sandboxID || sandbox.CreatedByUserID != principal.UserID)) {
				return false, denied
			}
			if err != nil {
				return false, err
			}
		}
		if project == "default" {
			*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, principal.ProjectID))
		}
		return true, nil
	}
	return false, denied
}
