// Package releasepublish_test checks which failed asset uploads
// release:publish runs again, running the Taskfile's own target with gh
// stubbed.
package releasepublish_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// ghStub fails the first upload with the text in $STUB/failure, or every
// upload when $STUB/always exists. It records the files of each upload that
// succeeds, and every release edit.
const ghStub = `#!/bin/sh
case "$1 $2" in
"release upload")
  if [ -e "$STUB/always" ] || [ ! -e "$STUB/failed" ]; then
    : >"$STUB/failed"
    cat "$STUB/failure" >&2
    exit 1
  fi
  for arg; do echo "$arg" >>"$STUB/uploaded"; done ;;
"release edit") echo "$*" >>"$STUB/edited" ;;
esac
`

func TestReleasePublishRetriesTransientUploadFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	// Built here because the path `go tool -n task` prints is already deleted
	// when Go's cache is remote (GOCACHEPROG), as it is on CI.
	task := filepath.Join(t.TempDir(), "task")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", task, "github.com/go-task/task/v3/cmd/task").CombinedOutput(); err != nil {
		t.Fatalf("build task: %v\n%s", err, out)
	}
	taskfile, err := filepath.Abs(filepath.Join("..", "..", "Taskfile.yml"))
	if err != nil {
		t.Fatal(err)
	}

	const url = " (https://uploads.github.com/repos/o/r/releases/1/assets?label=&name=discobox-server-linux-amd64)"
	const release, mainBuild = "v1.2.3", "v1.2.3-main.4.gabcdef0"
	for _, tc := range []struct {
		name    string
		tag     string
		failure string
		always  bool
		publish bool
	}{
		{"main build, 408 once", mainBuild, "HTTP 408: Upload body timed out due to inactivity" + url, false, true},
		{"release, 408 once", release, "HTTP 408: Upload body timed out due to inactivity" + url, false, true},
		{"release, 503 once", release, "HTTP 503: Service Unavailable" + url, false, true},
		{"release, asset left by a failed upload", release, "HTTP 422: Validation Failed" + url + "\nReleaseAsset.name already exists", false, true},
		{"main build, 408 every time", mainBuild, "HTTP 408: Upload body timed out due to inactivity" + url, true, false},
		{"release, other 422", release, "HTTP 422: Validation Failed" + url + "\nReleaseAsset.name is invalid", false, false},
		{"release, 401", release, "HTTP 401: Bad credentials" + url, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, stub := t.TempDir(), t.TempDir()
			write := func(path, content string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			assets := []string{"release.json", "install.sh", "install.ps1", "discobox-server-linux-amd64"}
			for _, name := range assets {
				write(filepath.Join(dir, "build", "release", "bin", name), name, 0o644)
			}
			write(filepath.Join(stub, "failure"), tc.failure+"\n", 0o644)
			if tc.always {
				write(filepath.Join(stub, "always"), "", 0o644)
			}
			write(filepath.Join(stub, "bin", "gh"), ghStub, 0o755)
			// go answers "newer" for the main channel check, git names a
			// commit, and sleep makes a backoff instant.
			write(filepath.Join(stub, "bin", "go"), "#!/bin/sh\nexit 0\n", 0o755)
			write(filepath.Join(stub, "bin", "git"), "#!/bin/sh\necho abcdef0\n", 0o755)
			write(filepath.Join(stub, "bin", "sleep"), "#!/bin/sh\nexit 0\n", 0o755)

			cmd := exec.CommandContext(t.Context(), task, "-t", taskfile, "-d", dir, "release:publish")
			cmd.Env = append(os.Environ(),
				"PATH="+filepath.Join(stub, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB="+stub,
				"RELEASE_TAG="+tc.tag,
				"GITHUB_REPOSITORY=o/r",
				"GITHUB_REPOSITORY_OWNER=o",
			)
			out, err := cmd.CombinedOutput()
			if _, statErr := os.Stat(filepath.Join(stub, "failed")); statErr != nil {
				t.Fatalf("release:publish never uploaded: %v\n%s", err, out)
			}
			if (err == nil) != tc.publish {
				t.Errorf("published = %v (%v), want %v; gh said: %s", err == nil, err, tc.publish, tc.failure)
			}
			uploaded, _ := os.ReadFile(filepath.Join(stub, "uploaded"))
			for _, name := range assets {
				if strings.Contains(string(uploaded), "build/release/bin/"+name+"\n") != tc.publish {
					t.Errorf("uploaded %s = %v, want %v", name, !tc.publish, tc.publish)
				}
			}
			_, editErr := os.Stat(filepath.Join(stub, "edited"))
			if undrafted := editErr == nil; undrafted != (tc.publish && tc.tag == mainBuild) {
				t.Errorf("draft published = %v, want %v", undrafted, !undrafted)
			}
		})
	}
}
