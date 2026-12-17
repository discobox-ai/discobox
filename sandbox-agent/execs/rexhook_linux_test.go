package execs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// The hook goes first in each startup file, once, however often it is
// installed, and keeps what the file held.
func TestInstallRestoreHooks(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"etc/zsh", "etc/fish"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	profile := filepath.Join(root, "etc/profile")
	if err := os.WriteFile(profile, []byte("echo profile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := installRestoreHooks(root); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		profile:                               restoreHookLine + "echo profile\n",
		filepath.Join(root, "etc/zsh/zshenv"): restoreHookLine,
		filepath.Join(root, restoreHookPath):  string(restoreHookSh),
		filepath.Join(root, "etc/fish/conf.d/00-discobox-restore.fish"): string(restoreHookFish),
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

// Both hooks name the unit whose cgroup makes a shell a restored one, and the
// POSIX hook does nothing in a shell outside it.
func TestRestoreHooksActOnlyInRexsCgroup(t *testing.T) {
	for _, hook := range [][]byte{restoreHookSh, restoreHookFish} {
		if !strings.Contains(string(hook), "*/"+rexexec.Unit) {
			t.Fatalf("the hook does not name %s:\n%s", rexexec.Unit, hook)
		}
	}
	for _, shell := range []string{"sh", "bash", "zsh"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(t.Context(), path, "-c", ". ./restorehook/restore-hook.sh; echo ran")
		cmd.Env = []string{"DISCOBOX_EXEC_ID=ex_test", "PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "ran" {
			t.Fatalf("%s: %q, %v", shell, out, err)
		}
	}
}
