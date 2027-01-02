package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pushJSON is what `push -o json` prints.
type pushJSON struct {
	SandboxID   string `json:"sandboxId"`
	SandboxName string `json:"sandboxName"`
	Sources     []struct {
		Slug     string `json:"slug"`
		Status   string `json:"status"`
		HostPath string `json:"hostPath"`
		LocalRev string `json:"localRev"`
		Branch   string `json:"branch"`
		Remote   string `json:"remote"`
		Commit   string `json:"commit"`
		Previous string `json:"previous"`
	} `json:"sources"`
}

func TestPush(t *testing.T) {
	t.Parallel()
	t.Run("Pushing right after the box is made says that it is up to date", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		res := tryIn(t, repo, "push", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := upToDate(head(t, repo)); res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
	})

	t.Run("Pushing a new commit lets the box rebase onto it with the command push prints", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		before := head(t, repo)
		after := commitFile(t, repo, "new.txt", "new\n")
		if got, want := runIn(t, repo, "push", id), pushed(t, repo, "main", before, after); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		rebaseInBox(t, id, after)
	})

	t.Run("Pushing leaves an uncommitted change behind and counts it", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		before := head(t, repo)
		after := commitFile(t, repo, "new.txt", "new\n")
		if err := os.WriteFile(filepath.Join(repo, "uncommitted.txt"), []byte("not committed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		want := pushed(t, repo, "main", before, after) + "  1 uncommitted change(s) stayed here — only commits are pushed\n"
		if got := runIn(t, repo, "push", id); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		rebaseInBox(t, id, after)
		if got, want := run(t, "exec", id, "--", "ls"), "hello.txt\nnew.txt\n"; got != want {
			t.Fatalf("files in the box = %q, want %q", got, want)
		}
	})

	t.Run("Pushing an amended commit replaces the pushed one without --force", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		first := commitFile(t, repo, "new.txt", "new\n")
		runIn(t, repo, "push", id)
		git(t, repo, "commit", "-q", "--amend", "-m", "amended")
		amended := head(t, repo)
		if got, want := runIn(t, repo, "push", id), "  origin    "+short(first)+" -> "+short(amended)+"\n"; !strings.Contains(got, want) {
			t.Fatalf("stdout = %q, want it to contain %q", got, want)
		}
		rebaseInBox(t, id, amended)
	})

	t.Run("Pushing with --branch gives the box that branch", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		git(t, repo, "checkout", "-q", "-b", "feature")
		feature := commitFile(t, repo, "feature.txt", "feature\n")
		// main is checked out here again, so only --branch leads to the branch.
		git(t, repo, "checkout", "-q", "main")
		got := runIn(t, repo, "push", id, "--branch", "feature")
		for _, want := range []string{
			"  local     " + root(t, repo) + " feature\n",
			"  in the discobox: git fetch discobox && git rebase discobox/feature\n",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("stdout = %q, want it to contain %q", got, want)
			}
		}
		run(t, "exec", id, "--", "git", "fetch", "discobox")
		if got, want := run(t, "exec", id, "--", "git", "branch", "-r"), "  discobox/feature\n"; !strings.Contains(got, want) {
			t.Fatalf("remote branches in the box = %q, want them to contain %q", got, want)
		}
		if got, want := run(t, "exec", id, "--", "git", "rev-parse", "discobox/feature"), feature+"\n"; got != want {
			t.Fatalf("discobox/feature in the box = %q, want %q", got, want)
		}
	})

	t.Run("Pushing a branch that does not exist fails and names it", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		res := tryIn(t, repo, "push", id, "--branch", "nosuchbranch")
		checkPushFailed(t, res, `  ERROR: resolve git ref "nosuchbranch": exit status 128: fatal: Needed a single revision`+"\n")
	})

	t.Run("Pushing with --source takes the slug of a source the box has, and refuses another", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		if got, want := runIn(t, repo, "push", id, "--source", "primary"), upToDate(head(t, repo)); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkRefused(t, tryIn(t, repo, "push", id, "--source", "nosuchslug"), "discobox has no source with slug \"nosuchslug\"\n")
	})

	t.Run("Pushing to a box that was made without a source is refused", func(t *testing.T) {
		t.Parallel()
		repo, id := newRepo(t, "hello.txt", "hello\n"), newBox(t)
		checkRefused(t, tryIn(t, repo, "push", id), "discobox has no sources\n")
	})

	t.Run("Pushing to a box that does not exist says that nothing matches it", func(t *testing.T) {
		t.Parallel()
		repo := newRepo(t, "hello.txt", "hello\n")
		checkRefused(t, tryIn(t, repo, "push", noShortID), noShortIDError)
	})

	t.Run("Pushing to two boxes at once is refused", func(t *testing.T) {
		t.Parallel()
		repo := newRepo(t, "hello.txt", "hello\n")
		checkRefused(t, tryIn(t, repo, "push", noShortID, "extra"), "accepts at most 1 arg(s), received 2\n")
	})

	t.Run("Pushing with --reset and no --source is refused", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		checkRefused(t, tryIn(t, repo, "push", id, "--reset"), "--reset requires --source\n")
	})

	t.Run("Pushing with --reset moves the box to the new commit and drops its own edit", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		run(t, "exec", id, "--", "sh", "-c", "echo edited in the box > hello.txt")
		before := head(t, repo)
		after := commitFile(t, repo, "new.txt", "new\n")
		// The box applies the reset later, so push has no command to print.
		want := "Reset revision 1 recorded for primary (applied revision 0)\n" +
			"primary\n" +
			"  local     " + root(t, repo) + " main\n" +
			"  origin    " + short(before) + " -> " + short(after) + "\n"
		if got := runIn(t, repo, "push", id, "--reset", "--source", "primary"); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		// Nothing shows that the reset is still to come (#2983).
		p := me(t)
		wait(t, id, "at "+after, func() (string, error) {
			out, err := p.Output("exec", id, "--", "git", "rev-parse", "HEAD")
			return "at " + strings.TrimSpace(out), err
		})
		if got, want := run(t, "exec", id, "--", "cat", "hello.txt"), "hello\n"; got != want {
			t.Fatalf("hello.txt in the box = %q, want %q", got, want)
		}
		if got := run(t, "exec", id, "--", "git", "status", "--porcelain"); got != "" {
			t.Fatalf("git status in the box = %q, want nothing", got)
		}
	})

	t.Run("Pushing a branch that shares no history with the box's commit needs --force", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		base := head(t, repo)
		git(t, repo, "checkout", "-q", "--orphan", "other")
		commitFile(t, repo, "other.txt", "other\n")
		res := tryIn(t, repo, "push", id, "--branch", "other")
		checkPushFailed(t, res, fmt.Sprintf("shares no history with the commit the discobox was created from (%s), so nothing in the discobox could rebase onto it; pass --force to push it anyway\n", base[:12]))
		if !strings.Contains(res.stdout, "  ERROR: ") {
			t.Fatalf("stdout = %q, want an ERROR line", res.stdout)
		}
		if got, want := runIn(t, repo, "push", id, "--branch", "other", "--force"), "\n  forced\n"; !strings.Contains(got, want) {
			t.Fatalf("stdout = %q, want it to contain %q", got, want)
		}
	})

	t.Run("Pushing with -o json prints the source and its commits", func(t *testing.T) {
		t.Parallel()
		repo, id := newSourceBox(t)
		var got pushJSON
		parseJSON(t, runIn(t, repo, "push", id, "-o", "json"), &got)
		if got.SandboxID != id {
			t.Fatalf("sandboxId = %q, want %q", got.SandboxID, id)
		}
		// sandboxName is not checked: it is not the box's name (#2981).
		if len(got.Sources) != 1 {
			t.Fatalf("sources = %+v, want one", got.Sources)
		}
		source, commit := got.Sources[0], head(t, repo)
		want := source
		want.Slug, want.Status, want.HostPath, want.LocalRev = "primary", "up-to-date", root(t, repo), "main"
		want.Branch, want.Remote, want.Commit, want.Previous = "main", "discobox", commit, commit
		if source != want {
			t.Fatalf("source = %+v, want %+v", source, want)
		}
	})
}

