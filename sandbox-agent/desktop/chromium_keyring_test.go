package desktop

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Every launch of the image's Chromium, headless or on the desktop, encrypts
// its cookies and passwords with Chromium's built-in key rather than one from a
// Secret Service.
// Every shell has the desktop's session bus, and on an image with
// gnome-keyring, asking it for a key starts gcr-prompter to create a keyring,
// so a headless browser hangs and a headed one opens on that dialog.
func TestChromiumNeverAsksTheSessionKeyring(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher hooks are POSIX shell")
	}
	hooks, err := filepath.Glob("../features/browser/chromium.d/*")
	if err != nil || len(hooks) == 0 {
		t.Fatalf("find hooks: %v (%d found)", err, len(hooks))
	}
	cases := []struct {
		name    string
		display string
		args    []string
	}{
		{name: "headless", display: ":0", args: []string{"--headless", "--dump-dom", "http://127.0.0.1/"}},
		{name: "new headless", display: ":0", args: []string{"--headless=new"}},
		{name: "headed on the desktop", display: ":0"},
		{name: "no display", display: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Source every hook as the launcher does, with the browser's
			// arguments in "$@".
			script := `CHROMIUM_FLAGS=""; for f in $HOOKS; do . "$f"; done; printf '%s' "$CHROMIUM_FLAGS"`
			//nolint:gosec // The hook paths and arguments are this test's own fixtures.
			cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", script, "chromium"}, c.args...)...)
			cmd.Env = []string{
				"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin", "DISPLAY=" + c.display,
				"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/discobox/session/bus",
				"HOOKS=" + strings.Join(hooks, " "),
			}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run hooks: %v", err)
			}
			if !strings.Contains(" "+string(out)+" ", " --password-store=basic ") {
				t.Fatalf("CHROMIUM_FLAGS = %q, want --password-store=basic", out)
			}
		})
	}
}
