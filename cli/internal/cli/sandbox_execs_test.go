package cli

import (
	"bytes"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sandboxshell"
)

func TestCreateSandboxExecBodyParsesUserObject(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{
		user: "darren:1001",
	}, []string{"id"})
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	user, ok := body.User.Get()
	if !ok {
		t.Fatal("user was not set")
	}
	if user.Name.Or("") != "darren" || user.Gid.Or(0) != 1001 || user.UID.Set {
		t.Fatalf("user = %#v, want name darren and gid 1001", user)
	}
}

func TestCreateSandboxExecBodyParsesNumericUserObject(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{
		user: "1000:1001",
	}, []string{"id"})
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	user, ok := body.User.Get()
	if !ok {
		t.Fatal("user was not set")
	}
	if user.UID.Or(0) != 1000 || user.Gid.Or(0) != 1001 || user.Name.Set {
		t.Fatalf("user = %#v, want uid 1000 and gid 1001", user)
	}
}

func TestCreateSandboxExecBodyRequestsShellWithoutNamingIt(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{shell: true}, nil)
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	if !body.Shell.Or(false) {
		t.Fatal("shell was not requested")
	}
	// The sandbox resolves the shell, so the client must not send a command.
	if len(body.Command) != 0 {
		t.Fatalf("command = %v, want none", body.Command)
	}

	if _, err := createSandboxExecBody(sandboxExecCreateOptions{shell: true}, []string{"ls"}); err == nil {
		t.Fatal("a command combined with --shell was accepted")
	}
}

func TestCreateSandboxExecBodyUIDGIDFlagsPopulateUserObject(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{
		uid: "2000",
		gid: []string{"2001"},
	}, []string{"id"})
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	user, ok := body.User.Get()
	if !ok {
		t.Fatal("user was not set")
	}
	if user.UID.Or(0) != 2000 || user.Gid.Or(0) != 2001 {
		t.Fatalf("user = %#v, want uid 2000 and gid 2001", user)
	}
}

// --gid is a slice: the first entry is the primary group and the rest are
// supplementary. Each may be a name or a numeric GID, and a name goes over the
// wire unresolved because only the sandbox has the group file.
func TestCreateSandboxExecBodyGroupSliceSplitsPrimaryFromSupplementary(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{
		uid: "2000",
		gid: []string{"docker", "video", "44"},
	}, []string{"id"})
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	user, _ := body.User.Get()
	if user.GroupName.Or("") != "docker" {
		t.Fatalf("groupName = %#v, want docker as the primary group", user.GroupName)
	}
	if user.Gid.Set {
		t.Fatalf("gid = %#v, want unset when the primary group is a name", user.Gid)
	}
	if len(user.AdditionalGroups) != 2 || user.AdditionalGroups[0] != "video" || user.AdditionalGroups[1] != "44" {
		t.Fatalf("additionalGroups = %#v, want [video 44]", user.AdditionalGroups)
	}
}

// A numeric first entry is the gid, not a group name.
func TestCreateSandboxExecBodyNumericPrimaryGroupSetsGid(t *testing.T) {
	body, err := createSandboxExecBody(sandboxExecCreateOptions{
		uid: "2000",
		gid: []string{"2001", "docker"},
	}, []string{"id"})
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	user, _ := body.User.Get()
	if user.Gid.Or(0) != 2001 || user.GroupName.Set {
		t.Fatalf("user = %#v, want gid 2001 and no group name", user)
	}
	if len(user.AdditionalGroups) != 1 || user.AdditionalGroups[0] != "docker" {
		t.Fatalf("additionalGroups = %#v, want [docker]", user.AdditionalGroups)
	}
}

// With neither DISCOBOX_SHELL nor NU_VERSION set, the preferred shell is this
// machine's $SHELL as it stands — which shell that
// means inside the sandbox is the sandbox's call — and nothing at all when
// $SHELL is unset, leaving the sandbox's login shell.
func TestPreferredShellEnvForwardsLocalShell(t *testing.T) {
	t.Setenv(sandboxshell.PreferredEnv, "")
	t.Setenv("NU_VERSION", "")
	t.Setenv("SHELL", "/opt/homebrew/bin/fish")
	if got, want := preferredShellEnv(), []string{sandboxshell.PreferredEnv + "=/opt/homebrew/bin/fish"}; !slices.Equal(got, want) {
		t.Fatalf("env = %v, want %v", got, want)
	}
	body, err := createSandboxExecBody(sandboxExecCreateOptions{shell: true, env: preferredShellEnv()}, nil)
	if err != nil {
		t.Fatalf("create body: %v", err)
	}
	env, _ := body.Env.Get()
	if env[sandboxshell.PreferredEnv] != "/opt/homebrew/bin/fish" {
		t.Fatalf("body env = %v, want the preferred shell", env)
	}

	t.Setenv("SHELL", "")
	if got := preferredShellEnv(); got != nil {
		t.Fatalf("env = %v, want none with $SHELL unset", got)
	}
}

// A local DISCOBOX_SHELL is read before $SHELL, so a person can want nu in a
// discobox while keeping zsh on their own machine.
func TestPreferredShellEnvPrefersLocalDiscoboxShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("NU_VERSION", "0.115.1")
	t.Setenv(sandboxshell.PreferredEnv, "/home/linuxbrew/.linuxbrew/bin/nu")
	if got, want := preferredShellEnv(), []string{sandboxshell.PreferredEnv + "=/home/linuxbrew/.linuxbrew/bin/nu"}; !slices.Equal(got, want) {
		t.Fatalf("env = %v, want %v", got, want)
	}
}