// upToDate is what push prints when the box's origin already has the commit.
func upToDate(commit string) string {
	return "primary\n  up to date: origin already has " + short(commit) + "\n"
}

// pushed is what push prints when it moves a branch of the box's origin.
func pushed(t *testing.T, repo, branch, before, after string) string {
	t.Helper()
	return "primary\n" +
		"  local     " + root(t, repo) + " " + branch + "\n" +
		"  origin    " + short(before) + " -> " + short(after) + "\n" +
		"  in the discobox: git fetch discobox && git rebase discobox/" + branch + "\n"
}

// checkPushFailed checks a push of the box's one source that failed, and that
// stdout has this in it.
func checkPushFailed(t *testing.T, res result, stdout string) {
	t.Helper()
	if res.code != 1 {
		t.Fatalf("exit code = %d, want 1", res.code)
	}
	if !strings.Contains(res.stdout, stdout) {
		t.Fatalf("stdout = %q, want it to contain %q", res.stdout, stdout)
	}
	if want := "1 of 1 sources did not push: primary\n"; res.stderr != want {
		t.Fatalf("stderr = %q, want %q", res.stderr, want)
	}
}

// rebaseInBox runs the command that push prints in the box, and checks that the
// box is then at the commit.
func rebaseInBox(t *testing.T, id, commit string) {
	t.Helper()
	run(t, "exec", id, "--", "sh", "-c", "git fetch discobox && git rebase discobox/main")
	if got, want := run(t, "exec", id, "--", "git", "rev-parse", "HEAD"), commit+"\n"; got != want {
		t.Fatalf("commit in the box after the rebase = %q, want %q", got, want)
	}
}

// root is the repository's directory as git names it, with no symbolic link in
// it.
func root(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(git(t, repo, "rev-parse", "--show-toplevel"))
}
