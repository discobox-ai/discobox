package claudecode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/launchertest"
)

const sessionID = "11111111-2222-3333-4444-555555555555"

// The reported argv resumes its own session when that session has a
// conversation (ADR 26-12-04-219).
func TestLaunchResumeSessionResumesThatSession(t *testing.T) {
	withConversation(t)
	got := launchertest.RunLauncher(t, "claude", nil, "", "--resume-session", sessionID)
	if want := []string{"--resume", sessionID}; !slices.Equal(got, want) {
		t.Fatalf("claude argv = %#v, want %#v", got, want)
	}
}

// A session nobody sent a message has no conversation, and `claude --resume`
// fails on it, so the launcher starts fresh. The session claude started on
// the box's prompt is reported with `--startup`, and its fresh start sends the
// prompt from the prompt file, which was never sent, whatever its length or
// lines; any other starts with none. It never continues the directory's newest
// conversation, which may be another terminal's. A session id that is not one
// is never looked up as a path.
func TestLaunchResumeSessionWithoutItsConversationStartsFresh(t *testing.T) {
	multiline := "fix the tests:\n\n- all of them\n- now"
	for _, tc := range []struct {
		name         string
		conversation bool
		args         []string
		want         []string
	}{
		{"another conversation is not continued", true, []string{"99999999-0000-0000-0000-000000000000"}, nil},
		{"no conversation starts fresh", false, []string{sessionID}, nil},
		{"the startup session sends the box's prompt", false, []string{sessionID, "--startup"}, []string{"--", multiline}},
		{"a saved session does not send it again", true, []string{sessionID, "--startup"}, []string{"--resume", sessionID}},
		{"a path is no session", true, []string{"../" + sessionID}, nil},
		{"no id is no session", false, []string{""}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.conversation {
				withConversation(t)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			}
			stub := `[ "$#" -eq 0 ] || printf '%s\0' "$@"`
			out, status := launchertest.Run(t, "claude", map[string]string{"claude": stub}, nil, multiline, append([]string{"--resume-session"}, tc.args...)...)
			var got []string
			if out != "" {
				got = strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
			}
			if status != 0 || !slices.Equal(got, tc.want) {
				t.Fatalf("claude argv = %#v (status %d), want %#v", got, status, tc.want)
			}
		})
	}
}

// The launcher tells the hook when the session claude starts is on the box's
// prompt, and not for a claude it resumes, whose session already has it.
func TestLaunchTellsTheHookOfTheStartupSession(t *testing.T) {
	stub := `printf '%s\n' "${DISCOBOX_CLAUDE_CODE_STARTUP-unset}"`
	for _, tc := range []struct {
		name         string
		conversation bool
		prompt       string
		args         []string
		want         string
	}{
		{"a first start", false, "fix the tests", nil, "1"},
		{"a first start with no prompt", false, "", nil, "unset"},
		{"a fresh start from a startup report", false, "fix the tests", []string{"--resume-session", sessionID, "--startup"}, "1"},
		{"a fresh start from another report", false, "fix the tests", []string{"--resume-session", sessionID}, "unset"},
		{"a resumed session", true, "fix the tests", []string{"--resume-session", sessionID, "--startup"}, "unset"},
		{"a continued one", true, "fix the tests", []string{"--resume"}, "unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.conversation {
				withConversation(t)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			}
			t.Setenv("DISCOBOX_CLAUDE_CODE_STARTUP", "inherited")
			out, status := launchertest.Run(t, "claude", map[string]string{"claude": stub}, nil, tc.prompt, tc.args...)
			if got := strings.TrimSuffix(out, "\n"); status != 0 || got != tc.want {
				t.Fatalf("claude saw %q (status %d), want %q", got, status, tc.want)
			}
		})
	}
}

// The session's conversation is found where Claude Code keeps it for this
// directory, and only there.
func TestLaunchResumeSessionLooksOnlyInThisDirectory(t *testing.T) {
	config := t.TempDir()
	other := filepath.Join(config, "projects", "-workspace-other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, sessionID+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	if got := launchertest.RunLauncher(t, "claude", nil, "", "--resume-session", sessionID); got != nil {
		t.Fatalf("claude argv = %#v, want a fresh start", got)
	}
}
