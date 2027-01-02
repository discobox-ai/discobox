package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()
	t.Run("Running with -d prints the new box and returns while it starts", func(t *testing.T) {
		t.Parallel()
		name := boxName(t, "new")
		res := createBox(t, "", "-H", "shell", "--no-source", "--name", name, "--", "hello")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		id := printedBox(t, res.stdout)
		if got := boxState(t, res.stdout, id); got != "starting" {
			t.Fatalf("STATE = %q, want %q", got, "starting")
		}
		if got, err := tableCell(res.stdout, id, "NAME"); err != nil || got != name {
			t.Fatalf("NAME = %q, %v, want %q", got, err, name)
		}

		// The box comes up and is listed under the name it was given.
		waitReady(t, id)
		waitState(t, id, "running")
		waitColumn(t, id, "NAME", name)
		waitColumn(t, id, "HARNESS", "shell")
	})

	t.Run("Running with no SOURCE and no terminal to ask on says what to give, and makes no box", func(t *testing.T) {
		t.Parallel()
		res := createBox(t, "", "-H", "shell")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "run needs SOURCE, what to cut the discobox from: a directory (. for this one), a repository URL or OWNER/REPO; or --no-source\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		if out := list(t, "-q", "--archived"); out != "" {
			t.Fatalf("boxes = %q, want none", out)
		}
	})

	t.Run("Running with a harness that does not exist fails and makes no box", func(t *testing.T) {
		t.Parallel()
		res := createBox(t, "", "-H", "nosuchharness", "--no-source", "--", "hello")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "create discobox: request failed: 404 Not Found: harness config not found\n"; !strings.HasSuffix(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to end with %q", res.stderr, want)
		}
		if out := list(t, "-q", "--archived"); out != "" {
			t.Fatalf("boxes = %q, want none", out)
		}
	})

	t.Run("Running with a tag that has a space in its key fails and makes no box", func(t *testing.T) {
		t.Parallel()
		res := createBox(t, "", "-H", "shell", "--no-source", "--tag", "bad key", "--", "hello")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `--tag: tag "bad key": tag key "bad key" cannot contain whitespace or control characters` + "\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		if out := list(t, "-q", "--archived"); out != "" {
			t.Fatalf("boxes = %q, want none", out)
		}
	})

	t.Run("Running with a SOURCE directory that does not exist fails and makes no box", func(t *testing.T) {
		t.Parallel()
		res := createBox(t, "", "-H", "shell", "./nosuchdir", "--", "hello")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `SOURCE "./nosuchdir": `; !strings.HasPrefix(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to start with %q", res.stderr, want)
		}
		if out := list(t, "-q", "--archived"); out != "" {
			t.Fatalf("boxes = %q, want none", out)
		}
	})

	t.Run("Running with a local repository as SOURCE checks out its commit in the box", func(t *testing.T) {
		t.Parallel()
		repo := newRepo(t, "hello.txt", "hello from the repository\n")
		id := newBoxFrom(t, repo, "source")

		// A command starts in the checkout, at that commit, with its file there.
		if got, want := run(t, "exec", id, "--", "git", "rev-parse", "HEAD"), git(t, repo, "rev-parse", "HEAD"); got != want {
			t.Fatalf("commit in the box = %q, want %q", got, want)
		}
		if got, want := run(t, "exec", id, "--", "cat", "hello.txt"), "hello from the repository\n"; got != want {
			t.Fatalf("hello.txt = %q, want %q", got, want)
		}
	})

	t.Run("Running with a local repository leaves its uncommitted changes behind", func(t *testing.T) {
		t.Parallel()
		repo := newRepo(t, "kept.txt", "committed\n")
		if err := os.WriteFile(filepath.Join(repo, "uncommitted.txt"), []byte("not committed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		id := newBoxFrom(t, repo, "clean")
		if got, want := run(t, "exec", id, "--", "ls"), "kept.txt\n"; got != want {
			t.Fatalf("files in the box = %q, want %q", got, want)
		}
	})
}

// newBoxFrom makes a box from the repository, reads its ID from the JSON that
// `discobox run -o json` prints, and waits until the box can be used.
func newBoxFrom(t *testing.T, repo, name string) string {
	t.Helper()
	res := createBox(t, repo, "-o", "json", "-H", "shell", "--name", boxName(t, name), ".", "--", "hello")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0", res.code)
	}
	var box struct{ ID string }
	if err := json.Unmarshal([]byte(res.stdout), &box); err != nil || !strings.HasPrefix(box.ID, "sbx_") {
		t.Fatalf("stdout = %q, want JSON with the new box's id: %v", res.stdout, err)
	}
	waitReady(t, box.ID)
	return box.ID
}

// newRepo makes a git repository with two commits, the second of which adds
// one file, and returns its directory. The repository has its own git identity,
// since `discobox pull` runs git in it from a home directory with none.
func newRepo(t *testing.T, file, text string) string {
	t.Helper()
	me(t) // Skips the test before it does any work when there is no server.
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "config", "user.email", "test@example.com")
	git(t, repo, "config", "commit.gpgsign", "false")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "empty")
	git(t, repo, "add", file)
	git(t, repo, "commit", "-q", "-m", "add "+file)
	return repo
}

// git runs git in the repository and returns its stdout.
func git(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // The test's own arguments.
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %q: %v", args, err)
	}
	return string(out)
}

// commitFile writes the file in the repository, commits it, and returns the
// commit.
func commitFile(t *testing.T, repo, file, text string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", file)
	git(t, repo, "commit", "-q", "-m", "commit "+file)
	return head(t, repo)
}

// head is the commit the repository has checked out.
func head(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
}
