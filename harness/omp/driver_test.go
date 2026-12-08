package omp

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
	"github.com/discobox-ai/discobox/internal/harnessbundle"
)

// The paths the image's pieces agree on, and only these tests hold them to it.
const (
	credentialsPath  = ".config/discobox/omp-credentials.json" //nolint:gosec // A file path, not a credential.
	hookShimPath     = ".omp/agent/extensions/discobox-hooks.js"
	installedHookExt = "/usr/local/libexec/discobox/omp-hook-extension.js"
	overlayPath      = "/etc/omp/discobox.yml"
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

// provider is the name omp's hooks are published under, as declared.
func provider(t *testing.T) string {
	t.Helper()
	return harnesstest.Stage(t, ".").Declaration().Hooks.Provider
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestImageManifest pins the half of the contract the image owns
// (ADR 26-10-14-718). Which secrets exist is only known once a user signs in,
// so the manifest declares none, and no baseline credentials file: one would
// land in every sandbox describing credentials with nothing behind them.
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
	if _, ok := files[credentialsPath]; ok {
		t.Fatal("manifest declares a baseline credentials file")
	}
	// The manifest names its run command: the base's dispatcher given this
	// harness's id, which runs the launcher installed under that id
	// (ADR 26-12-01-878 §2).
	if run, relaunch := []string{harness.RunCommand, "omp"}, []string{harness.RunCommand, "omp", harness.ResumeFlag}; !slices.Equal(image.Harness.RunCommand, run) || !slices.Equal(image.Harness.RelaunchCommand, relaunch) {
		t.Fatalf("manifest names run=%v relaunch=%v, want run=%v relaunch=%v",
			image.Harness.RunCommand, image.Harness.RelaunchCommand, run, relaunch)
	}
}

// The hook extension is reached through a file in the home that re-exports the
// one the image installs, so the code a sandbox runs is the image's
// (ADR 26-10-14-718 §3).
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

// The policy baseline (ADR 26-10-14-718 §4): an overlay the env names, holding
// scalars only, since a list in an overlay replaces the user's.
func TestImagePolicy(t *testing.T) {
	image := readImage(t)
	if image.Env["PI_CONFIG_FILES"] != overlayPath {
		t.Fatalf("PI_CONFIG_FILES = %q, want %s", image.Env["PI_CONFIG_FILES"], overlayPath)
	}
	// onnxruntime-node's install downloads a CUDA build no sandbox can use,
	// and the version store installs omp inside the sandbox too.
	if image.Env["ONNXRUNTIME_NODE_INSTALL_CUDA"] != "skip" {
		t.Errorf("ONNXRUNTIME_NODE_INSTALL_CUDA = %q, want skip", image.Env["ONNXRUNTIME_NODE_INSTALL_CUDA"])
	}
	// The egress proxy is the pool's to name. A copy here would drift from it,
	// and a build in a sandbox rewrites a loopback proxy address in the build
	// arguments it passes on — the manifest included — to the build network's.
	if v, ok := image.Env["PI_PROXY"]; ok {
		t.Errorf("manifest sets PI_PROXY=%q; it follows HTTPS_PROXY (environment.aliases)", v)
	}
	var overlay map[string]any
	if err := yaml.Unmarshal([]byte(readFile(t, "assets/discobox.yml")), &overlay); err != nil {
		t.Fatal(err)
	}
	var walk func(prefix string, v any)
	scalars := map[string]any{}
	walk = func(prefix string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for key, value := range v {
				walk(prefix+key+".", value)
			}
		case []any:
			t.Errorf("overlay sets the list %s, which would replace the user's", strings.TrimSuffix(prefix, "."))
		default:
			scalars[strings.TrimSuffix(prefix, ".")] = v
		}
	}
	walk("", overlay)
	if scalars["startup.setupWizard"] != false || scalars["startup.checkUpdate"] != false {
		t.Fatalf("overlay = %v, want the setup wizard and the update check off", scalars)
	}
	feature := harnesstest.Stage(t, ".")
	for source, want := range map[string]string{
		"assets/discobox.yml":        overlayPath,
		"profile.sh":                 "/etc/profile.d/omp-proxy.sh",
		harnessbundle.LauncherSource: "/usr/local/libexec/discobox/omp-run",
		"agent.conf":                 "/usr/local/libexec/discobox/omp-agent.conf",
	} {
		if got := feature.Installs(source); got != want {
			t.Errorf("the feature installs %s at %q, want %q", source, got, want)
		}
	}
	if !feature.Runs(t, "export ONNXRUNTIME_NODE_INSTALL_CUDA='skip'\nexec /usr/local/libexec/discobox/npm-global install '@oh-my-pi/pi-coding-agent'") {
		t.Error("the feature does not install omp with onnxruntime's CUDA download skipped")
	}
	if !strings.Contains(string(feature.FeatureFile(t, "agent.conf")), "AGENT_BIN='omp'\n") {
		t.Error("agent.conf does not name the omp binary")
	}
}

