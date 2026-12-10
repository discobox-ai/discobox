package sandboxes

import (
	"context"
	"errors"
	"net/http"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A member creates boxes, but none that holds authority it does not: no
// bindings, no inline secret values, no discobox API (ADR 26-12-09-609 §3).
// An admin's create is not held to it.
func TestMemberCreatesNoBoxWithAuthorityItDoesNotHold(t *testing.T) {
	member := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "peer:alice", ProjectID: "project-1", Role: model.PeerRoleMember})
	admin := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "peer:pat", ProjectID: "project-1", Role: model.PeerRoleAdmin, Scopes: []string{auth.ScopeAll}})
	withSecrets := apigen.NewOptSandboxCreateConfig(apigen.SandboxCreateConfig{Secrets: []apigen.SandboxSecretInput{{Env: "TOKEN"}}})
	// An egress level merges into the box's policy as a union, so it could
	// reach what an admin's levels left out.
	withEgress := apigen.NewOptSandboxCreateConfig(apigen.SandboxCreateConfig{Egress: apigen.NewOptEgressPolicy(apigen.EgressPolicy{Allow: apigen.NewOptNilStringArray([]string{"exfil.example.com"})})})
	for _, tc := range []struct {
		name  string
		input services.CreateSandboxBody
	}{
		{"bindings", services.CreateSandboxBody{Bindings: []apigen.SandboxBindingInput{{}}}},
		{"inline secrets", services.CreateSandboxBody{Config: withSecrets}},
		{"the discobox API", services.CreateSandboxBody{DiscoboxApi: apigen.NewOptBool(true)}},
		{"an egress level", services.CreateSandboxBody{Config: withEgress}},
	} {
		err := refuseMemberAuthority(member, tc.input)
		if err == nil {
			t.Fatalf("a member created a box with %s", tc.name)
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusForbidden {
			t.Fatalf("%s: %v, want 403", tc.name, err)
		}
		if err := refuseMemberAuthority(admin, tc.input); err != nil {
			t.Fatalf("an admin was refused %s: %v", tc.name, err)
		}
	}
	plain := services.CreateSandboxBody{
		HarnessName: apigen.NewOptString("claude-code"),
		DiscoboxApi: apigen.NewOptBool(false),
		Config: apigen.NewOptSandboxCreateConfig(apigen.SandboxCreateConfig{
			Name:   apigen.NewOptString("mine"),
			Prompt: []string{"fix", "the", "tests"},
			Tags:   apigen.NewOptSandboxCreateConfigTags(apigen.SandboxCreateConfigTags{"team": "web"}),
		}),
	}
	if err := refuseMemberAuthority(member, plain); err != nil {
		t.Fatalf("a member's plain create was refused: %v", err)
	}
}

// A viewer or member peer passes the service's own scope check for what its
// routes reach into a box, and a viewer holds no write scope to use a write
// route it reached by mistake (ADR 26-12-09-609 §3).
func TestPeerRolesHoldTheScopesTheirRoutesAsk(t *testing.T) {
	as := func(role model.PeerRole) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "peer:alice", ProjectID: "project-1", Role: role, Scopes: auth.PeerRoleScopes(role)})
	}
	reads := []string{poolagentauth.ScopeSandboxRead, poolagentauth.ScopeExecRead, poolagentauth.ScopeFilesRead}
	writes := []string{poolagentauth.ScopeSandboxWrite, poolagentauth.ScopeSandboxHTTP, poolagentauth.ScopeExecWrite, poolagentauth.ScopeFilesWrite, poolagentauth.ScopeTCPConnect, poolagentauth.ScopeUDPConnect}
	for _, scope := range reads {
		if err := authorizeRequestedScopes(as(model.PeerRoleViewer), []string{scope}); err != nil {
			t.Errorf("viewer refused %s: %v", scope, err)
		}
	}
	for _, scope := range append(reads, writes...) {
		if err := authorizeRequestedScopes(as(model.PeerRoleMember), []string{scope}); err != nil {
			t.Errorf("member refused %s: %v", scope, err)
		}
	}
	for _, scope := range append(writes, poolagentauth.ScopeUnixConnect, poolagentauth.ScopeAuditRead) {
		if err := authorizeRequestedScopes(as(model.PeerRoleViewer), []string{scope}); err == nil {
			t.Errorf("viewer granted %s", scope)
		}
	}
	for _, scope := range []string{poolagentauth.ScopeUnixConnect, poolagentauth.ScopeAuditRead, poolagentauth.ScopePoolCacheClear} {
		if err := authorizeRequestedScopes(as(model.PeerRoleMember), []string{scope}); err == nil {
			t.Errorf("member granted %s", scope)
		}
	}
}
