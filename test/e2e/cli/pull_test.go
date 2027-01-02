package cli

import (
	"strings"
	"testing"
)

func TestPull(t *testing.T) {
	t.Parallel()
	t.Run("Pulling a box's new commit fast-forwards the checkout, and pulling again finds nothing new", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		before := head(t, repo)
		after := commitInBox(t, id, "box1.txt", "x")
		if got, want := runIn(t, repo, "pull", id), "Updating "+short(before)+".."+short(after)+"\nFast-forward\n"; !strings.HasPrefix(got, want) {
			t.Fatalf("stdout = %q, want it to start with %q", got, want)
		}
		if got := head(t, repo); got != after {
			t.Fatalf("commit here = %s, want the box's %s", got, after)
		}
		if got, want := runIn(t, repo, "pull", id), "Already up to date.\n"; got != want {
			t.Fatalf("stdout of the second pull = %q, want %q", got, want)
		}
	})

	t.Run("Pulling with --rebase puts the commit made here on top of the box's", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		boxCommit := commitInBox(t, id, "box1.txt", "x")
		commitFile(t, repo, "host1.txt", "x\n")
		res := tryIn(t, repo, "pull", "--rebase", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := "Successfully rebased and updated refs/heads/main."; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
		if got, want := git(t, repo, "log", "-2", "--format=%s"), "commit host1.txt\ncommit box1.txt\n"; got != want {
			t.Fatalf("last commits here = %q, want %q", got, want)
		}
		if got := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD^")); got != boxCommit {
			t.Fatalf("commit below the last = %s, want the box's %s", got, boxCommit)
		}
	})

	t.Run("Pulling a branch by name merges that branch of the box", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		run(t, "exec", id, "--", "git", "checkout", "-q", "-b", "side")
		side := commitInBox(t, id, "side.txt", "x")
		// The box is back on main, so only the name leads to the branch.
		run(t, "exec", id, "--", "git", "checkout", "-q", "main")
		host := commitFile(t, repo, "host1.txt", "x\n")
		if got, want := runIn(t, repo, "pull", "--no-rebase", "--no-edit", id, "side"), "Merge made by "; !strings.HasPrefix(got, want) {
			t.Fatalf("stdout = %q, want it to start with %q", got, want)
		}
		if got, want := git(t, repo, "log", "-1", "--format=%P"), host+" "+side+"\n"; got != want {
			t.Fatalf("parents of the merge = %q, want %q", got, want)
		}
		if got, want := git(t, repo, "ls-files", "side.txt"), "side.txt\n"; got != want {
			t.Fatalf("git ls-files side.txt = %q, want %q", got, want)
		}
	})

	t.Run("Pulling a branch the box does not have fails with git's own error and exit code", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		before := head(t, repo)
		res := tryIn(t, repo, "pull", id, "nosuchbranch")
		if res.code != 128 {
			t.Fatalf("exit code = %d, want 128", res.code)
		}
		if want := "fatal: couldn't find remote ref refs/heads/nosuchbranch\n"; !strings.HasPrefix(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to start with %q", res.stderr, want)
		}
		if got := head(t, repo); got != before {
			t.Fatalf("commit here = %s, want it unchanged, %s", got, before)
		}
	})

	t.Run("Pulling from a box that does not exist says that nothing matches it", func(t *testing.T) {
		t.Parallel()
		repo := newRepo(t, "hello.txt", "hello\n")
		checkRefused(t, tryIn(t, repo, "pull", noShortID), noShortIDError)
	})

	t.Run("Pulling from a box that was made without a source is refused", func(t *testing.T) {
		t.Parallel()
		repo, id := newRepo(t, "hello.txt", "hello\n"), newBox(t)
		checkRefused(t, tryIn(t, repo, "pull", id), "discobox "+id+" has no source to pull from\n")
	})

	t.Run("Pulling with --source takes the slug of a source the box has, and refuses another", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		if got, want := runIn(t, repo, "pull", "--source", "primary", id), "Already up to date.\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkRefused(t, tryIn(t, repo, "pull", "--source", "nosuchslug", id), "discobox has no source with slug \"nosuchslug\"\n")
	})

	t.Run("Pulling in a directory that is not a git repository fails with git's own error and exit code", func(t *testing.T) {
		t.Parallel()
		_, id := newSourceBox(t)
		res := tryIn(t, t.TempDir(), "pull", id)
		if res.code != 128 {
			t.Fatalf("exit code = %d, want 128", res.code)
		}
		if want := "fatal: not a git repository"; !strings.HasPrefix(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to start with %q", res.stderr, want)
		}
	})

	t.Run("Pulling a commit that changes the same line as one made here stops at the conflict", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		commitInBox(t, id, "hello.txt", "hello from the box")
		commitFile(t, repo, "hello.txt", "hello from here\n")
		res := tryIn(t, repo, "pull", "--no-rebase", "--no-edit", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		for _, want := range []string{
			"CONFLICT (content): Merge conflict in hello.txt\n",
			"Automatic merge failed; fix conflicts and then commit the result.\n",
		} {
			if !strings.Contains(res.stdout, want) {
				t.Fatalf("stdout = %q, want it to contain %q", res.stdout, want)
			}
		}
		if got, want := git(t, repo, "status", "--porcelain"), "UU hello.txt\n"; got != want {
			t.Fatalf("git status = %q, want %q", got, want)
		}
	})
}

// newSourceBox makes a repository that holds hello.txt, and a box from it.
func newSourceBox(t *testing.T) (repo, id string) {
	t.Helper()
	repo = newRepo(t, "hello.txt", "hello\n")
	return repo, newBoxFrom(t, repo, "source")
}

// commitInBox writes one line to the file in the box's checkout, commits it on
// the branch the box has checked out, and returns the commit.
func commitInBox(t *testing.T, id, file, line string) string {
	t.Helper()
	const script = `echo "$2" > "$1" && git add "$1" &&
git -c user.name=Test -c user.email=test@example.com commit -q -m "commit $1" && git rev-parse HEAD`
	return strings.TrimSpace(run(t, "exec", id, "--", "sh", "-c", script, "sh", file, line))
}

// short is the commit as git and the CLI abbreviate it.
func short(commit string) string {
	return commit[:7]
}
