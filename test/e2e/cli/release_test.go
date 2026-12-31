package cli

import (
	"strings"
	"testing"
)

func TestRelease(t *testing.T) {
	t.Parallel()
	t.Run("Releasing a box that has no parent is refused, by ID and by name", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "release", id), noParentError)
		checkRefused(t, try(t, "release", boxName(t, "box")), noParentError)
	})

	t.Run("Releasing a box that does not exist, no box, or two boxes is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "release", noShortID), noShortIDError)
		checkRefused(t, try(t, "release"), "accepts 1 arg(s), received 0\n")
		checkRefused(t, try(t, "release", "one", "two"), "accepts 1 arg(s), received 2\n")
	})

	t.Run("Releasing a child leaves it running with no parent, and releasing it again is refused", func(t *testing.T) {
		t.Parallel()
		lead := newLead(t)
		child := newChild(t, lead, "child")
		if got := cell(t, list(t, "--parent", lead), child, "PARENT"); got != lead {
			t.Fatalf("the child's parent = %q, want %q", got, lead)
		}
		if got, want := run(t, "release", child), "Released "+child+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkNoChildren(t, list(t, "--parent", lead))
		if got := cell(t, list(t), child, "PARENT"); got != "-" {
			t.Fatalf("the released child's parent = %q, want none", got)
		}
		waitReady(t, child)
		checkRefused(t, try(t, "release", child), noParentError)
	})

	t.Run("Releasing from inside a box gives back its own child, by name", func(t *testing.T) {
		t.Parallel()
		lead := newLead(t)
		child := newChild(t, lead, "child")
		if got := cell(t, run(t, "exec", lead, "--", "discobox", "ls", "--parent", "me"), child, "PARENT"); got != lead {
			t.Fatalf("the child's parent = %q, want %q", got, lead)
		}
		if got, want := run(t, "exec", lead, "--", "discobox", "release", boxName(t, "child")), "Released "+child+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkNoChildren(t, run(t, "exec", lead, "--", "discobox", "ls", "--parent", "me"))
	})

	t.Run("Releasing from inside a box is refused for another box's child", func(t *testing.T) {
		t.Parallel()
		lead, other := newLead(t), newNamedLead(t, "other")
		child := newChild(t, other, "child")
		res := try(t, "exec", lead, "--", "discobox", "release", child)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "403 Forbidden: direct parent permission required"; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
		if got := cell(t, list(t), child, "PARENT"); got != other {
			t.Fatalf("the child's parent = %q, want it to stay %q", got, other)
		}
	})
}

const noParentError = "request failed: 409 Conflict: sandbox has no parent\n"

// newLead makes a box that can run discobox itself, and so make boxes of its
// own.
func newLead(t *testing.T) string {
	t.Helper()
	return newNamedLead(t, "lead")
}

func newNamedLead(t *testing.T, name string) string {
	t.Helper()
	res := createBox(t, "", "-H", "shell", "--discobox-api", "--no-source", "--name", boxName(t, name), "--", "hello")
	if res.code != 0 {
		t.Fatalf("exit code = %d, want 0", res.code)
	}
	id := printedBox(t, res.stdout)
	waitReady(t, id)
	return id
}

// newChild makes a box from inside the box lead, which becomes its parent. It
// gives the box the cleanup's tag itself, because createBox makes boxes from
// outside alone.
func newChild(t *testing.T, lead, name string) string {
	t.Helper()
	return printedBox(t, run(t, "exec", lead, "--", "discobox", "run", "-d", "--tag", me(t).tag,
		"-H", "shell", "--no-source", "--name", boxName(t, name), "--", "hi"))
}

// checkNoChildren checks that table, from `discobox ls --parent`, has its
// heading and no box.
func checkNoChildren(t *testing.T, table string) {
	t.Helper()
	if !strings.HasPrefix(table, "ID ") || strings.Count(table, "\n") != 1 {
		t.Fatalf("stdout = %q, want the heading alone", table)
	}
}
