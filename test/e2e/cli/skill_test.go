package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every --install here has --dir or --scope project. Without them it writes to
// the home directory, which is the test's own, but a test should not count on that.
func TestSkill(t *testing.T) {
	t.Parallel()
	t.Run("Printing the skill writes the file for this version of the CLI", func(t *testing.T) {
		t.Parallel()
		res := try(t, "skill")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if !strings.HasPrefix(res.stdout, "---\n") {
			t.Fatalf("stdout = %q, want it to start with ---", res.stdout)
		}
		client, _ := versions(t)
		for _, want := range []string{"\nname: discobox-host\n", "version: \"" + client + "\"\n"} {
			if !strings.Contains(res.stdout, want) {
				t.Fatalf("stdout = %q, want it to contain %q", res.stdout, want)
			}
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
	})

	t.Run("Installing the skill writes what is printed, and installing it again is fine", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		for range 2 {
			if got, want := run(t, "skill", "--install", "--dir", dir), "Installed "+hostSkill(dir)+"\n"; got != want {
				t.Fatalf("stdout = %q, want %q", got, want)
			}
			checkInstalled(t, dir)
		}
	})

	t.Run("Installing into several directories makes the missing ones and names each in order", func(t *testing.T) {
		t.Parallel()
		one, two := t.TempDir(), filepath.Join(t.TempDir(), "does", "not", "exist")
		want := rows("Installed "+hostSkill(one), "Installed "+hostSkill(two))
		if got := run(t, "skill", "--install", "--dir", one, "--dir", two); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkInstalled(t, one)
		checkInstalled(t, two)
	})

	t.Run("Uninstalling removes the skill, and uninstalling again does nothing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		run(t, "skill", "--install", "--dir", dir)
		if got, want := run(t, "skill", "--uninstall", "--dir", dir), "Removed "+hostSkill(dir)+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkNotInstalled(t, dir)
		quiet(t, "skill", "--uninstall", "--dir", dir)
	})

	t.Run("Installing for a project uses the skill directories of its Git repository", func(t *testing.T) {
		t.Parallel()
		me(t) // Skips the test before it does any work when there is no server.
		// The CLI prints the repository's real path, and macOS's temporary
		// directory is behind a link.
		repo, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		git(t, repo, "init", "-q")
		claude, agents := filepath.Join(repo, ".claude", "skills"), filepath.Join(repo, ".agents", "skills")

		res := tryIn(t, repo, "skill", "--install", "--scope", "project")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := rows("Installed "+hostSkill(claude), "Installed "+hostSkill(agents)); res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		checkInstalled(t, claude)
		checkInstalled(t, agents)

		res = tryIn(t, repo, "skill", "--uninstall", "--scope", "project")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := rows("Removed "+hostSkill(claude), "Removed "+hostSkill(agents)); res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		checkNotInstalled(t, claude)
		checkNotInstalled(t, agents)
	})

	t.Run("Installing for a project outside a Git repository is refused and writes nothing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		checkRefused(t, tryIn(t, dir, "skill", "--install", "--scope", "project"),
			"--scope project requires a Git worktree: resolve git root: not a git repository\n")
		checkEmpty(t, dir)
	})

	t.Run("Installing with an unknown scope or with flags that conflict is refused", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		checkRefused(t, try(t, "skill", "--scope", "nope", "--install"), "unknown skill scope \"nope\" (want user or project)\n")
		checkRefused(t, try(t, "skill", "--install", "--uninstall", "--dir", dir),
			"if any flags in the group [install uninstall] are set none of the others can be; [install uninstall] were all set\n")
		checkRefused(t, try(t, "skill", "--scope", "project", "--install", "--dir", dir),
			"if any flags in the group [scope dir] are set none of the others can be; [dir scope] were all set\n")
		checkEmpty(t, dir)
	})
}

// hostSkill is the directory the skill is installed as in dir.
func hostSkill(dir string) string {
	return filepath.Join(dir, "discobox-host")
}

// checkInstalled checks that dir has the skill `discobox skill` prints.
func checkInstalled(t *testing.T, dir string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(hostSkill(dir), "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := run(t, "skill"); string(got) != want {
		t.Fatalf("SKILL.md = %q, want what `discobox skill` prints, %q", got, want)
	}
}

func checkNotInstalled(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(hostSkill(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s after the uninstall: %v, want it gone", hostSkill(dir), err)
	}
}

func checkEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s has %v, want nothing written", dir, entries)
	}
}
