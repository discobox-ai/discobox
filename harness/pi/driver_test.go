package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
	"github.com/discobox-ai/discobox/internal/harnessbundle"
)

// The paths the image's pieces agree on, and only these tests hold them to it.
const (
	authPath         = ".pi/agent/auth.json"
	piSettingsPath   = ".pi/agent/settings.json"
	hookShimPath     = ".pi/agent/extensions/discobox-hooks.js"
	installedHookExt = "/usr/local/libexec/discobox/pi-hook-extension.js"
)

type imageManifest struct {
	Env     map[string]string `json:"env"`
	Harness struct {
		ID              string         `json:"id"`
		Files           []harness.File `json:"files"`
		Secrets         []any          `json:"secrets"`
		RunCommand      []string       `json:"runCommand"`
		RelaunchCommand []string       `json:"relaunchCommand"`
	} `json:"harness"`
}

func readImage(t *testing.T) imageManifest {
	t.Helper()
	var image imageManifest
	if err := json.Unmarshal(harnesstest.Stage(t, ".").Label(), &image); err != nil {
		t.Fatal(err)
	}
	return image
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// provider is the name pi's hooks are published under, as declared.
func provider(t *testing.T) string {
	t.Helper()
	return harnesstest.Stage(t, ".").Declaration().Hooks.Provider
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil { //nolint:gosec // A stub the script under test executes.
		t.Fatal(err)
	}
}

// TestImageManifest pins the half of the contract the image owns
// (ADR 26-10-15-259). Which secrets exist is only known once a user signs in,
// so the manifest declares none, and no baseline auth.json: one would land in
// every sandbox describing credentials with nothing behind them.
func TestImageManifest(t *testing.T) {
	image := readImage(t)
	if want := harnesstest.Stage(t, ".").Declaration().ID; image.Harness.ID != want {
		t.Fatalf("manifest id = %q, want the definition's %q", image.Harness.ID, want)
	}
	if len(image.Harness.Secrets) != 0 {
		t.Fatalf("manifest declares secrets %v, want none", image.Harness.Secrets)
	}
	files := map[string]harness.File{}
	for _, file := range image.Harness.Files {
		// Rewritten on every launch rather than kept from the first, or an
		// image's new extension would never land; it holds no sentinel.
		if file.CreateOnly {
			t.Errorf("file %s is createOnly or templated, want plain", file.Path)
		}
		files[file.Path] = file
	}
	if len(files) != 1 {
		t.Fatalf("manifest files = %v, want the hook extension alone", image.Harness.Files)
	}
	if _, ok := files[authPath]; ok {
		t.Fatal("manifest declares a baseline auth.json")
	}
	// The manifest names its run command: the base's dispatcher given this
	// harness's id, which runs the launcher installed under that id
	// (ADR 26-12-01-878 §2).
	if run, relaunch := []string{harness.RunCommand, "pi"}, []string{harness.RunCommand, "pi", harness.ResumeFlag}; !slices.Equal(image.Harness.RunCommand, run) || !slices.Equal(image.Harness.RelaunchCommand, relaunch) {
		t.Fatalf("manifest names run=%v relaunch=%v, want run=%v relaunch=%v",
			image.Harness.RunCommand, image.Harness.RelaunchCommand, run, relaunch)
	}
}

// The hook extension is reached through a file in the home that re-exports the
// one the image installs, so the code a sandbox runs is the image's
// (ADR 26-10-15-259 §3).
func TestTheHomeFileLoadsTheInstalledExtension(t *testing.T) {
	image := readImage(t)
	var shim string
	for _, file := range image.Harness.Files {
		if file.Path == hookShimPath {
			shim = file.Content
		}
	}
	if !strings.Contains(shim, `export { default } from "`+installedHookExt+`";`) {
		t.Fatalf("%s = %q, want it to re-export %s", hookShimPath, shim, installedHookExt)
	}
	if got := harnesstest.Stage(t, ".").Installs("assets/hook-extension.js"); got != installedHookExt {
		t.Errorf("the feature installs the extension at %q, want %s", got, installedHookExt)
	}
}

// The policy baseline (ADR 26-10-15-259 §4): pi has no system layer, so it is
// the image's env and a launch flag — telemetry off, which pi otherwise sends
// on a first run and after each upgrade — and fd on PATH, which pi otherwise
// downloads from GitHub into the home on its first interactive run.
func TestImagePolicy(t *testing.T) {
	image := readImage(t)
	for key, want := range map[string]string{"PI_SKIP_VERSION_CHECK": "1", "PI_TELEMETRY": "0", "PI_CLIPBOARD_OSC52": "1"} {
		if image.Env[key] != want {
			t.Errorf("%s = %q, want %q", key, image.Env[key], want)
		}
	}
	// pi honors HTTPS_PROXY for every provider; omp's PI_PROXY workaround
	// has no counterpart here, and a proxy named in the manifest would drift
	// from the pool's.
	if v, ok := image.Env["PI_PROXY"]; ok {
		t.Errorf("manifest sets PI_PROXY=%q, which pi does not read", v)
	}
	feature := harnesstest.Stage(t, ".")
	for source, want := range map[string]string{
		harnessbundle.LauncherSource: "/usr/local/libexec/discobox/pi-run",
		"agent.conf":                 "/usr/local/libexec/discobox/pi-agent.conf",
	} {
		if got := feature.Installs(source); got != want {
			t.Errorf("the feature installs %s at %q, want %q", source, got, want)
		}
	}
	if !feature.InstallsPackage("fd-find") {
		t.Error("the feature does not install fd-find")
	}
	if !feature.Runs(t, "/usr/local/libexec/discobox/npm-global install '@earendil-works/pi-coding-agent'") {
		t.Error("the feature does not install pi's CLI")
	}
	conf := string(feature.FeatureFile(t, "agent.conf"))
	if !strings.Contains(conf, "AGENT_PACKAGE='@earendil-works/pi-coding-agent'\n") || !strings.Contains(conf, "AGENT_BIN='pi'\n") {
		t.Error("agent.conf does not name pi's package and binary")
	}
}

// TestLaunchJoinsThePromptWords covers the wrapper's half of the harness-run
// convention (ADR 0086 §3). pi sends each positional argument as a message of
// its own, so the joined prompt is one argument after `--`; and it reads an
// @-led argument as a file to attach even after `--`, so such a prompt leads
// with a space.
func TestLaunchJoinsThePromptWords(t *testing.T) {
	policy := []string{"--approve"}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"split words are one prompt", []string{"fix", "the", "failing", "tests"}, []string{"--", "fix the failing tests"}},
		{"an already quoted prompt is unchanged", []string{"fix the failing tests"}, []string{"--", "fix the failing tests"}},
		{"a dash-led prompt stays a prompt", []string{"-v", "explain this flag"}, []string{"--", "-v explain this flag"}},
		{"an @-led prompt is not a file", []string{"@main.go", "explain"}, []string{"--", " @main.go explain"}},
		{"an @ later on is left alone", []string{"explain", "@main.go"}, []string{"--", "explain @main.go"}},
		{"no prompt passes none", nil, nil},
		// A resumed session already carries the prompt (ADR 0086 §4).

	} {
		t.Run(tc.name, func(t *testing.T) {
			got := harnesstest.RunLauncher(t, "pi", nil, tc.args)
			if want := append(slices.Clone(policy), tc.want...); !slices.Equal(got, want) {
				t.Fatalf("pi argv = %#v, want %#v", got, want)
			}
		})
	}
}

