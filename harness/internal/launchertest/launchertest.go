// Package launchertest runs a harness image's launch.sh the way a sandbox
// terminal does — as a POSIX shell script handed the words a login shell split
// a typed command into, with the box's prompt in the file DISCOBOX_PROMPT_FILE
// names — and reports the argv its agent was finally given.
//
// It exists because the harness-run convention (ADR 0086 §3, as ADR
// 26-12-01-209 amends it) is a contract between the runtime and a shell
// script, so the only test that proves a launcher keeps it is one that runs
// the script. The script reads the prompt with the core feature's own
// discobox-harness-prompt, so the limit and the pointer it tests are the ones
// a box has.
package launchertest

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/scripttest"
)

// SourceDataPath is the mount the launchers look for before wiring up
// source-scoped memory.
const SourceDataPath = "/.discobox/data-per-source/primary"

// PromptHelper is the core feature's discobox-harness-prompt, which a launcher
// reads the box's prompt with.
func PromptHelper(t testing.TB) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate launchertest")
	}
	return filepath.Join(filepath.Dir(here), "..", "..", "..", "sandbox-agent", "features", "core", "harness-prompt")
}

// RunLauncher runs ./launch.sh with args and returns the argv the named agent
// was executed with. A non-empty prompt is written to a file and named in
// DISCOBOX_PROMPT_FILE, as the agent does for the primary terminal; an empty
// one leaves the variable unset, as for a box with no prompt. The agent is stubbed, so nothing installed on the machine
// running the test is invoked.
//
// paths maps absolute paths the script names to the test directories standing
// in for them. SourceDataPath is pointed at a path that does not exist unless
// paths says otherwise, so by default the script takes the branch a
// source-less sandbox does. `sudo` is stubbed to run its command as the test's
// own user, which is enough for the directories and files a launcher makes; a
// mount it attempts fails, and the launcher falls back the way it would in a
// sandbox without the grant.
func RunLauncher(t *testing.T, agent string, paths map[string]string, prompt string, args ...string) []string {
	t.Helper()
	out, status := Run(t, agent, nil, paths, prompt, args...)
	if status != 0 {
		t.Fatalf("launch.sh %v: exit status %d", args, status)
	}
	trimmed := strings.TrimSuffix(out, "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// Run runs ./launch.sh as RunLauncher does and returns its standard output and
// exit status, so a test can drive a launcher whose agent fails. stubs maps
// command names to POSIX shell scripts put ahead of PATH, replacing the agent
// stub when one is named for the agent. A stub keeps any state it needs under
// $HOME, the test directory the launcher runs with.
func Run(t *testing.T, agent string, stubs, paths map[string]string, prompt string, args ...string) (string, int) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no POSIX shell to run the launcher with: %v", err)
	}
	scripttest.ReadSources(t)
	script, err := os.ReadFile("launch.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rewrites := map[string]string{SourceDataPath: filepath.Join(dir, "no-source-data")}
	maps.Copy(rewrites, paths)
	rewritten := string(script)
	for from, to := range rewrites {
		rewritten = strings.ReplaceAll(rewritten, from, to)
	}
	var captureEnv []string
	if agent == "codex" {
		// Run the real system-trust writer against an isolated system layer.
		trust, err := os.ReadFile("trust.cjs")
		if err != nil {
			t.Fatal(err)
		}
		baseline, err := filepath.Abs("system-config.toml")
		if err != nil {
			t.Fatal(err)
		}
		settings, err := filepath.Abs("../capture/settings.cjs")
		if err != nil {
			t.Fatal(err)
		}
		writer := filepath.Join(dir, "trust.cjs")
		config := filepath.Join(dir, "config.toml")
		replace := strings.NewReplacer(
			"'/usr/local/libexec/discobox/harness-capture/settings.cjs'", strconv.Quote(filepath.ToSlash(settings)),
			"'/usr/local/libexec/discobox/codex-system-config.toml'", strconv.Quote(filepath.ToSlash(baseline)),
			"'/etc/codex/config.toml'", strconv.Quote(filepath.ToSlash(config)),
		)
		if err := os.WriteFile(writer, []byte(replace.Replace(string(trust))), 0o600); err != nil {
			t.Fatal(err)
		}
		// These paths are shell data, including Windows backslashes.
		rewritten = strings.ReplaceAll(rewritten, "sudo -n flock /run/lock/discobox-codex-trust.lock", "")
		rewritten = strings.ReplaceAll(rewritten, "/usr/local/libexec/discobox/codex-trust.cjs", "\"$DISCOBOX_TEST_CODEX_TRUST\"")
		captureEnv = []string{"DISCOBOX_TEST_CODEX_TRUST=" + writer}
	}
	if agent == "claude" {
		captureDir, err := filepath.Abs("../capture")
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := filepath.Abs("image.json")
		if err != nil {
			t.Fatal(err)
		}
		// Paths are data, not shell source. In particular a Windows path's
		// backslashes must survive the POSIX shell that drives this fixture.
		captureEnv = []string{"DISCOBOX_TEST_CAPTURE_RUNTIME=" + filepath.Join(captureDir, "runtime.cjs"), "DISCOBOX_TEST_CAPTURE_METADATA=" + metadata}
		// The launcher's preparation is its own script, rewritten the same way.
		prepare, err := os.ReadFile("prepare.sh")
		if err != nil {
			t.Fatal(err)
		}
		prepared := string(prepare)
		for from, to := range rewrites {
			prepared = strings.ReplaceAll(prepared, from, to)
		}
		prepared = strings.ReplaceAll(prepared, "/usr/local/libexec/discobox/claude-code-capture init", `node "$DISCOBOX_TEST_CAPTURE_RUNTIME" claude-code "$DISCOBOX_TEST_CAPTURE_METADATA" init`)
		preparePath := filepath.Join(dir, "prepare.sh")
		if err := os.WriteFile(preparePath, []byte(prepared), 0o600); err != nil {
			t.Fatal(err)
		}
		captureEnv = append(captureEnv, "DISCOBOX_TEST_PREPARE="+preparePath)
		rewritten = strings.ReplaceAll(rewritten, "/usr/local/libexec/discobox/claude-code-prepare", `sh "$DISCOBOX_TEST_PREPARE"`)
	}
	// The sign-in writer runs from the repository: the shared engine, this
	// harness's writer and its image.json (ADR 26-12-15-359 §3).
	if strings.Contains(rewritten, signInEngine) {
		engine, err := filepath.Abs("../capture/signin.cjs")
		if err != nil {
			t.Fatal(err)
		}
		writers, err := filepath.Glob("*-signin.cjs")
		if err != nil || len(writers) != 1 {
			t.Fatalf("sign-in writer = %v, %v; want one", writers, err)
		}
		writer, err := filepath.Abs(writers[0])
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := filepath.Abs("image.json")
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSuffix(writers[0], "-signin.cjs")
		rewritten = strings.NewReplacer(
			signInEngine, `"$DISCOBOX_TEST_SIGNIN_ENGINE"`,
			"/usr/local/libexec/discobox/"+id+"-image.json", `"$DISCOBOX_TEST_SIGNIN_METADATA"`,
			"/usr/local/libexec/discobox/"+id+"-signin.cjs", `"$DISCOBOX_TEST_SIGNIN_WRITER"`,
		).Replace(rewritten)
		captureEnv = append(captureEnv, "DISCOBOX_TEST_SIGNIN_ENGINE="+engine, "DISCOBOX_TEST_SIGNIN_METADATA="+metadata, "DISCOBOX_TEST_SIGNIN_WRITER="+writer)
	}
	launcher := filepath.Join(dir, "launch.sh")
	if err := os.WriteFile(launcher, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	// The stub prints one argument per line, which is unambiguous for the
	// prompts a launcher test asks about: what it is proving is that words the
	// shell split arrive as one argument, so an argument containing a newline
	// would be testing the printf rather than the launcher.
	helper, err := os.ReadFile(PromptHelper(t))
	if err != nil {
		t.Fatal(err)
	}
	executables := map[string]string{
		agent:                     "#!/bin/sh\nfor arg in \"$@\"; do printf '%s\\n' \"$arg\"; done\n",
		"sudo":                    "#!/bin/sh\n[ \"$1\" = -n ] && shift\nexec \"$@\"\n",
		"discobox-harness-prompt": string(helper),
	}
	maps.Copy(executables, stubs)
	for name, body := range executables {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // A stub stands in for a command the launcher runs; it has to be executable.
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), shell, append([]string{launcher}, args...)...)
	// The test's own DISCOBOX_PROMPT_FILE, when it runs in a box's primary
	// terminal, is not the prompt under test.
	environ := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "DISCOBOX_PROMPT_FILE=")
	})
	cmd.Env = append(environ,
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+dir,
	)
	cmd.Env = append(cmd.Env, captureEnv...)
	if prompt != "" {
		file := filepath.Join(dir, "prompt")
		if err := os.WriteFile(file, []byte(prompt), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "DISCOBOX_PROMPT_FILE="+file)
	}
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		t.Fatalf("launch.sh %v: %v", args, err)
	}
	return string(out), 0
}

