package services

import (
	"net/url"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// Below project_admin, another creator's discobox is read without what may
// carry a credential or its program's output.
func TestASandboxIsReadWithoutItsCredentialsBelowAdmin(t *testing.T) {
	remote, err := url.Parse("https://user:secret@git.example/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	sandbox := serverapi.Sandbox{Name: serverapi.NewOptString("box"), DisplayName: "box: reading the token"}
	sandbox.Config.Source = serverapi.NewOptGitSource(serverapi.GitSource{URL: serverapi.NewOptURI(*remote), UpstreamUrl: serverapi.NewOptString("https://user:secret@up.example/repo.git")})
	ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: model.ProjectRoleMember})

	redactSandbox(ctx, model.PersonUserPrefix+"a:other", &sandbox)

	source := sandbox.Config.Source.Value
	if got := source.URL.Value; got.User != nil {
		t.Errorf("source URL = %s, want no userinfo", got.String())
	}
	if got, want := source.UpstreamUrl.Value, "https://up.example/repo.git"; got != want {
		t.Errorf("upstream URL = %q, want %q", got, want)
	}
	if sandbox.DisplayName != "box" {
		t.Errorf("display name = %q, want the name alone", sandbox.DisplayName)
	}

	gw := model.ProjectGateway{}
	gw.RequestHeaders.Set = []gateway.Header{{Name: "Authorization", Value: "Bearer secret"}}
	stored := gw.RequestHeaders.Set
	RedactGateway(ctx, &gw)
	if gw.RequestHeaders.Set[0].Value != "" || gw.RequestHeaders.Set[0].Name != "Authorization" || stored[0].Value == "" {
		t.Errorf("redacted headers = %+v, stored %+v", gw.RequestHeaders.Set, stored)
	}
}

func TestANameHoldsNothingATerminalActsOn(t *testing.T) {
	for _, name := range []string{"team", "équipe 2", "チーム"} {
		if err := CheckName("project", name); err != nil {
			t.Errorf("CheckName(%q) = %v", name, err)
		}
	}
	for _, name := range []string{"a\x1b[2J", "a\nb", "a\u202eb", "a\u200bb"} {
		if err := CheckName("project", name); err == nil {
			t.Errorf("CheckName(%q) was accepted", name)
		}
	}
}

// Below project_member a harness config is read with the names of its
// environment variables, the bundle's and a person's, and none of the values.
func TestAViewerReadsNoHarnessEnvironmentValues(t *testing.T) {
	config := &model.HarnessConfig{Env: map[string]string{"A": "bundle"}, EnvOverrides: map[string]string{"B": "set by a person"}}
	for role, hidden := range map[string]bool{model.ProjectRoleView: true, model.ProjectRoleMember: false} {
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: role})
		got := HarnessConfigFor(ctx, config)
		if value, ok := got.EnvOverrides["B"]; !ok || (value == "") != hidden {
			t.Errorf("%s: envOverrides = %v", role, got.EnvOverrides)
		}
		if value, ok := got.Env["A"]; !ok || (value == "") != hidden {
			t.Errorf("%s: env = %v", role, got.Env)
		}
	}
	if config.EnvOverrides["B"] == "" {
		t.Error("the stored config was changed")
	}
}
