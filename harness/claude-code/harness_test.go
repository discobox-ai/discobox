package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
	"github.com/discobox-ai/discobox/internal/harnessbundle"
)

// label is the generated manifest label.
func label(t *testing.T) harness.ImageMetadata {
	t.Helper()
	var image harness.ImageMetadata
	if err := json.Unmarshal(harnesstest.Stage(t, ".").Label(), &image); err != nil {
		t.Fatal(err)
	}
	return image
}

// launcher is the generated discobox-harness-run.
func launcher(t *testing.T) string {
	t.Helper()
	return string(harnesstest.Stage(t, ".").FeatureFile(t, harnessbundle.LauncherSource))
}

// managedSettings is the generated managed settings: the command hooks.
func managedSettings(t *testing.T) []byte {
	t.Helper()
	return harnesstest.Stage(t, ".").Installed(t, "/etc/claude-code/managed-settings.json")
}

func TestImageDisablesClaudeAIConnectorsByDefault(t *testing.T) {
	image := label(t)
	if image.Harness == nil {
		t.Fatal("image has no harness metadata")
	}
	for _, file := range image.Harness.Files {
		if file.Path != ".claude/settings.json" {
			continue
		}
		var settings struct {
			DisableClaudeAIConnectors bool `json:"disableClaudeAiConnectors"`
		}
		if err := json.Unmarshal([]byte(file.Content), &settings); err != nil {
			t.Fatal(err)
		}
		if !settings.DisableClaudeAIConnectors {
			t.Fatal("default Claude Code settings must disable claude.ai connectors")
		}
		return
	}
	t.Fatal("image has no default .claude/settings.json")
}

func TestImageLaunchesClaudeWithSourceScopedMemory(t *testing.T) {
	image := label(t)
	// The manifest names its run command: the base's dispatcher given this
	// harness's id, which runs the launcher installed under that id
	// (ADR 26-12-01-878 §2).
	if run, relaunch := []string{harness.RunCommand, "claude-code"}, []string{harness.RunCommand, "claude-code", harness.ResumeFlag}; !slices.Equal(image.Harness.RunCommand, run) || !slices.Equal(image.Harness.RelaunchCommand, relaunch) {
		t.Fatalf("manifest names run=%v relaunch=%v, want run=%v relaunch=%v",
			image.Harness.RunCommand, image.Harness.RelaunchCommand, run, relaunch)
	}
	if got, want := harnesstest.Stage(t, ".").Installs(harnessbundle.LauncherSource), "/usr/local/libexec/discobox/claude-code-run"; got != want {
		t.Fatalf("the feature installs the launcher at %q, want %q", got, want)
	}
	// The resume half of the convention, and the prompt that trails it on
	// every launch (ADR 0086 §4), are TestLaunchJoinsThePromptWords's; the
	// memory half is TestLaunchKeysMemoriesByUID's.
	script := launcher(t)
	for _, required := range []string{"--executable 'claude'", "--resume '--continue'", "discobox_harness_memory_managed_setting"} {
		if !strings.Contains(script, required) {
			t.Errorf("launcher is missing %q:\n%s", required, script)
		}
	}
}

