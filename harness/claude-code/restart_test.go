package claudecode

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/launchertest"
)

const sessionID = "11111111-2222-3333-4444-555555555555"

// The registered restart resumes its own session when that session has a
// conversation (ADR 26-12-04-219).
func TestLaunchResumeSessionResumesThatSession(t *testing.T) {
	withConversation(t)
	got := launchertest.RunLauncher(t, "claude", nil, []string{"--resume-session", sessionID})
	if want := []string{"--resume", sessionID}; !slices.Equal(got, want) {
		t.Fatalf("claude argv = %#v, want %#v", got, want)
	}
}

// A session nobody sent a message has no conversation, and `claude --resume`
// fails on it, so the launcher continues the directory's newest instead, as
// `--resume` does, or starts fresh when there is none. A session id that is
// not one is never looked up as a path.
func TestLaunchResumeSessionWithoutItsConversationFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name         string
		conversation bool
		session      string
		want         []string
	}{
		{"another conversation is continued", true, "99999999-0000-0000-0000-000000000000", []string{"--continue"}},
		{"no conversation starts fresh", false, sessionID, nil},
		{"a path is no session", true, "../" + sessionID, []string{"--continue"}},
		{"no id is no session", false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.conversation {
				withConversation(t)
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			}
			got := launchertest.RunLauncher(t, "claude", nil, []string{"--resume-session", tc.session})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("claude argv = %#v, want %#v", got, tc.want)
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