// signInEngine is where a bundle installs the launchers' sign-in engine.
const signInEngine = "/usr/local/libexec/discobox/harness-capture/signin.cjs"

// LargePrompt is a prompt over what one argument can carry (ADR 26-12-01-209):
// about 200 KB, on one line.
func LargePrompt() string {
	return strings.Repeat("fix the failing test ", 10000)
}

// Delivery is how a harness's CLI takes the box's prompt.
type Delivery struct {
	// Agent is the CLI the launcher runs.
	Agent string
	// Paths is RunLauncher's, for a launcher that needs one rewritten.
	Paths map[string]string
	// Flags are what the launcher always passes first.
	Flags []string
	// Prompt is the argv, after Flags, that hands the CLI a prompt as its
	// first message.
	Prompt func(prompt string) []string
	// Resume is the argv after Flags that a resume runs with, the prompt
	// dropped: a resumed session already holds it (ADR 0086 §4).
	Resume []string
}

// TestDelivery runs the launcher through the harness-run convention's prompt
// cases (ADR 26-12-01-209 §3): a prompt that fits reaches the CLI verbatim,
// one over the limit reaches it as a pointer to its file, none passes none,
// a resume drops it, and an argument typed after the command is ignored: a
// terminal takes a prompt and nothing else.
func TestDelivery(t *testing.T, d Delivery) {
	t.Helper()
	argv := func(rest ...string) []string {
		return slices.Concat(d.Flags, rest)
	}
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"a prompt arrives verbatim", "fix the failing tests"},
		// A prompt is text: one that starts with a dash must not reach the
		// CLI as an option, nor one that names a subcommand as it.
		{"a dash-led prompt is still the prompt", "--help output has a typo"},
		{"a subcommand's name is still the prompt", "resume"},
		{"a prompt's spacing is kept", "  two  spaces "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := RunLauncher(t, d.Agent, d.Paths, tc.prompt), argv(d.Prompt(tc.prompt)...); !slices.Equal(got, want) {
				t.Fatalf("%s argv = %#v, want %#v", d.Agent, got, want)
			}
		})
	}
	t.Run("no prompt passes none", func(t *testing.T) {
		if got, want := RunLauncher(t, d.Agent, d.Paths, ""), argv(); !slices.Equal(got, want) {
			t.Fatalf("%s argv = %#v, want %#v", d.Agent, got, want)
		}
	})
	t.Run("a prompt over the limit is a pointer to its file", func(t *testing.T) {
		large := LargePrompt()
		got := RunLauncher(t, d.Agent, d.Paths, large)
		// Where the prompt goes in the CLI's argv, and what comes before it
		// there (a flag's `--interactive=`, say).
		form := argv(d.Prompt("\x00")...)
		if len(got) != len(form) {
			t.Fatalf("%s argv = %d arguments, want %d", d.Agent, len(got), len(form))
		}
		last := len(form) - 1
		prefix, _, _ := strings.Cut(form[last], "\x00")
		pointer := strings.TrimPrefix(got[last], prefix)
		if !slices.Equal(got, argv(d.Prompt(pointer)...)) {
			t.Fatalf("%s argv = %.200q, want the prompt's place to hold a pointer", d.Agent, got)
		}
		if len(pointer) > 1024 || !strings.Contains(pointer, "prompt ("+strconv.Itoa(len(large))+" bytes)") ||
			!strings.Contains(pointer, "Read the whole file") {
			t.Fatalf("%s's first message = %.300q, want a pointer that names the prompt's file", d.Agent, pointer)
		}
	})
	t.Run("a resume drops the prompt", func(t *testing.T) {
		if got, want := RunLauncher(t, d.Agent, d.Paths, "fix the failing tests", "--resume"), argv(d.Resume...); !slices.Equal(got, want) {
			t.Fatalf("%s argv = %#v, want %#v", d.Agent, got, want)
		}
	})
	t.Run("an argument after the command is ignored", func(t *testing.T) {
		want := argv(d.Prompt("fix the failing tests")...)
		if got := RunLauncher(t, d.Agent, d.Paths, "fix the failing tests", "--model", "a model"); !slices.Equal(got, want) {
			t.Fatalf("%s argv = %#v, want %#v", d.Agent, got, want)
		}
		if got := RunLauncher(t, d.Agent, d.Paths, "fix the failing tests", "--resume", "--model"); !slices.Equal(got, argv(d.Resume...)) {
			t.Fatalf("%s resume argv = %#v, want %#v", d.Agent, got, argv(d.Resume...))
		}
	})
}
