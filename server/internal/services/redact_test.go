package services

import (
	"net/url"
	"strings"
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
		if got := PrintableName(name); got != name {
			t.Errorf("PrintableName(%q) = %q, want it unchanged", name, got)
		}
	}
	for _, name := range []string{"a\x1b[2J", "a\nb", "a\u202eb", "a\u200bb"} {
		if err := CheckName("project", name); err == nil {
			t.Errorf("CheckName(%q) was accepted", name)
		}
		if err := CheckName("project", PrintableName(name)); err != nil {
			t.Errorf("CheckName(PrintableName(%q)) = %v", name, err)
		}
	}
}

// The API holds a name to 200 characters, and an escape is longer than what it
// stands for.
func TestACopiedNameFitsTheAPIsLimit(t *testing.T) {
	for name, want := range map[string]string{
		"Bad\x1bName":                           `Bad\x1bName`,
		strings.Repeat("é", 200):                strings.Repeat("é", 200),
		strings.Repeat("a", 196) + "\x1b":       strings.Repeat("a", 196) + `\x1b`,
		strings.Repeat("a", 197) + "\x1b" + "b": strings.Repeat("a", 197),
	} {
		got := CopiedName(name)
		if got != want {
			t.Errorf("CopiedName(%q) = %q, want %q", name, got, want)
		}
		if err := CheckName("pool", got); err != nil {
			t.Errorf("CheckName(%q) = %v", got, err)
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

// Below project_member a discobox's failure text is replaced by a fixed
// message, the one that reads as a failure still; a member and above read the
// text, and a discobox that has not failed reads as it did.
func TestAViewerReadsAFixedFailureMessage(t *testing.T) {
	failed := func() serverapi.Sandbox {
		var sandbox serverapi.Sandbox
		sandbox.Runtime.ErrorMessage = serverapi.NewOptString("apply: stderr with a token")
		sandbox.Runtime.DeleteError = serverapi.NewOptString("remove: stderr with a path")
		sandbox.Runtime.AutomaticRepair = serverapi.NewOptSandboxAutomaticRepair(serverapi.SandboxAutomaticRepair{Trigger: "ssh", Failure: serverapi.NewOptString("start: stderr with a key")})
		return sandbox
	}
	for role, hidden := range map[string]bool{model.ProjectRoleView: true, model.ProjectRoleMember: false, model.ProjectRoleAdmin: false} {
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: role})
		sandbox := failed()
		redactSandbox(ctx, model.PersonUserPrefix+"a:b", &sandbox)
		wantError, wantDelete := "apply: stderr with a token", "remove: stderr with a path"
		if hidden {
			wantError, wantDelete = FailureTextWithheld, FailureTextWithheld
		}
		if got := sandbox.Runtime.ErrorMessage.Or(""); got != wantError {
			t.Errorf("%s: errorMessage = %q, want %q", role, got, wantError)
		}
		wantRepair := "start: stderr with a key"
		if hidden {
			wantRepair = FailureTextWithheld
		}
		if got := sandbox.Runtime.AutomaticRepair.Value.Failure.Or(""); got != wantRepair || sandbox.Runtime.AutomaticRepair.Value.Trigger != "ssh" {
			t.Errorf("%s: automaticRepair = %+v, want failure %q", role, sandbox.Runtime.AutomaticRepair.Value, wantRepair)
		}
		if got := sandbox.Runtime.DeleteError.Or(""); got != wantDelete {
			t.Errorf("%s: deleteError = %q, want %q", role, got, wantDelete)
		}
	}
	ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: model.ProjectRoleView})
	var healthy serverapi.Sandbox
	redactSandbox(ctx, model.PersonUserPrefix+"a:other", &healthy)
	if healthy.Runtime.ErrorMessage.IsSet() || healthy.Runtime.DeleteError.IsSet() {
		t.Errorf("a discobox with no failure read a message: %+v", healthy.Runtime)
	}
}