// Where Claude Code keeps its memory and its temp tree is the sandbox's
// environment, not the launcher's: a `claude` typed into any shell has to find
// the same memory and the same scratchpads as the harness terminal does. The
// memory path names the uid, so the image's static managed settings leave it
// to the drop-in the launcher records (TestLaunchKeysMemoriesByUID); an
// unkeyed path there would be the one every uid collides on.
func TestClaudeStorageIsEnvironmental(t *testing.T) {
	raw := managedSettings(t)
	var settings struct {
		AutoMemoryDirectory *string `json:"autoMemoryDirectory"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.AutoMemoryDirectory != nil {
		t.Errorf("managed settings set autoMemoryDirectory %q, which no uid partition can be named in", *settings.AutoMemoryDirectory)
	}

	image := label(t)
	tmp := image.Env["CLAUDE_CODE_TMPDIR"]
	if tmp == "" {
		t.Fatal("image env does not set CLAUDE_CODE_TMPDIR")
	}
	var persisted bool
	for _, volume := range image.Volumes {
		if volume.Path == tmp && volume.Volume == harness.VolumeData && !volume.ExcludeFromExport {
			persisted = true
		}
	}
	if !persisted {
		t.Errorf("CLAUDE_CODE_TMPDIR %q is not a data volume that travels on export: %#v", tmp, image.Volumes)
	}

	script := launcher(t)
	for _, launchOnly := range []string{"CLAUDE_CODE_TMPDIR", "--settings"} {
		if strings.Contains(script, launchOnly) {
			t.Errorf("the launcher sets %s, which a plain `claude` would not get", launchOnly)
		}
	}
}

// A discobox's terminal draws OSC 8 links (termpane keeps them), and the
// console's exec is given TERM=xterm-256color and nothing that says so. Claude
// Code does not read that as a terminal that takes hyperlinks, so it prints a
// markdown link as plain text. FORCE_HYPERLINK is the variable it reads first.
// It is the image's env rather than the launcher's, so a `claude` typed into a
// shell links too.
func TestImageSaysTheTerminalTakesHyperlinks(t *testing.T) {
	image := label(t)
	if got := image.Env["FORCE_HYPERLINK"]; got != "1" {
		t.Errorf("image env FORCE_HYPERLINK = %q, want \"1\": Claude Code does not write OSC 8 links for TERM alone", got)
	}
	if strings.Contains(launcher(t), "FORCE_HYPERLINK") {
		t.Error("the launcher sets FORCE_HYPERLINK, which a plain `claude` would not get")
	}
}

// The list is Claude Code's own hook lifecycle table, which is published with
// the docs and readable as Markdown at
// https://docs.claude.com/en/docs/claude-code/hooks.md. Last checked against
// 2.1.278, which defines 33 events. A CLI that grows one is drift, not a
// failure of this image: the store hands a sandbox the newest version it has
// (ADR 0114), so the settings file is only complete for as long as nobody
// adds an event. Re-read that table when this test fails.
func TestManagedSettingsPublishesEverySupportedEvent(t *testing.T) {
	data := managedSettings(t)
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("parse managed settings: %v", err)
	}
	wantEvents := []string{
		"SessionStart", "Setup", "InstructionsLoaded", "UserPromptSubmit", "UserPromptExpansion",
		"MessageDisplay", "PreToolUse", "PermissionRequest", "PostToolUse", "PostToolUseFailure",
		"PostToolBatch", "PermissionDenied", "Notification", "SubagentStart", "SubagentStop",
		"TaskCreated", "TaskCompleted", "Stop", "StopFailure", "TeammateIdle", "ConfigChange",
		"CwdChanged", "DirectoryAdded", "FileChanged", "WorktreeCreate", "WorktreeRemove",
		"PreCompact", "PostCompact", "PreModelSwitch", "PostModelSwitch", "SessionEnd",
		"Elicitation", "ElicitationResult",
	}
	if len(settings.Hooks) != len(wantEvents) {
		t.Fatalf("events = %d, want %d", len(settings.Hooks), len(wantEvents))
	}
	for _, event := range wantEvents {
		groups := settings.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("event %s = %#v, want one command hook", event, groups)
		}
		hook := groups[0].Hooks[0]
		wantCommand := "discobox-hook-publish --provider claude-code --event " + event
		if hook.Type != "command" || hook.Command != wantCommand || hook.Timeout <= 0 {
			t.Fatalf("event %s hook = %#v, want command %q with timeout", event, hook, wantCommand)
		}
	}
}

// TestLaunchJoinsThePromptWords covers the wrapper's half of the harness-run
// convention (ADR 0086 §3): the command is typed, so the login shell splits the
// prompt before the launcher sees it, and the launcher hands `claude` the one
// prompt it takes as a positional rather than its first word.
func TestLaunchJoinsThePromptWords(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"split words are one prompt", []string{"fix", "the", "failing", "tests"}, []string{"--", "fix the failing tests"}},
		{"an already quoted prompt is unchanged", []string{"fix the failing tests"}, []string{"--", "fix the failing tests"}},
		{"no prompt passes none", nil, nil},
		// A prompt is text: one that starts with a dash must not reach
		// claude as an option.
		{"a dash-led prompt is still the prompt", []string{"--help output has a typo"}, []string{"--", "--help output has a typo"}},
		{"a dash-led split prompt is still the prompt", []string{"-v", "should", "print", "the", "version"}, []string{"--", "-v should print the version"}},
		// A resumed session already carries the prompt (ADR 0086 §4), so the
		// launcher replaces it rather than sending it a second time.
		{"a resume replaces the prompt", []string{harness.ResumeFlag, "fix", "the", "failing", "tests"}, []string{"--continue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harnesstest.RequireNode(t)
			box := harnesstest.Stage(t, ".").Install(t, nil)
			box.Stub(t, "claude", harnesstest.ArgvStub)
			// A conversation to continue, so a resume is one.
			withConversation(t, box)
			got := box.Argv(t, tc.args...)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("claude argv = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestLaunchKeysMemoriesByUID runs the launcher against a source-data mount:
// memories land in the running uid's partition, so sandboxes on one source
// share them only when they agree on a uid, and memories written before the
// partition existed are carried over to the uid that owns them. The path is
// recorded as a managed-settings drop-in rather than passed to this one
// `claude`, so every later `claude` in the sandbox gets it too.
func TestLaunchKeysMemoriesByUID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the partition is named by a POSIX uid, and os.Getuid is -1 on Windows")
	}
	sourceData := t.TempDir()
	dropIns := filepath.Join(t.TempDir(), "managed-settings.d")
	paths := map[string]string{
		harnesstest.SourceDataPath:            sourceData,
		"/etc/claude-code/managed-settings.d": dropIns,
	}
	legacy := filepath.Join(sourceData, "harnesses", "claude-code", "memories")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "MEMORY.md"), []byte("- remembered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	partition := filepath.Join(sourceData, "users", strconv.Itoa(os.Getuid()))
	memories := filepath.Join(partition, "harnesses", "claude-code", "memories")

	if got, want := harnesstest.RunLauncher(t, "claude", paths, []string{"hi"}), []string{"--", "hi"}; !slices.Equal(got, want) {
		t.Fatalf("claude argv = %#v, want %#v", got, want)
	}
	raw, err := os.ReadFile(filepath.Join(dropIns, "discobox-memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		AutoMemoryDirectory string `json:"autoMemoryDirectory"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatalf("drop-in %q: %v", raw, err)
	}
	if settings.AutoMemoryDirectory != memories {
		t.Fatalf("drop-in autoMemoryDirectory = %q, want %q", settings.AutoMemoryDirectory, memories)
	}
	carried, err := os.ReadFile(filepath.Join(memories, "MEMORY.md"))
	if err != nil || string(carried) != "- remembered\n" {
		t.Fatalf("legacy memories were not carried over: %q, %v", carried, err)
	}
	info, err := os.Stat(partition)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("uid partition mode = %v, want 0700", perm)
	}
	// A later launch finds the partition and does not carry the legacy tree
	// over a second time on top of what it has since written.
	if err := os.WriteFile(filepath.Join(legacy, "MEMORY.md"), []byte("- stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	harnesstest.RunLauncher(t, "claude", paths, nil)
	if carried, _ := os.ReadFile(filepath.Join(memories, "MEMORY.md")); string(carried) != "- remembered\n" {
		t.Fatalf("second launch rewrote the partition: %q", carried)
	}
}

// Claude Code's vocabulary is the canonical one (ADR 0146 §1), so every event
// this image publishes is its own canonical name. The mapping never rewrites
// one, and this is what says so.
func TestEveryPublishedEventIsItsOwnCanonicalName(t *testing.T) {
	raw := managedSettings(t)
	var settings struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if len(settings.Hooks) == 0 {
		t.Fatal("managed settings publish no hooks")
	}
	for event := range settings.Hooks {
		provider := harnesstest.Stage(t, ".").Declaration().Hooks.Provider
		if got := harness.CanonicalHookEvent(provider, event); got != event {
			t.Errorf("CanonicalHookEvent(%s, %s) = %q, want %q", provider, event, got, event)
		}
	}
}

// The image's settings open Claude Code in bypass mode, and a .claude.json that
// has not seen Claude Code's offer to make auto mode the default opens on that
// offer instead, whose first choice switches bypass off. The template marks it
// seen, so a sandbox starts in the mode its settings say.
func TestLauncherInitializesLocalState(t *testing.T) {
	harnesstest.RequireNode(t)
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "claude", harnesstest.ArgvStub)
	box.Argv(t, "hi")
	raw, err := os.ReadFile(filepath.Join(box.Home, ".claude.json"))
	if err != nil {
		t.Fatalf("the launch prepared no local state: %v", err)
	}
	var state struct {
		HasCompletedOnboarding  bool `json:"hasCompletedOnboarding"`
		HasSeenAutoDefaultNudge bool `json:"hasSeenAutoDefaultNudge"`
		Projects                map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(box.Home)
	if err != nil {
		t.Fatal(err)
	}
	if !state.HasCompletedOnboarding || !state.HasSeenAutoDefaultNudge || !state.Projects[cwd].HasTrustDialogAccepted {
		t.Fatalf("local state = %s, want onboarding done, the auto-mode offer seen and %s trusted", raw, cwd)
	}
}

// Anthropic's API takes one login at many endpoints, and only inference answers
// for whether it is alive: the self-hosted runner poll refuses a subscription
// login that works, and event logging accepts whatever it is sent. Both
// credentials name /v1/messages, so neither of those draws or clears the
// sign-in band (ADR 26-10-13-595). Anthropic refuses a revoked login there
// with 403 permission_error, which Claude Code reads as a dead login, so both
// declare 403 a refusal (ADR 26-12-01-379 §4).
func TestImageScopesRejectionsToInference(t *testing.T) {
	image := label(t)
	if image.Harness == nil || len(image.Harness.Secrets) != 2 {
		t.Fatalf("manifest secrets = %#v, want the API key and the subscription login", image.Harness)
	}
	for _, secret := range image.Harness.Secrets {
		scope := secret.RejectionScope
		if len(scope) != 1 || scope[0].Host != "api.anthropic.com" || !slices.Equal(scope[0].Paths, []string{"/v1/messages"}) || !slices.Equal(scope[0].Statuses, []int{403}) {
			t.Errorf("%s rejectionScope = %#v, want api.anthropic.com /v1/messages refused by 403", secret.Name, scope)
		}
		for _, rule := range scope {
			if err := rule.Validate(); err != nil {
				t.Errorf("%s: %v", secret.Name, err)
			}
		}
	}
}

// The installed paths are quoted where the launcher names them: a box whose
// runtime is installed under a directory with spaces and dollar signs still
// launches, and its preparation runs.
func TestLaunchInitializerPathsAreLiteral(t *testing.T) {
	harnesstest.RequireNode(t)
	root := filepath.Join(t.TempDir(), "source with spaces and $dollars")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	box := harnesstest.Stage(t, ".").Install(t, map[string]string{"/usr/local/libexec/discobox": filepath.Join(root, "libexec")})
	box.Stub(t, "claude", harnesstest.ArgvStub)
	if got := box.Argv(t, "fixture prompt"); !slices.Equal(got, []string{"--", "fixture prompt"}) {
		t.Fatalf("launcher argv = %#v", got)
	}
	if _, err := os.Stat(filepath.Join(box.Home, ".claude.json")); err != nil {
		t.Fatalf("preparation did not run: %v", err)
	}
}

// withConversation records a Claude Code conversation for the directory the
// launcher runs in (the box's home), in the box's ~/.claude:
// projects/<the cwd with every character outside [A-Za-z0-9] made "-">.
func withConversation(t *testing.T, box *harnesstest.Box) {
	t.Helper()
	cwd, err := filepath.EvalSymlinks(box.Home)
	if err != nil {
		t.Fatal(err)
	}
	box.Write(t, ".claude/projects/"+regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")+"/11111111-2222-3333-4444-555555555555.jsonl", `{"type":"user"}`+"\n")
}

// TestLaunchResumeLooksInClaudeConfigDir: Claude Code keeps its projects in
// CLAUDE_CONFIG_DIR when it is set and not empty, and in ~/.claude otherwise,
// so the launcher looks where it does.
func TestLaunchResumeLooksInClaudeConfigDir(t *testing.T) {
	harnesstest.RequireNode(t)
	cwd := func(box *harnesstest.Box) string {
		resolved, err := filepath.EvalSymlinks(box.Home)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(resolved, "-")
	}
	conversation := "/11111111-2222-3333-4444-555555555555.jsonl"
	for _, tc := range []struct {
		name string
		// where the conversation is, relative to the home, and the variable
		at, config string
		want       []string
	}{
		{"set, conversation there", "config/projects", "config", []string{"--continue"}},
		{"set, conversation only in ~/.claude", ".claude/projects", "config", []string{"--", "fix the tests"}},
		{"empty, conversation in ~/.claude", ".claude/projects", "", []string{"--continue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := harnesstest.Stage(t, ".").Install(t, nil)
			box.Stub(t, "claude", harnesstest.ArgvStub)
			box.Write(t, tc.at+"/"+cwd(box)+conversation, `{"type":"user"}`+"\n")
			config := ""
			if tc.config != "" {
				config = filepath.Join(box.Home, tc.config)
			}
			box.Env("CLAUDE_CONFIG_DIR=" + config)
			if got := box.Argv(t, harness.ResumeFlag, "fix", "the", "tests"); !slices.Equal(got, tc.want) {
				t.Fatalf("claude argv = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestLaunchResumeWithNoConversationStartsFresh covers a relaunch of a primary
// whose harness never had a conversation: signed in or not, nothing was sent,
// so Claude Code has nothing to continue. `claude --continue` then prints
// "No conversation found to continue" and exits 1 (Claude Code 2.1.331), which
// leaves the user at a bare login shell. The launcher must start a fresh
// session instead, with the prompt: no conversation means it was never sent.
func TestLaunchResumeWithNoConversationStartsFresh(t *testing.T) {
	harnesstest.RequireNode(t)
	box := harnesstest.Stage(t, ".").Install(t, nil)
	// The stub behaves as Claude Code does: --continue with no conversation
	// recorded under ~/.claude/projects fails; anything else starts.
	box.Stub(t, "claude", `#!/bin/sh
printf 'claude %s\n' "$*"
if [ "${1-}" = "--continue" ] && ! ls "$HOME"/.claude/projects/*/*.jsonl >/dev/null 2>&1; then
	echo "No conversation found to continue" >&2
	exit 1
fi
`)
	out, status := box.Launch(t, harness.ResumeFlag, "fix", "the", "tests")
	got := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if status != 0 || got[len(got)-1] != "claude -- fix the tests" {
		t.Fatalf("launcher ran %#v and exited %d, want it to end in a fresh `claude` given the prompt that exits 0", got, status)
	}
}

// TestLaunchResumeContinuesOnlyThisDirectorysConversation: a conversation
// recorded for another directory is not one `claude --continue` would find
// here, so the resume starts fresh, with the prompt, rather than failing on it.
func TestLaunchResumeContinuesOnlyThisDirectorysConversation(t *testing.T) {
	harnesstest.RequireNode(t)
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "claude", harnesstest.ArgvStub)
	box.Write(t, ".claude/projects/-workspace-other/11111111-2222-3333-4444-555555555555.jsonl", `{"type":"user"}`+"\n")
	if got := box.Argv(t, harness.ResumeFlag, "fix", "the", "tests"); !slices.Equal(got, []string{"--", "fix the tests"}) {
		t.Fatalf("claude argv = %#v, want a fresh start given the prompt", got)
	}
}

// TestLaunchResumeFindsALongDirectorysConversation: Claude Code names a
// directory over 200 characters by its first 200, "-" and a hash, so the
// launcher finds its conversation by that prefix.
func TestLaunchResumeFindsALongDirectorysConversation(t *testing.T) {
	harnesstest.RequireNode(t)
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "claude", harnesstest.ArgvStub)
	long := filepath.Join(box.Home, strings.Repeat("d", 120), strings.Repeat("e", 120))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(long)
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-")
	box.Write(t, ".claude/projects/"+name[:200]+"-1a2b3c/11111111-2222-3333-4444-555555555555.jsonl", `{"type":"user"}`+"\n")
	cmd := box.Command(t, box.Launcher, harness.ResumeFlag, "fix", "the", "tests")
	cmd.Dir = long
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSuffix(string(out), "\n"); got != "--continue" {
		t.Fatalf("claude argv = %q, want the resume", got)
	}
}

// Local trust and onboarding are what Claude Code starts on, so a preparation
// that fails outright stops the launch, as a failed initializer always did.
func TestLaunchStopsWhenPreparationFails(t *testing.T) {
	staged := harnesstest.Stage(t, ".")
	box := staged.Install(t, nil)
	box.Stub(t, "claude", "#!/bin/sh\necho started\n")
	if err := os.WriteFile(box.Path(staged.Declaration().CaptureCommand()), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // The installed capture command, standing in for a broken runtime.
		t.Fatal(err)
	}
	out, status := box.Launch(t, "fix", "it")
	if status == 0 || strings.Contains(out, "started") {
		t.Fatalf("launch exited %d with %q, want it stopped before claude", status, out)
	}
}

// A resume whose session check cannot answer (the runtime fails to load) says
// so and starts fresh with the prompt, as with no session: resuming with
// nothing to resume would leave the user at the login shell.
func TestLaunchResumeStartsFreshWhenTheCheckFails(t *testing.T) {
	harnesstest.RequireNode(t)
	staged := harnesstest.Stage(t, ".")
	box := staged.Install(t, nil)
	box.Stub(t, "claude", harnesstest.ArgvStub)
	withConversation(t, box)
	capture := box.Path(staged.Declaration().CaptureCommand())
	// Preparation runs as before; only the session check fails.
	original, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capture, append([]byte("#!/bin/sh\nif [ \"$1\" = session ]; then echo 'cannot load' >&2; exit 1; fi\n"), original[len("#!/bin/sh\n"):]...), 0o755); err != nil { //nolint:gosec // The installed capture command, with a failing session check.
		t.Fatal(err)
	}
	cmd := box.Command(t, box.Launcher, harness.ResumeFlag, "fix", "the", "tests")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("launch: %v: %s", err, stderr.String())
	}
	if got := strings.TrimSuffix(string(out), "\n"); got != "--\nfix the tests" {
		t.Fatalf("claude argv = %q, want a fresh start given the prompt", got)
	}
	if !strings.Contains(stderr.String(), "could not tell whether Claude Code has a session") {
		t.Fatalf("stderr = %q, want the failed check said", stderr.String())
	}
}
