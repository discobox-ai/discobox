package antigravity

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/launchertest"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

func requireLauncherTools(t *testing.T) {
	t.Helper()
	for _, command := range []string{"sh", "jq", "flock"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s is required to run Antigravity launcher tests", command)
		}
	}
}

func shellWorkspace(t *testing.T) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "sh", "-c", "pwd -P").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func writeSession(t *testing.T, agyDir, workspace, id string, withDB bool) {
	t.Helper()
	cacheDir := filepath.Join(agyDir, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{workspace: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "last_conversations.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if withDB {
		convDir := filepath.Join(agyDir, "conversations")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(convDir, id+".db"), []byte("sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLaunchDeliversThePrompt(t *testing.T) {
	requireLauncherTools(t)
	t.Setenv("GEMINI_API_KEY", "")
	agyDir := t.TempDir()
	writeSession(t, agyDir, shellWorkspace(t), "58bc5de4-6076-44bb-a336-30f9d4c3a653", true)
	paths := map[string]string{"$HOME/.gemini/antigravity-cli": agyDir}

	launchertest.TestDelivery(t, launchertest.Delivery{
		Agent:  "agy",
		Paths:  paths,
		Flags:  []string{"--dangerously-skip-permissions"},
		Prompt: func(prompt string) []string { return []string{"--prompt-interactive=" + prompt} },
		Resume: []string{"--continue"},
	})

	t.Setenv("GEMINI_API_KEY", "test-sentinel")
	got := launchertest.RunLauncher(t, "agy", paths, "")
	want := []string{"--dangerously-skip-permissions", "--settings", `{"modelProvider":"gemini"}`}
	if !slices.Equal(got, want) {
		t.Fatalf("agy argv = %q, want %q", got, want)
	}
}

// The launcher writes its own files privately, but agy and everything it runs
// keep the box's umask: a private one breaks files shared with another user,
// such as a non-root container's bind mount.
func TestLaunchLeavesTheAgentTheBoxsUmask(t *testing.T) {
	requireLauncherTools(t)
	t.Setenv("GEMINI_API_KEY", "")
	want, err := exec.CommandContext(t.Context(), "sh", "-c", "umask").Output()
	if err != nil {
		t.Fatal(err)
	}
	got, status := launchertest.Run(t, "agy", map[string]string{"agy": "#!/bin/sh\numask\n"}, nil, "")
	if status != 0 {
		t.Fatalf("launch.sh: exit status %d", status)
	}
	if strings.TrimSpace(got) != strings.TrimSpace(string(want)) {
		t.Fatalf("agy umask = %q, want the box's %q", strings.TrimSpace(got), strings.TrimSpace(string(want)))
	}
}

func TestLaunchResumeWithNoSessionSendsThePrompt(t *testing.T) {
	requireLauncherTools(t)
	t.Setenv("GEMINI_API_KEY", "")
	prompt := "fix the failing tests"
	got := launchertest.RunLauncher(t, "agy", nil, prompt, harness.ResumeFlag)
	want := []string{"--dangerously-skip-permissions", "--prompt-interactive=" + prompt}
	if !slices.Equal(got, want) {
		t.Fatalf("agy argv with no session = %#v, want %#v", got, want)
	}
}

func TestLaunchResumeRequiresThisDirectorysSessionFile(t *testing.T) {
	requireLauncherTools(t)
	t.Setenv("GEMINI_API_KEY", "")
	prompt := "fix the tests"
	workspace := shellWorkspace(t)

	// A session recorded for another directory is not resumed here.
	otherDir := t.TempDir()
	writeSession(t, otherDir, "/workspace/other", "11111111-2222-3333-4444-555555555555", true)
	got := launchertest.RunLauncher(t, "agy", map[string]string{"$HOME/.gemini/antigravity-cli": otherDir}, prompt, harness.ResumeFlag)
	wantFresh := []string{"--dangerously-skip-permissions", "--prompt-interactive=" + prompt}
	if !slices.Equal(got, wantFresh) {
		t.Fatalf("agy argv with another directory's session = %#v, want %#v", got, wantFresh)
	}

	// A cache entry whose conversation database is missing is not resumed.
	staleDir := t.TempDir()
	writeSession(t, staleDir, workspace, "11111111-2222-3333-4444-555555555555", false)
	got = launchertest.RunLauncher(t, "agy", map[string]string{"$HOME/.gemini/antigravity-cli": staleDir}, prompt, harness.ResumeFlag)
	if !slices.Equal(got, wantFresh) {
		t.Fatalf("agy argv with missing conversation db = %#v, want %#v", got, wantFresh)
	}

	// Once this directory's conversation database exists, --resume uses --continue.
	writeSession(t, staleDir, workspace, "11111111-2222-3333-4444-555555555555", true)
	got = launchertest.RunLauncher(t, "agy", map[string]string{"$HOME/.gemini/antigravity-cli": staleDir}, prompt, harness.ResumeFlag)
	wantResume := []string{"--dangerously-skip-permissions", "--continue"}
	if !slices.Equal(got, wantResume) {
		t.Fatalf("agy argv with session = %#v, want %#v", got, wantResume)
	}
}

func TestCredentialSpendingRoutes(t *testing.T) {
	manifest, err := os.ReadFile("image.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Harness struct {
			Secrets []harness.Secret
		}
	}
	if err := json.Unmarshal(manifest, &document); err != nil {
		t.Fatal(err)
	}
	bindings := make(map[string][]secretroute.Route)
	for _, secret := range document.Harness.Secrets {
		for _, route := range secret.Routes {
			bindings[secret.Name] = append(bindings[secret.Name], secretroute.Route(route))
		}
	}
	for _, tc := range []struct {
		binding, method, url string
		allowed              bool
	}{
		{"ANTIGRAVITY_OAUTH_TOKEN", "GET", "https://www.googleapis.com/oauth2/v2/userinfo", true},
		{"ANTIGRAVITY_OAUTH_TOKEN", "GET", "https://www.googleapis.com/drive/v3/files", false},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", true},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:writeTrajectoryAcls", false},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://oauth2.googleapis.com/token", false},
		{"GEMINI_API_KEY", "POST", "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse", true},
		{"GEMINI_API_KEY", "POST", "https://generativelanguage.googleapis.com/v1beta/files", false},
		{"GEMINI_API_KEY", "POST", "https://evil.generativelanguage.googleapis.com/v1beta/models/example:generateContent", false},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		request := secretroute.Request{
			Method: tc.method,
			Host:   u.Hostname(),
			URL:    tc.url,
			Body:   func() ([]byte, bool) { return nil, true },
		}
		got, reason := secretroute.Decide([][]secretroute.Route{bindings[tc.binding]}, request)
		if got != tc.allowed {
			t.Errorf("%s %s %s allowed = %t (%s), want %t", tc.binding, tc.method, tc.url, got, reason, tc.allowed)
		}
	}
}