// TestLaunchJoinsThePromptWords covers the wrapper's half of the harness-run
// convention (ADR 0086 §3). omp sends each positional argument as a message of
// its own and reads an @-led one as a file, so the joined prompt follows `--`.
func TestLaunchJoinsThePromptWords(t *testing.T) {
	policy := []string{"--auto-approve", "--allow-home"}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"split words are one prompt", []string{"fix", "the", "failing", "tests"}, []string{"--", "fix the failing tests"}},
		{"an already quoted prompt is unchanged", []string{"fix the failing tests"}, []string{"--", "fix the failing tests"}},
		{"a dash-led prompt stays a prompt", []string{"-v", "explain this flag"}, []string{"--", "-v explain this flag"}},
		{"an @-led prompt is not a file", []string{"@main.go", "explain"}, []string{"--", "@main.go explain"}},
		{"no prompt passes none", nil, nil},
		// A resumed session already carries the prompt (ADR 0086 §4).

	} {
		t.Run(tc.name, func(t *testing.T) {
			got := harnesstest.RunLauncher(t, "omp", nil, tc.args)
			if want := append(slices.Clone(policy), tc.want...); !slices.Equal(got, want) {
				t.Fatalf("omp argv = %#v, want %#v", got, want)
			}
		})
	}
}

// TestLaunchImportsTheCredentials covers the delivery half of ADR 26-10-14-718
// §2: the launcher hands the harness's credentials file to omp's own import
// before it starts omp, on every launch, and a failed import does not keep omp
// from starting.
func TestLaunchImportsTheCredentials(t *testing.T) {
	harnesstest.RequireNode(t)
	for _, tc := range []struct {
		name        string
		credentials string
		importFails bool
		want        []string
	}{
		{"no credentials file starts omp alone", "", false, []string{"--auto-approve --allow-home"}},
		{"a credentials file is imported first", `{"version":1,"credentials":[]}`, false,
			[]string{"auth import HOME/" + credentialsPath, "--auto-approve --allow-home"}},
		{"a failed import still starts omp", `{"version":1,"credentials":[]}`, true,
			[]string{"auth import HOME/" + credentialsPath, "--auto-approve --allow-home"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := harnesstest.Stage(t, ".").Install(t, nil)
			if tc.credentials != "" {
				box.Write(t, credentialsPath, tc.credentials)
			}
			failure := ""
			if tc.importFails {
				failure = `if [ "$1" = auth ]; then echo "bad export" >&2; exit 1; fi`
			}
			log := filepath.Join(t.TempDir(), "log")
			box.Stub(t, "omp", "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"$LOG\"\n"+failure+"\n")
			box.Env("LOG=" + log)
			cmd := box.Command(t, box.Launcher)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if out, err := cmd.Output(); err != nil {
				t.Fatalf("launch: %v\n%s%s", err, out, stderr.String())
			}
			if tc.importFails && !strings.Contains(stderr.String(), "could not import") {
				t.Errorf("a failed import was not reported: %q", stderr.String())
			}
			got := strings.Split(strings.TrimSpace(strings.ReplaceAll(readFile(t, log), box.Home, "HOME")), "\n")
			if !slices.Equal(got, tc.want) {
				t.Fatalf("omp ran %q, want %q", got, tc.want)
			}
		})
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil { //nolint:gosec // A stub the script under test executes.
		t.Fatal(err)
	}
}

// omp's Anthropic transport reads its proxy from PI_PROXY alone and otherwise
// connects direct, which a sandbox's egress does not allow (ADR 26-10-14-718
// §4). PI_PROXY follows HTTPS_PROXY, leaves one the user set alone, and every
// entry point that may not run from a login shell sets it.
func TestPIProxyFollowsHTTPSProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the harness image's scripts run on Linux")
	}
	staged := harnesstest.Stage(t, ".")
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"from HTTPS_PROXY", []string{"HTTPS_PROXY=http://127.0.0.1:17008"}, "http://127.0.0.1:17008"},
		{"a user's own is kept", []string{"HTTPS_PROXY=http://127.0.0.1:17008", "PI_PROXY=http://region.example:3128"}, "http://region.example:3128"},
		{"no proxy, none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := staged.Install(t, nil)
			// A login shell sources the profile script.
			cmd := exec.CommandContext(t.Context(), "sh", "-c", `. "$1"; printf '%s' "${PI_PROXY-}"`, "sh", box.Path("/etc/profile.d/omp-proxy.sh")) //nolint:gosec // The installed script under test.
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, tc.env...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tc.want {
				t.Fatalf("login shell PI_PROXY = %q, want %q", out, tc.want)
			}
			// The launcher, which does not always run from a login shell,
			// sets it itself.
			box.Stub(t, "omp", "#!/bin/sh\nprintf '%s' \"${PI_PROXY-}\"\n")
			box.Env(tc.env...)
			if got, status := box.Launch(t); status != 0 || got != tc.want {
				t.Fatalf("launcher PI_PROXY = %q (exit %d), want %q", got, status, tc.want)
			}
		})
	}
}

