package featurescripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// runHarnessPrompt runs core's discobox-harness-prompt with the prompt in a
// file DISCOBOX_PROMPT_FILE names (none when prompt is nil), and returns what
// it printed and its exit status.
func runHarnessPrompt(t *testing.T, prompt *string, args ...string) (string, string, int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the features provision Linux")
	}
	env := []string{"PATH=" + os.Getenv("PATH")}
	file := ""
	if prompt != nil {
		file = filepath.Join(t.TempDir(), "prompt")
		if err := os.WriteFile(file, []byte(*prompt), 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "DISCOBOX_PROMPT_FILE="+file)
	}
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{filepath.Join(features, "core", "harness-prompt")}, args...)...) //nolint:gosec // G204: the script under test, with the test's own arguments.
	cmd.Env = env
	out, err := cmd.Output()
	status := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		status = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return string(out), file, status
}

// One limit on what an argument carries, defined once (ADR 26-12-01-209 §3):
// up to it the prompt is printed byte for byte, and past it a wrapper is told
// so, or handed a pointer to the file.
func TestHarnessPromptHandsOverThePromptOrAPointer(t *testing.T) {
	const limit = 100000
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"a short prompt", "fix the failing tests"},
		// Exactly what was written: no newline added or taken, spacing kept.
		{"a prompt's own bytes", "  line one\nline two\n\n"},
		{"a dash-led prompt", "-n is not a flag"},
		{"a prompt at the limit", strings.Repeat("x", limit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, args := range [][]string{nil, {"--message"}} {
				out, _, status := runHarnessPrompt(t, &tc.prompt, args...)
				if status != 0 || out != tc.prompt {
					t.Fatalf("%v: printed %d bytes and exited %d, want the %d-byte prompt and 0", args, len(out), status, len(tc.prompt))
				}
			}
		})
	}

	over := strings.Repeat("x", limit+1)
	out, _, status := runHarnessPrompt(t, &over)
	if status != 3 || out != "" {
		t.Fatalf("over the limit: printed %d bytes and exited %d, want nothing and 3", len(out), status)
	}
	out, file, status := runHarnessPrompt(t, &over, "--message")
	if status != 0 || !strings.Contains(out, file+" ("+strconv.Itoa(len(over))+" bytes)") || !strings.Contains(out, "Read the whole file") {
		t.Fatalf("over the limit, --message: printed %q and exited %d, want a pointer naming %s", out, status, file)
	}
}

// A box with no prompt has no variable, and the wrapper gets nothing to send.
func TestHarnessPromptWithNoPromptPrintsNothing(t *testing.T) {
	for _, args := range [][]string{nil, {"--message"}} {
		if out, _, status := runHarnessPrompt(t, nil, args...); status != 0 || out != "" {
			t.Fatalf("%v: printed %q and exited %d, want nothing and 0", args, out, status)
		}
	}
}

// A prompt file that is gone fails, so the wrapper stops and says why rather
// than start the harness without its task.
func TestHarnessPromptFailsOnAMissingFile(t *testing.T) {
	prompt := "a prompt"
	cmd := exec.CommandContext(t.Context(), "sh", filepath.Join(features, "core", "harness-prompt")) //nolint:gosec // G204: the script under test.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DISCOBOX_PROMPT_FILE=" + filepath.Join(t.TempDir(), "gone")}
	if err := cmd.Run(); err == nil {
		t.Fatal("a missing prompt file printed nothing and succeeded")
	}
	if _, _, status := runHarnessPrompt(t, &prompt, "--bogus"); status != 2 {
		t.Fatalf("an unknown flag exited %d, want 2", status)
	}
}
