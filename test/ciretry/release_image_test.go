package ciretry_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The error depot ends with when ghcr answers 404 for a manifest it accepted a
// moment before (#2780).
const unservedManifest = `httpReadSeeker: failed open: content at https://ghcr.io/v2/discobox-ai/discobox-server/manifests/sha256:6df7dc5400abadaa5d78890d1385ec3b1fa39b0baeb1ddd8fbb3f36d48a48cd4 not found: not found`

// stubDepot puts a depot on PATH that prints line and exits 7 for its first
// failures runs and then passes, and a sleep that only records how long it was
// asked for. It returns the environment to run with, and a function that reads
// back the arguments of each depot run and the recorded sleeps.
func stubDepot(t *testing.T, line string, failures int) (env []string, calls func() (runs, sleeps []string)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("line", line+"\n")
	write("runs", "")
	write("sleeps", "")
	write("depot", `#!/bin/sh
cd "`+dir+`" || exit 99
echo "$*" >>runs
if [ "$(wc -l <runs)" -gt `+strconv.Itoa(failures)+` ]; then exit 0; fi
cat line >&2
exit 7
`)
	write("sleep", "#!/bin/sh\necho \"$*\" >>\""+dir+"/sleeps\"\n")
	lines := func(name string) []string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.FieldsFunc(string(raw), func(r rune) bool { return r == '\n' })
	}
	return append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")),
		func() ([]string, []string) { return lines("runs"), lines("sleeps") }
}

// readForTestCache returns path's content. Go reuses a cached pass until a file
// the test process itself used changes, and what a child process opens does not
// count, so a test reads here the files that only its child process opens.
func readForTestCache(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDepotBuildRetriesOnlyAnUnservedManifest(t *testing.T) {
	script := filepath.Join("..", "..", "scripts", "depot-build.sh")
	for _, tc := range []struct {
		name     string
		line     string
		failures int
		sleeps   []string
		exit     int
	}{
		{"passes at once", "", 0, nil, 0},
		{"manifest served on the second build", unservedManifest, 1, []string{"10"}, 0},
		{"manifest served on the third build", unservedManifest, 2, []string{"10", "30"}, 0},
		{"manifest never served", unservedManifest, 9, []string{"10", "30"}, 7},
		{"another repository's manifest", `httpReadSeeker: failed open: content at https://public.ecr.aws/v2/docker/library/ubuntu/manifests/sha256:6df7dc5400abadaa5d78890d1385ec3b1fa39b0baeb1ddd8fbb3f36d48a48cd4 not found: not found`, 1, nil, 7},
		{"registry error", `httpReadSeeker: failed open: unexpected status from GET request to https://ghcr.io/v2/discobox-ai/discobox-server/manifests/sha256:6df7dc5400abadaa5d78890d1385ec3b1fa39b0baeb1ddd8fbb3f36d48a48cd4: 403 Forbidden`, 1, nil, 7},
		{"failed step", `ERROR: failed to solve: process "/bin/sh -c go build" did not complete successfully: exit code: 1`, 1, nil, 7},
		{"missing base image", `ERROR: failed to solve: ghcr.io/discobox-ai/base:v1: failed to resolve source metadata for ghcr.io/discobox-ai/base:v1: ghcr.io/discobox-ai/base:v1: not found`, 1, nil, 7},
		{"missing layer", `httpReadSeeker: failed open: content at https://ghcr.io/v2/discobox-ai/discobox-server/blobs/sha256:6df7dc5400abadaa5d78890d1385ec3b1fa39b0baeb1ddd8fbb3f36d48a48cd4 not found: not found`, 1, nil, 7},
		{"push denied", `ERROR: failed to push ghcr.io/discobox-ai/discobox-server:v1: denied: permission_denied: write_package`, 1, nil, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, calls := stubDepot(t, tc.line, tc.failures)
			args := []string{"-t", "ghcr.io/discobox-ai/discobox-server:v1", "-t", "ghcr.io/discobox-ai/discobox-server:latest", "--push", "."}
			cmd := exec.CommandContext(t.Context(), script, args...)
			cmd.Env = env
			out, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tc.exit {
				t.Errorf("exit = %d, want %d\n%s", got, tc.exit, out)
			}
			runs, sleeps := calls()
			if !slices.Equal(sleeps, tc.sleeps) {
				t.Errorf("waited %q between builds, want %q", sleeps, tc.sleeps)
			}
			if want := slices.Repeat([]string{"build " + strings.Join(args, " ")}, len(tc.sleeps)+1); !slices.Equal(runs, want) {
				t.Errorf("depot ran with %q, want %q", runs, want)
			}
		})
	}
}

// Every target that pushes with depot gets the retry only by going through the
// script.
func TestTaskfileRunsDepotBuildThroughTheScript(t *testing.T) {
	taskfile := readForTestCache(t, filepath.Join("..", "..", "Taskfile.yml"))
	for i, line := range strings.Split(taskfile, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "depot build") {
			t.Errorf("Taskfile.yml:%d runs depot build itself; run scripts/depot-build.sh", i+1)
		}
	}
}

func TestReleaseImageRetriesAManifestTheRegistryDoesNotServeYet(t *testing.T) {
	readForTestCache(t, filepath.Join("..", "..", "Taskfile.yml"))
	readForTestCache(t, filepath.Join("..", "..", "scripts", "depot-build.sh"))
	env, calls := stubDepot(t, unservedManifest, 1)
	cmd := exec.CommandContext(t.Context(), "go", "tool", "task", "release:image",
		"IMAGE=server", "DOCKERFILE=server/Dockerfile", "REGISTRY=ghcr.io/discobox-ai")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(env, "RELEASE_TAG=v0.20.1-main.1.g0000000")
	out, err := cmd.CombinedOutput()
	runs, _ := calls()
	if err != nil || len(runs) != 2 {
		t.Errorf("release:image ran depot %d time(s) and ended with %v; want it to retry once and pass\n%s", len(runs), err, out)
	}
}
