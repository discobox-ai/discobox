package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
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
			Source: apigen.NewOptGitSource(apigen.GitSource{
				Kind:        apigen.GitSourceKind("git"),
				UpstreamUrl: apigen.NewOptString("https://example.com/web.git"),
				Destination: apigen.NewOptGitSourceDestination(apigen.GitSourceDestination{Directory: apigen.NewOptString("web")}),
			}),
			User: apigen.NewOptSandboxUser(apigen.SandboxUser{Name: apigen.NewOptString("dev"), UID: apigen.NewOptInt64(1000)}),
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

// The member's create is checked at every depth: a field the shape does not
// list is refused inside a nested object, a list of them, or a map of them,
// as at the top.
func TestMemberCreateRefusesAnUnlistedFieldAtAnyDepth(t *testing.T) {
	for _, body := range []string{
		`{"poolId":"p","sandboxClass":"x"}`,
		`{"config":{"egress":{"allow":["any.example"]}}}`,
		`{"config":{"source":{"kind":"git","credentialRef":"admin-token"}}}`,
		`{"config":{"source":{"checkout":{"commit":"abc","token":"t"}}}}`,
		`{"config":{"sourceCodeReferences":{"lib":{"kind":"git","credentialRef":"t"}}}}`,
		`{"config":{"skills":{"s":{"skill":"x","files":[{"path":"a","mode":"setuid"}]}}}}`,
		`{"config":{"skillsSources":[{"source":"x","token":"t"}]}}`,
		`{"config":{"user":{"name":"dev","sudo":true}}}`,
		`{"origin":{"hostId":"h","trusted":true}}`,
	} {
		if ok, err := memberAllows(memberCreate, json.RawMessage(body)); err != nil || ok {
			t.Errorf("%s: allowed = %v, %v; want refused", body, ok, err)
		}
	}
	if ok, err := memberAllows(memberCreate, json.RawMessage(`{"config":{"env":{"ANY_NAME":"v"},"tags":{"t":"v"},"features":{"docker":{"enabled":true}},"sourceCodeReferences":{"lib":{"kind":"git","slug":"lib"}}}}`)); err != nil || !ok {
		t.Errorf("free-named maps of listed values: allowed = %v, %v; want allowed", ok, err)
	}
}

// Every field of the create body, at every depth, is either in the member's
// shape or one of the fields it deliberately leaves out. A field added to the
// create, or to a type it nests, fails this until someone decides whether a
// member may set it.
func TestMemberCreateShapeClassifiesEveryField(t *testing.T) {
	refused := map[string]bool{"config.egress": true, "config.followedSkills": true}
	// Listed, but refused unless empty by refuseMemberAuthority itself, so
	// what is inside them is never a member's.
	heldEmpty := map[string]bool{"bindings": true, "config.secrets": true}
	var walk func(path string, typ reflect.Type, shape any)
	walk = func(path string, typ reflect.Type, shape any) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
			typ = typ.Elem()
		}
		if typ.Kind() == reflect.Struct && strings.HasPrefix(typ.Name(), "Opt") {
			if value, ok := typ.FieldByName("Value"); ok {
				walk(path, value.Type, shape)
				return
			}
		}
		if typ.Kind() == reflect.Map {
			if mapOf, ok := shape.(memberMapOf); ok {
				walk(path+".*", typ.Elem(), mapOf.value)
				return
			}
			if typ.Elem().Kind() == reflect.Struct && typ.Elem().PkgPath() == typ.PkgPath() && typ.Elem().NumField() > 0 {
				t.Errorf("%s: a map of %s, which the shape does not give fields", path, typ.Elem().Name())
			}
			return
		}
		if typ.Kind() != reflect.Struct || typ.PkgPath() != reflect.TypeOf(apigen.CreateSandboxBody{}).PkgPath() {
			return
		}
		fields, ok := shape.(memberShape)
		if !ok {
			if typ.NumField() > 0 && shape == nil && path != "" {
				t.Errorf("%s: an object (%s) the shape treats as a value", path, typ.Name())
			}
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			full := strings.TrimPrefix(path+"."+name, ".")
			inner, listed := fields[name]
			switch {
			case refused[full]:
				if listed {
					t.Errorf("%s: both refused and listed", full)
				}
			case !listed:
				t.Errorf("%s: not classified; list it in memberCreate if a member may set it, or refuse it", full)
			case heldEmpty[full]:
			case inner != nil:
				walk(full, field.Type, inner)
			default:
				walk(full, field.Type, nil)
			}
		}
	}
	walk("", reflect.TypeOf(apigen.CreateSandboxBody{}), memberCreate)
}