// Run from nushell, $SHELL still names the login shell nu was started from;
// NU_VERSION is what says the person is in nu.
func TestPreferredShellEnvRecognizesNushell(t *testing.T) {
	t.Setenv(sandboxshell.PreferredEnv, "")
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("NU_VERSION", "0.115.1")
	if got, want := preferredShellEnv(), []string{sandboxshell.PreferredEnv + "=nu"}; !slices.Equal(got, want) {
		t.Fatalf("env = %v, want %v", got, want)
	}
}

// hostileJSON is hostile as a JSON string's contents, for a fake server's answer.
const hostileJSON = `web\u001b]0;pwned\u0007\u001b[2J\u202e`

// An exec or terminal record is the sandbox agent's answer, passed through
// unchanged, so its ID, workdir and command are text the box wrote: in every
// output form a control sequence in any of them is shown, not obeyed.
func TestExecAndTerminalListingsAreTerminalSafe(t *testing.T) {
	t.Parallel()
	records := []apimodel.SandboxExec{{
		ID:             hostile,
		Status:         apiclientgen.SandboxExecStatus(hostile),
		Workdir:        hostile,
		Command:        []string{hostile},
		StartupCommand: []string{hostile},
		HarnessId:      apiclientgen.NewOptString(hostile),
	}}
	for list, write := range map[string]func(*App, *cobra.Command) error{
		"execs": func(a *App, cmd *cobra.Command) error {
			return a.writeSandboxExecs(cmd, sandboxExecListing{execs: records}, nil)
		},
		"exec":      func(a *App, cmd *cobra.Command) error { return a.writeSandboxExec(cmd, &records[0]) },
		"terminals": func(a *App, cmd *cobra.Command) error { return a.writeSandboxTerminals(cmd, records, time.Time{}) },
		"terminal":  func(a *App, cmd *cobra.Command) error { return a.writeSandboxTerminal(cmd, &records[0]) },
	} {
		for form, app := range map[string]*App{
			"table": {},
			"quiet": {quiet: true},
			"json":  {output: "json"},
		} {
			var stdout bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&stdout)
			cmd.SetErr(&bytes.Buffer{})
			if err := write(app, cmd); err != nil {
				t.Fatalf("%s %s: write: %v", list, form, err)
			}
			for _, raw := range []string{"\x1b", "\x07", "\u202e"} {
				if strings.Contains(stdout.String(), raw) {
					t.Errorf("%s %s: %q reached the terminal raw:\n%q", list, form, raw, stdout.String())
				}
			}
		}
	}
}

// terminal rm resolves a short ID to the ID the box listed, so the ID it
// confirms is the box's text: shown, in every output form, not obeyed.
func TestTerminalRemoveConfirmationIsTerminalSafe(t *testing.T) {
	t.Parallel()
	const execs = "/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs"
	id := "termx" + hostile
	for _, output := range []string{"", "json"} {
		server := completionServer(t, map[string]string{
			execs: `{"execs":[{"id":"termx` + hostileJSON + `","harnessId":"shell","status":"running","command":["sh"],"workdir":"/","tty":true,"createdAt":"2026-01-01T00:00:00Z"}]}`,
			// The CLI escapes the ID into the path; the server sees it escaped once.
			execs + "/" + url.PathEscape(id): `{}`,
		})
		root := NewRootCommand()
		var stdout bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&bytes.Buffer{})
		args := []string{"--server", server.URL, "--project", "project-1", "admin", "terminal", "rm", "sbx_h1ssjzhp60emtc2n", "termx"}
		if output != "" {
			args = append(args, "-o", output)
		}
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("output %q: terminal rm: %v", output, err)
		}
		if !strings.Contains(stdout.String(), "termx") {
			t.Fatalf("output %q: terminal rm printed %q, want the deleted ID", output, stdout.String())
		}
		for _, raw := range []string{"\x1b", "\x07", "\u202e"} {
			if strings.Contains(stdout.String(), raw) {
				t.Errorf("output %q: %q reached the terminal raw:\n%q", output, raw, stdout.String())
			}
		}
	}
}

// A completion's description is drawn in the shell's menu, so the box's
// command, harness and status in it are escaped; the value stays the ID the
// shell types back, and an ID that holds a tab or a control is not offered,
// since the shell would draw what follows the tab as the description.
func TestExecAndTerminalCompletionDescriptionsAreTerminalSafe(t *testing.T) {
	t.Parallel()
	server := completionServer(t, map[string]string{
		"/api/projects/project-1/sandboxes/sbx_h1ssjzhp60emtc2n/execs": `{"execs":[{"id":"exec-1","harnessId":"` + hostileJSON + `","status":"` + hostileJSON + `","command":["` + hostileJSON + `"],"workdir":"/","tty":true,"createdAt":"2026-01-01T00:00:00Z"},` +
			`{"id":"exec-2\t` + hostileJSON + `","harnessId":"shell","status":"running","command":["sh"],"workdir":"/","tty":true,"createdAt":"2026-01-01T00:00:00Z"}]}`,
	})
	for _, list := range []string{"exec", "terminal"} {
		root := NewRootCommand()
		setFlag(t, root, "server", server.URL)
		setFlag(t, root, "project", "project-1")
		cmd := findCommand(t, root, "admin", list, "logs")
		completions, _ := cmd.ValidArgsFunction(cmd, []string{"sbx_h1ssjzhp60emtc2n"}, "")
		assertCompletionValues(t, completions, "exec-1")
		for _, completion := range completions {
			if strings.HasPrefix(completion, "exec-2") {
				t.Errorf("%s completion offered an ID holding a tab: %q", list, completion)
			}
			for _, raw := range []string{"\x1b", "\x07", "\u202e"} {
				if strings.Contains(completion, raw) {
					t.Errorf("%s completion %q carries %q raw", list, completion, raw)
				}
			}
		}
	}
}
