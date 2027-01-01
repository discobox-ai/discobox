package services

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/go-faster/jx"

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

// A discobox's processes are read by a member of their own and an admin of
// any, and by no discobox or workload, whoever it acts as: a command line can
// hold a secret. Both stored copies go, the report's ranking and an old agent
// status's counters, and the rest of each stays (ADR 27-01-01-163 §4).
func TestStoredProcessesAreReadOnlyByThosePermitted(t *testing.T) {
	const creator = model.PersonUserPrefix + "a:b"
	person := func(userID, role string) auth.Principal {
		return auth.Principal{Type: auth.PrincipalTypePerson, UserID: userID, ProjectRole: role}
	}
	for name, tc := range map[string]struct {
		principal auth.Principal
		want      bool
	}{
		"its creator":                  {person(creator, model.ProjectRoleMember), true},
		"another member":               {person(model.PersonUserPrefix+"a:c", model.ProjectRoleMember), false},
		"a viewer":                     {person(model.PersonUserPrefix+"a:c", model.ProjectRoleView), false},
		"an admin":                     {person(model.PersonUserPrefix+"a:c", model.ProjectRoleAdmin), true},
		"a discobox of its creator's":  {auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sbx-lead", UserID: creator}, false},
		"a workload that created it":   {auth.Principal{Type: auth.PrincipalTypeWorkload, UserID: creator}, false},
		"the server's own credentials": {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var sandbox serverapi.Sandbox
			sandbox.Runtime.Resources = serverapi.NewOptNilSandboxRuntimeResources(serverapi.SandboxRuntimeResources{
				"processCount": jx.Raw(`2`), "processes": jx.Raw(`[{"cmdline":"curl -H secret"}]`),
			})
			sandbox.Runtime.AgentStatus = serverapi.NewOptNilSandboxRuntimeAgentStatus(serverapi.SandboxRuntimeAgentStatus{
				"sessions": jx.Raw(`[]`), "resources": jx.Raw(`{"processes":[{"cmdline":"curl -H secret"}]}`),
			})
			redactSandbox(auth.WithPrincipal(t.Context(), tc.principal), creator, &sandbox)
			encoded, err := json.Marshal(&sandbox.Runtime)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(encoded), "curl -H secret"); (got == 2) != tc.want || (got == 0) == tc.want {
				t.Errorf("the command line appears %d times, want it read: %v; %s", got, tc.want, encoded)
			}
			if _, ok := sandbox.Runtime.Resources.Value["processCount"]; !ok {
				t.Error("the report lost its process count")
			}
		})
	}
}

// A snapshot's failures can end with its build's output, so a viewer reads
// that there was one and not its text, in the list a pool answers with and in
// the copy an older agent's report left. The rest of the list is everyone's.
func TestAViewerReadsSnapshotsWithoutTheirFailureText(t *testing.T) {
	const listed = `{"held":[{"key":"k1","builtAt":"2026-08-27T11:00:00Z","boxes":1}],` +
		`"building":[{"key":"k2","requestedAt":"2026-08-27T11:00:00Z","plan":{"base":"b"},"progress":{"state":"provisioning","error":"SECRET","features":{"go":{"state":"failed","error":"SECRET"}}}}],` +
		`"failed":[{"key":"k3","failedAt":"2026-08-27T11:00:00Z","retryAfter":"2026-08-27T12:00:00Z","error":"SECRET","progress":{"state":"failed","error":"SECRET","features":{"go":{"state":"failed","error":"SECRET"}}}}]}`
	for role, hidden := range map[string]bool{model.ProjectRoleView: true, model.ProjectRoleMember: false} {
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: role})
		var live serverapi.PoolSnapshots
		if err := live.UnmarshalJSON([]byte(listed)); err != nil {
			t.Fatal(err)
		}
		RedactPoolSnapshots(ctx, &live)
		answered, err := live.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		pool := serverapi.Pool{Resources: serverapi.NewOptNilPoolResources(serverapi.PoolResources{"snapshots": jx.Raw(listed), "cpu": jx.Raw(`{}`)})}
		redactPool(ctx, &pool)
		for where, got := range map[string]string{"the answer": string(answered), "the stored copy": string(pool.Resources.Value["snapshots"])} {
			if secrets, withheld := strings.Count(got, "SECRET"), strings.Count(got, FailureTextWithheld); hidden && (secrets != 0 || withheld != 5) || !hidden && (secrets != 5 || withheld != 0) {
				t.Errorf("%s: %s has %d texts and %d withheld: %s", role, where, secrets, withheld, got)
			}
			if !strings.Contains(got, `"k1"`) || !strings.Contains(got, `"k2"`) || !strings.Contains(got, `"k3"`) {
				t.Errorf("%s: %s lost a snapshot: %s", role, where, got)
			}
		}
	}

	// A copy that cannot be read cannot be redacted, and is left out.
	ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: model.ProjectRoleView})
	pool := serverapi.Pool{Resources: serverapi.NewOptNilPoolResources(serverapi.PoolResources{"snapshots": jx.Raw(`{"failed":"SECRET"}`), "cpu": jx.Raw(`{}`)})}
	redactPool(ctx, &pool)
	if _, left := pool.Resources.Value["snapshots"]; left || len(pool.Resources.Value) != 1 {
		t.Errorf("resources = %v, want the unreadable snapshots alone left out", pool.Resources.Value)
	}
}

// Why a discobox was not made from its plan's snapshot can hold the output of
// the snapshot's failed build, so those who do not read that build's failure on
// its pool do not read it here. What the discobox was made from stays.
func TestTheReasonForStartingFromTheBaseIsReadByThoseWhoReadSnapshotFailures(t *testing.T) {
	const creator = model.PersonUserPrefix + "a:b"
	for name, tc := range map[string]struct {
		principal auth.Principal
		want      string
	}{
		"a viewer":     {auth.Principal{Type: auth.PrincipalTypePerson, UserID: creator, ProjectRole: model.ProjectRoleView}, StartedFromReasonWithheld},
		"a member":     {auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:c", ProjectRole: model.ProjectRoleMember}, "the plan's build failed: SECRET"},
		"a discobox":   {auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sbx-lead", UserID: creator}, StartedFromReasonWithheld},
		"a workload":   {auth.Principal{Type: auth.PrincipalTypeWorkload, UserID: creator}, StartedFromReasonWithheld},
		"its operator": {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"}, "the plan's build failed: SECRET"},
	} {
		ctx := auth.WithPrincipal(t.Context(), tc.principal)
		var sandbox, unexplained serverapi.Sandbox
		sandbox.Runtime.StartedFrom = serverapi.NewOptSandboxStartedFrom(serverapi.SandboxStartedFrom{
			From: serverapi.SandboxStartedFromFromBase, Reason: serverapi.NewOptString("the plan's build failed: SECRET"),
		})
		unexplained.Runtime.StartedFrom = serverapi.NewOptSandboxStartedFrom(serverapi.SandboxStartedFrom{From: serverapi.SandboxStartedFromFromBase})
		redactSandbox(ctx, creator, &sandbox)
		redactSandbox(ctx, creator, &unexplained)
		if from := sandbox.Runtime.StartedFrom.Value; from.Reason.Or("") != tc.want || from.From != serverapi.SandboxStartedFromFromBase {
			t.Errorf("%s: startedFrom = %+v, want the reason %q", name, from, tc.want)
		}
		if unexplained.Runtime.StartedFrom.Value.Reason.Set {
			t.Errorf("%s: a discobox with no reason was given one", name)
		}
	}
}