// A preparation that fails outright (the runtime cannot run) leaves omp to
// start on what it already holds, as a failed credentials import always did,
// and says so: a native import is delivery, not what omp needs to start.
func TestLaunchStartsWhenPreparationFails(t *testing.T) {
	staged := harnesstest.Stage(t, ".")
	box := staged.Install(t, nil)
	box.Stub(t, "omp", harnesstest.ArgvStub)
	if err := os.WriteFile(box.Path(staged.Declaration().CaptureCommand()), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // The installed capture command, standing in for a broken runtime.
		t.Fatal(err)
	}
	cmd := box.Command(t, box.Launcher, "fix", "it")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("launch: %v: %s", err, stderr.String())
	}
	if !strings.Contains(string(out), "fix it") {
		t.Fatalf("omp argv = %q, want it started with the prompt", out)
	}
	if !strings.Contains(stderr.String(), "could not prepare omp") {
		t.Fatalf("stderr = %q, want the failure said", stderr.String())
	}
}

// A launch imports the delivered document only when it holds something, as
// the launcher's `[ -s ]` did: an empty or missing one runs no import, and a
// non-empty one is imported before omp starts.
func TestLaunchImportsOnlyANonEmptyDocument(t *testing.T) {
	harnesstest.RequireNode(t)
	for _, tc := range []struct {
		name     string
		document *string
		imports  bool
	}{
		{"missing", nil, false},
		{"empty", new(string), false},
		{"non-empty", ptr(`{"version":1,"credentials":[{"provider":"anthropic","credential":{"type":"api_key","key":"delivered"}}]}`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := harnesstest.Stage(t, ".").Install(t, nil)
			calls := filepath.Join(box.Home, "omp-calls")
			box.Stub(t, "omp", "#!/bin/sh\nprintf '%s\\n' \"$*\" >>"+calls+"\n")
			if tc.document != nil {
				box.Write(t, ".config/discobox/omp-credentials.json", *tc.document)
			}
			if _, status := box.Launch(t, "fix", "it"); status != 0 {
				t.Fatalf("launch exited %d", status)
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if imported := strings.HasPrefix(got[0], "auth import "); imported != tc.imports {
				t.Fatalf("omp was run as %q, want an import first: %v", got, tc.imports)
			}
			if last := got[len(got)-1]; !strings.HasSuffix(last, "fix it") {
				t.Fatalf("omp started as %q, want it given the prompt last", last)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// launchDir is the directory the launcher runs in, the package's, as omp sees
// it: with any symlink resolved, the way the process's cwd is.
func launchDir(t *testing.T, box *harnesstest.Box) string {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(box.Home)
	if err != nil {
		t.Fatal(err)
	}
	return cwd
}

// withAgentDir gives the launcher an empty omp agent directory of the test's
// own, so the caller's own (a box's real ~/.omp/agent) never decides a result.
func withAgentDir(t *testing.T, box *harnesstest.Box) string {
	t.Helper()
	agentDir := t.TempDir()
	box.Env("PI_CODING_AGENT_DIR=" + agentDir)
	box.Env("XDG_DATA_HOME=")
	return agentDir
}

// writeSession records an omp session that ran in cwd under agentDir, in the
// sessions/ directory bucket, as omp does once a prompt has been answered: a
// .jsonl file that opens with a title record, then the session header naming
// its cwd, then the prompt and its reply. The bucket's name is omp's to choose
// and has changed across releases, so the launcher must not depend on it.
func writeSession(t *testing.T, agentDir, bucket, cwd string) {
	t.Helper()
	writeRecords(t, agentDir, bucket,
		map[string]any{"type": "title", "v": 1, "title": "ok", "pad": strings.Repeat(" ", 160)},
		sessionHeader(cwd),
		map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "say hello"}}}},
		map[string]any{"type": "message", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "ok"}}}},
	)
}

// sessionHeader is the session header omp writes for a session that ran in
// cwd.
func sessionHeader(cwd string) map[string]any {
	return map[string]any{"type": "session", "version": 3, "id": "01a255c1-d83d-74ec-bc2b-53e9ad7ce87d", "cwd": cwd}
}

