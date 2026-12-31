package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The prune always names its builder: the selected one may be a pool's shared
// builder, whose cache is not the watcher's to evict.
func TestBoundBuildCachesPrunesOnlyTheWatchersBuilders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on PATH")
	}
	prune := func(builder string) string {
		return "buildx prune --builder " + builder + " --all --force --max-used-space 50000000000\n"
	}
	for _, test := range []struct {
		name, builder, fail, want string
	}{
		{name: "the daemon's own builder", builder: "own", want: "context show\n" + prune("own")},
		{name: "a separate bundle builder", builder: "discobox", want: "context show\n" + prune("own") + prune("discobox")},
		{name: "one failed prune does not skip the other", builder: "discobox", fail: "own", want: "context show\n" + prune("own") + prune("discobox")},
		{name: "build mode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			script := `#!/bin/sh
echo "$*" >> calls
case "$1 $2" in
  'context show') echo own ;;
  'buildx prune')
    if test "$4" = "$FAIL_BUILDER"; then echo "no such builder" >&2; exit 1; fi
    ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAIL_BUILDER", test.fail)
			err := boundBuildCaches(t.Context(), dir, test.builder)
			if (err != nil) != (test.fail != "") {
				t.Fatalf("boundBuildCaches = %v, want a failure: %t", err, test.fail != "")
			}
			if err != nil && !strings.Contains(err.Error(), "no such builder") {
				t.Fatalf("boundBuildCaches = %v, want what docker said", err)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if string(calls) != test.want {
				t.Fatalf("docker calls = %q, want %q", calls, test.want)
			}
		})
	}
}
