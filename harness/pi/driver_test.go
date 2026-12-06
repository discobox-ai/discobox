package pi

import (
	"encoding/json"
	"os"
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
		{"a resume replaces the prompt", []string{harness.ResumeFlag, "fix", "the", "failing", "tests"}, []string{"--continue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := harnesstest.RunLauncher(t, "pi", nil, tc.args)
			if want := append(slices.Clone(policy), tc.want...); !slices.Equal(got, want) {
				t.Fatalf("pi argv = %#v, want %#v", got, want)
			}
		})
	}
}