// launchDir is the directory the launcher runs in, the package's, as pi sees
// it: with any symlink resolved, the way the process's cwd is.
func launchDir(t *testing.T, box *harnesstest.Box) string {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(box.Home)
	if err != nil {
		t.Fatal(err)
	}
	return cwd
}

// withAgentDir gives the launcher an empty pi agent directory of the test's
// own, and no session directory but pi's default, so the caller's own (a box's
// real ~/.pi/agent) never decides a result.
func withAgentDir(t *testing.T, box *harnesstest.Box) string {
	t.Helper()
	agentDir := t.TempDir()
	box.Env("PI_CODING_AGENT_DIR=" + agentDir)
	box.Env("PI_CODING_AGENT_SESSION_DIR=")
	return agentDir
}

// defaultSessionDir is where pi keeps cwd's sessions under agentDir:
// sessions/--<cwd, its leading separator dropped and every other separator
// and colon made "-">--.
func defaultSessionDir(agentDir, cwd string) string {
	name := regexp.MustCompile(`[/\\:]`).ReplaceAllString(regexp.MustCompile(`^[/\\]`).ReplaceAllString(cwd, ""), "-")
	return filepath.Join(agentDir, "sessions", "--"+name+"--")
}

// writeSession records a pi session that ran in cwd, in dir, as pi does once
// the session holds a message: a .jsonl file whose first line is the session
// header naming its cwd.
func writeSession(t *testing.T, dir, cwd string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "01a255bf-f522-75f4-b79d-edc7cbbf60b2", "cwd": cwd})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-08T13-02-53-218Z_01a255bf-f522-75f4-b79d-edc7cbbf60b2.jsonl"), append(header, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLaunchResumeWithNoSessionSendsThePrompt covers a relaunch of a primary
// whose harness never began a session (its first launch stopped at sign-in):
// there is nothing to resume, so the prompt that trails the relaunch (ADR 0086
// §4) is the only copy of what the sandbox was asked to do, and the launcher
// must start the fresh session with it rather than drop it. `pi --continue`
// with no session opens an empty one (pi 1.8.0), so nothing fails to tell the
// launcher.
func TestLaunchResumeWithNoSessionSendsThePrompt(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "pi", harnesstest.ArgvStub)
	box.Env("PI_CODING_AGENT_DIR=")
	box.Env("PI_CODING_AGENT_SESSION_DIR=")
	got := box.Argv(t, harness.ResumeFlag, "fix", "the", "failing", "tests")
	if !slices.Contains(got, "fix the failing tests") {
		t.Fatalf("pi ran with %q, want the prompt %q: with no session to resume it is dropped", got, "fix the failing tests")
	}
}

