package claudecode

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
)

// The launcher prepares local trust and onboarding under the lock the
// agent's handoff holds, so it never restores a raw login over a sentinel the
// handoff just installed.
func TestInitializationWaitsForCredentialHandoffLock(t *testing.T) {
	for _, bin := range []string{"node", "flock", "sh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " unavailable")
		}
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "discobox")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".claude.json")
	const initial = `{"primaryApiKey":"newer-local-fixture"}`
	if err := os.WriteFile(state, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	hold := exec.CommandContext(t.Context(), "flock", "-x", filepath.Join(dir, "harness-capture.lock"), "sh", "-c", "echo locked; cat >/dev/null") //nolint:gosec // Fixed test command and an isolated temporary lock path.
	input, err := hold.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := hold.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if ready, err := bufio.NewReader(output).ReadString('\n'); err != nil || ready != "locked\n" {
		t.Fatalf("lock holder: %q %v", ready, err)
	}
	// The launcher's preparation, as the launcher runs it.
	box := harnesstest.Stage(t, ".").Install(t, nil)
	launchStub := "#!/bin/sh\nexit 0\n"
	box.Stub(t, "claude", launchStub)
	cmd := box.Command(t, box.Launcher)
	cmd.Env = append(cmd.Env, "HOME="+home)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("initializer did not wait for lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	raw, err := os.ReadFile(state)
	if err != nil || string(raw) != initial {
		t.Fatal("state changed while handoff lock held")
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := hold.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(state)
	if err != nil || !strings.Contains(string(raw), `"hasCompletedOnboarding": true`) {
		t.Fatal("initialization did not run after handoff released the lock")
	}
}

// An in-place upgrade keeps the old launcher but replaces its capture command.
func TestLegacyLauncherStartsWithTheNewCapture(t *testing.T) {
	harnesstest.RequireNode(t)
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock unavailable")
	}
	box := harnesstest.Stage(t, ".").Install(t, nil)
	box.Stub(t, "claude", "#!/bin/sh\nprintf 'claude started\\n'\n")
	legacy, err := os.ReadFile("testdata/legacy-launch.sh")
	if err != nil {
		t.Fatal(err)
	}
	launcher := strings.NewReplacer(
		"/usr/local/libexec/discobox/claude-code-capture", box.Path("/usr/local/libexec/discobox/claude-code-capture"),
		"/.discobox/data-per-source/primary", filepath.Join(box.Home, "no-source"),
	).Replace(string(legacy))
	const legacyPath = "/legacy-harness-run"
	if err := os.WriteFile(box.Path(legacyPath), []byte(launcher), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := box.Command(t, legacyPath)
	out, err := cmd.Output()
	if err != nil || string(out) != "claude started\n" {
		t.Fatalf("legacy launcher = %q, %v", out, err)
	}
	state, err := os.ReadFile(filepath.Join(box.Home, ".claude.json"))
	if err != nil || !strings.Contains(string(state), "hasCompletedOnboarding") {
		t.Fatalf("legacy initialization did not configure onboarding: %s, %v", state, err)
	}
}
