package terminal

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// linkedClaudeDirectory is a home whose .claude is a link to target, holding a
// login made in the box.
func linkedClaudeDirectory(t *testing.T, home, target, link string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("making a symlink needs a privilege Windows withholds")
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(target, filepath.Base(credentialsPath))
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"HAND"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A link that stays in the home is followed, an absolute one included, and
// stays a link.
func TestInstallFollowsALinkThatStaysInTheHome(t *testing.T) {
	for _, absolute := range []bool{true, false} {
		home := t.TempDir()
		target := filepath.Join(home, "dotfiles", "claude")
		link := filepath.Join("dotfiles", "claude")
		if absolute {
			link = target
		}
		path := linkedClaudeDirectory(t, home, target, link)
		if err := credentialsInstaller(home).EnsureInstalled(t.Context(), credentialsHarness(), "", nil); err != nil {
			t.Fatalf("absolute %v: %v", absolute, err)
		}
		oauth := readJSON(t, path)["claudeAiOauth"].(map[string]any)
		if got := oauth["accessToken"]; got != "sk-ant-oat01-sentinel" {
			t.Errorf("absolute %v: accessToken = %q, want the delivered sentinel", absolute, got)
		}
		if info, err := os.Lstat(filepath.Join(home, ".claude")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("absolute %v: .claude is no longer a link: %v", absolute, err)
		}
	}
}

// A file that a link takes out of the home is neither read nor written, and a
// terminal still launches.
func TestInstallLeavesAFileALinkTakesOutOfTheHome(t *testing.T) {
	for _, relative := range []bool{true, false} {
		parent := t.TempDir()
		home, outside := filepath.Join(parent, "home"), filepath.Join(parent, "outside")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		link := outside
		if relative {
			link = filepath.Join("..", "outside")
		}
		path := linkedClaudeDirectory(t, home, outside, link)
		installer := credentialsInstaller(home)
		if err := installer.EnsureInstalled(t.Context(), credentialsHarness(), "", nil); err != nil {
			t.Fatalf("relative %v: %v", relative, err)
		}
		_, err := installer.RestoreSecretFiles(t.Context(), credentialsHarness(), nil)
		if !errors.Is(err, errLinksOutOfHome) {
			t.Errorf("relative %v: restore error = %v, want errLinksOutOfHome", relative, err)
		}
		if got := readJSON(t, path)["claudeAiOauth"].(map[string]any)["accessToken"]; got != "HAND" {
			t.Errorf("relative %v: the file outside the home was written: %q", relative, got)
		}
	}
}

// Only another holder is waited for: a lock that can't be opened fails at once.
func TestLockCredentialsFailsAtOnceWhenTheLockCannotBeOpened(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := lockCredentials(t.Context(), home, nil, time.Minute); err == nil {
		t.Fatal("locking under a .config that is a file succeeded")
	}
	if waited := time.Since(start); waited > 30*time.Second {
		t.Fatalf("it took %s", waited)
	}
}
