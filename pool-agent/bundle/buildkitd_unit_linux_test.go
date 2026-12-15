package bundle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The builder restarts within a boot (a new bundle, a changed unit, a rotated
// outbound), and a buildkitd that was killed leaves its network namespaces
// bind-mounted under its state root. The unit's start steps must not fail on
// one, and leave it for buildkitd to release; a dead one (the empty file a
// previous boot leaves) is removed, and the build cache beside them is kept.
func TestBuildkitdStartsOverAMountedNetworkNamespace(t *testing.T) {
	unshare := []string{"--user", "--map-root-user", "--mount", "--net"}
	if out, err := exec.CommandContext(t.Context(), "unshare", append(unshare, "true")...).CombinedOutput(); err != nil { //nolint:gosec // G204: fixed unshare flags
		t.Skipf("no user and mount namespaces here: %v: %s", err, out)
	}
	unit, err := os.ReadFile(filepath.Join("features", "pool-builder-units", "systemd", "discobox-buildkitd.service"))
	if err != nil {
		t.Fatal(err)
	}
	var cleanup []string
	for line := range strings.SplitSeq(string(unit), "\n") {
		if script, ok := strings.CutPrefix(line, "ExecStartPre=/bin/sh -c '"); ok {
			// systemd reads $$ as a literal $.
			cleanup = append(cleanup, strings.ReplaceAll(strings.TrimSuffix(script, "'"), "$$", "$"))
		}
	}
	if len(cleanup) == 0 {
		t.Fatal("no ExecStartPre shell step in the unit")
	}

	root := t.TempDir()
	netns := filepath.Join(root, "net", "cni", "leftover")
	dead := filepath.Join(root, "net", "cni", "previous-boot")
	cache := filepath.Join(root, "cache.db")
	for _, path := range []string{netns, dead, cache} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// As systemd runs them: one shell each, stopping at the first failure.
	script := `set -e
mount --bind /proc/self/ns/net "$1"
shift
for step; do /bin/sh -c "$step"; done`
	cmd := exec.CommandContext(t.Context(), "unshare", append(unshare, append([]string{"/bin/sh", "-c", script, "sh", netns}, cleanup...)...)...) //nolint:gosec // G204: the unit's own start steps, run as systemd would
	cmd.Env = append(os.Environ(), "DISCOBOX_BUILDKIT_ROOT="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the unit's start steps fail over a mounted namespace: %v\n%s", err, out)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Errorf("the build cache was not kept: %v", err)
	}
	if _, err := os.Stat(netns); err != nil {
		t.Errorf("the mounted namespace was not left for buildkitd to release: %v", err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("the previous boot's namespace was not removed: %v", err)
	}
}