// TestLaunchResumeContinuesOnlyThisDirectorysSession: `--continue` takes a
// session of this directory only, from its own directory under sessions/ or,
// in a session directory the user named, by the cwd its header names. Any
// other is no session to continue here, and the resume starts fresh with the
// prompt.
func TestLaunchResumeContinuesOnlyThisDirectorysSession(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "pi", harnesstest.ArgvStub)
	resume := []string{harness.ResumeFlag, "fix", "the", "tests"}
	fresh := []string{"--approve", "--", "fix the tests"}
	continued := []string{"--approve", "--continue"}
	other := filepath.Join(launchDir(t, box), "sub")

	agentDir := withAgentDir(t, box)
	writeSession(t, defaultSessionDir(agentDir, other), other)
	if got := box.Argv(t, resume...); !slices.Equal(got, fresh) {
		t.Fatalf("with another directory's session pi argv = %#v, want %#v", got, fresh)
	}

	sessionDir := t.TempDir()
	box.Env("PI_CODING_AGENT_SESSION_DIR=" + sessionDir)
	// The default directory no longer counts once another is named.
	writeSession(t, defaultSessionDir(agentDir, launchDir(t, box)), launchDir(t, box))
	writeSession(t, sessionDir, other)
	if got := box.Argv(t, resume...); !slices.Equal(got, fresh) {
		t.Fatalf("with a named session directory holding another directory's session pi argv = %#v, want %#v", got, fresh)
	}
	if err := os.Remove(filepath.Join(sessionDir, "2026-12-08T13-02-53-218Z_01a255bf-f522-75f4-b79d-edc7cbbf60b2.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeSession(t, sessionDir, launchDir(t, box))
	if got := box.Argv(t, resume...); !slices.Equal(got, continued) {
		t.Fatalf("with a named session directory holding this directory's session pi argv = %#v, want %#v", got, continued)
	}
}