// writeRecords writes a session file of records, one per line, into the
// sessions/ directory bucket under agentDir.
func writeRecords(t *testing.T, agentDir, bucket string, records ...map[string]any) {
	t.Helper()
	dir := filepath.Join(agentDir, "sessions", bucket)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var content []byte
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		content = append(append(content, line...), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-08T13-04-56-893Z_01a255c1-d83d-74ec-bc2b-53e9ad7ce87d.jsonl"), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLaunchResumeWithNoSessionSendsThePrompt covers a relaunch of a primary
// whose harness never began a session (its first launch stopped at sign-in):
// there is nothing to resume, so the prompt that trails the relaunch (ADR 0086
// §4) is the only copy of what the sandbox was asked to do, and the launcher
// must start the fresh session with it rather than drop it. `omp --continue`
// with no session opens an empty one (omp 19.4.9), so nothing fails to tell
// the launcher.
func TestLaunchResumeWithNoSessionSendsThePrompt(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "omp", harnesstest.ArgvStub)
	box.Env("PI_CODING_AGENT_DIR=")
	box.Env("XDG_DATA_HOME=")
	got := box.Argv(t, harness.ResumeFlag, "fix", "the", "failing", "tests")
	if !slices.Contains(got, "fix the failing tests") {
		t.Fatalf("omp ran with %q, want the prompt %q: with no session to resume it is dropped", got, "fix the failing tests")
	}
}

// TestLaunchResumeContinuesOnlyThisDirectorysSession: `--continue` takes a
// session of this directory only, so one another directory recorded is no
// session to continue here, and the resume starts fresh with the prompt.
func TestLaunchResumeContinuesOnlyThisDirectorysSession(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "omp", harnesstest.ArgvStub)
	other := filepath.Join(launchDir(t, box), "sub")
	writeSession(t, withAgentDir(t, box), "--workspace-other--", other)
	got := box.Argv(t, harness.ResumeFlag, "fix", "the", "tests")
	if want := []string{"--auto-approve", "--allow-home", "--", "fix the tests"}; !slices.Equal(got, want) {
		t.Fatalf("omp argv = %#v, want a fresh start given the prompt %#v", got, want)
	}
}

// TestLaunchResumeContinuesOnlyASessionOmpWouldResume: omp writes a
// header-only file for `/new` and before a first prompt is answered, and
// `--continue` passes over it, as it does a session another client started
// (its header names an `origin`): neither is a session to continue, and the
// resume starts fresh with the prompt. A prompt that was written but not
// answered is one to continue: it already holds the prompt (omp 19.4.9).
func TestLaunchResumeContinuesOnlyASessionOmpWouldResume(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "omp", harnesstest.ArgvStub)
	foreign := sessionHeader(launchDir(t, box))
	foreign["origin"] = "chrome"
	prompt := map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "say hello"}}}}
	fresh := []string{"--auto-approve", "--allow-home", "--", "fix the tests"}
	continued := []string{"--auto-approve", "--allow-home", "--continue"}
	for _, tc := range []struct {
		name    string
		records []map[string]any
		want    []string
	}{
		{"a header alone", []map[string]any{sessionHeader(launchDir(t, box))}, fresh},
		{"an empty title and no message", []map[string]any{{"type": "title", "v": 1, "title": "  "}, sessionHeader(launchDir(t, box))}, fresh},
		{"another client's session", []map[string]any{foreign, prompt}, fresh},
		{"a prompt not yet answered", []map[string]any{sessionHeader(launchDir(t, box)), prompt}, continued},
		{"a title alone", []map[string]any{{"type": "title", "v": 1, "title": "Fix the tests"}, sessionHeader(launchDir(t, box))}, continued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRecords(t, withAgentDir(t, box), "--workspace-project--", tc.records...)
			got := box.Argv(t, harness.ResumeFlag, "fix", "the", "tests")
			if !slices.Equal(got, tc.want) {
				t.Fatalf("omp argv = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestLaunchResumeFindsSessionsUnderXDGData: with XDG_DATA_HOME's omp/
// directory made, omp keeps its sessions there rather than under ~/.omp.
func TestLaunchResumeFindsSessionsUnderXDGData(t *testing.T) {
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "omp", harnesstest.ArgvStub)
	data := t.TempDir()
	box.Env("PI_CODING_AGENT_DIR=")
	box.Env("XDG_DATA_HOME=" + data)
	writeSession(t, filepath.Join(data, "omp"), "-project", launchDir(t, box))
	got := box.Argv(t, harness.ResumeFlag, "fix", "the", "tests")
	if want := []string{"--auto-approve", "--allow-home", "--continue"}; !slices.Equal(got, want) {
		t.Fatalf("omp argv = %#v, want %#v", got, want)
	}
}
