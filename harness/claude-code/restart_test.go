package claudecode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/launchertest"
	"github.com/discobox-ai/discobox/pkg/programresume"
)

const sessionID = "11111111-2222-3333-4444-555555555555"

// The reported argv resumes its own session when that session has a
// conversation (ADR 26-12-04-219).
func TestLaunchResumeSessionResumesThatSession(t *testing.T) {
	withConversation(t)
	got := launchertest.RunLauncher(t, "claude", nil, []string{"--resume-session", sessionID})
	if want := []string{"--resume", sessionID}; !slices.Equal(got, want) {
		t.Fatalf("claude argv = %#v, want %#v", got, want)
	}
}

// A session nobody sent a message has no conversation, and `claude --resume`
// fails on it, so the launcher starts fresh, with the prompt the report
// carries when it carries one: that prompt was never sent. It never continues
// the directory's newest conversation, which may be another terminal's. A
// session id that is not one is never looked up as a path.
func TestLaunchResumeSessionWithoutItsConversationStartsFresh(t *testing.T) {
	for _, tc := range []struct {
		name         string
		conversation bool
		args         []string
		want         []string
	}{
		{"another conversation is not continued", true, []string{"99999999-0000-0000-0000-000000000000"}, nil},
		{"no conversation starts fresh", false, []string{sessionID}, nil},
		{"the prompt it carries is sent", false, []string{sessionID, "fix the tests"}, []string{"--", "fix the tests"}},
		{"a saved session does not send it again", true, []string{sessionID, "fix the tests"}, []string{"--resume", sessionID}},
		{"a path is no session", true, []string{"../" + sessionID}, nil},
		{"no id is no session", false, []string{""}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.conversation {
				withConversation(t)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			}
			got := launchertest.RunLauncher(t, "claude", nil, append([]string{"--resume-session"}, tc.args...))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("claude argv = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// The launcher hands the hook the prompt it starts claude on, and no prompt
// to a claude it resumes, whose session already has it.
func TestLaunchHandsTheHookItsPrompt(t *testing.T) {
	stub := `printf '%s\n' "${DISCOBOX_CLAUDE_CODE_PROMPT-unset}"`
	for _, tc := range []struct {
		name         string
		conversation bool
		args         []string
		want         string
	}{
		{"a first start", false, []string{"fix", "the", "tests"}, "fix the tests"},
		{"a fresh start from a report", false, []string{"--resume-session", sessionID, "fix the tests"}, "fix the tests"},
		{"a resumed session", true, []string{"--resume-session", sessionID, "fix the tests"}, "unset"},
		{"a continued one", true, []string{"--resume", "fix the tests"}, "unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.conversation {
				withConversation(t)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			}
			t.Setenv("DISCOBOX_CLAUDE_CODE_PROMPT", "inherited")
			out, status := launchertest.Run(t, "claude", map[string]string{"claude": stub}, nil, tc.args)
			if got := strings.TrimSuffix(out, "\n"); status != 0 || got != tc.want {
				t.Fatalf("claude saw prompt %q (status %d), want %q", got, status, tc.want)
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
	if got := launchertest.RunLauncher(t, "claude", nil, []string{"--resume-session", sessionID}); got != nil {
		t.Fatalf("claude argv = %#v, want a fresh start", got)
	}
}

// The launcher keeps the terminal's OSC 7577 token from claude, and so from
// every command claude runs, and hands it to the SessionStart hook in a file
// only the user can read.
func TestLaunchKeepsTheTokenFromClaude(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(programresume.TokenEnv, "dummy-token-replace-me")
	stub := `printf '%s\n' "${` + programresume.TokenEnv + `-unset}" "$DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE"`
	out, status := launchertest.Run(t, "claude", map[string]string{"claude": stub}, nil, nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if status != 0 || len(lines) != 2 || lines[0] != "unset" {
		t.Fatalf("claude saw %q (status %d), want no token and the token's file", out, status)
	}
	info, err := os.Stat(lines[1])
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v, want 0600", info.Mode().Perm())
	}
	if token, _ := os.ReadFile(lines[1]); string(token) != "dummy-token-replace-me" {
		t.Fatalf("token file holds %q, want the terminal's token", token)
	}
}
