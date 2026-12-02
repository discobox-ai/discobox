package sandboxcreate

import (
	"os"
	"path/filepath"
	"testing"
)

// A path a tree names is followed only when it stays inside the source: the
// commit a create reads can be anyone's.
func TestASubmodulePathMustStayInsideTheSource(t *testing.T) {
	for p, want := range map[string]bool{
		"lib":             true,
		"third_party/lib": true,
		"a.b/c":           true,
		"":                false,
		"..":              false,
		"../outside":      false,
		"a/../../b":       false,
		"/abs":            false,
		`a\b`:             false,
		"a//b":            false,
		"./a":             false,
		"a/.git":          false,
	} {
		if got := localPath(p); got != want {
			t.Errorf("localPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// A link in the working tree does not carry a submodule path out of the
// source, and a shallow submodule, which no cache may hold, is not pushed:
// both are named, not delivered.
func TestASubmoduleThroughALinkOrShallowIsNotDelivered(t *testing.T) {
	library := t.TempDir()
	deliverGit(t, library, "init", "--quiet", "--initial-branch=main")
	deliverCommit(t, library, "lib")
	deliverCommit(t, library, "lib2")
	libCommit := deliverGit(t, library, "rev-parse", "HEAD")

	// A repository outside the source holding the commit, reached through a
	// link the delivered commit does not have.
	outside := t.TempDir()
	deliverGit(t, outside, "-c", "protocol.file.allow=always", "clone", "--quiet", library, "lib")
	work := t.TempDir()
	deliverGit(t, work, "init", "--quiet", "--initial-branch=main")
	deliverCommit(t, work, "a")
	if err := os.Symlink(outside, filepath.Join(work, "vendor")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	// A shallow clone of the library inside the source.
	deliverGit(t, work, "-c", "protocol.file.allow=always", "clone", "--quiet", "--depth=1", "file://"+library, "shallow")
	deliverGit(t, work, "update-index", "--add", "--cacheinfo", "160000,"+libCommit+",vendor/lib")
	deliverGit(t, work, "update-index", "--add", "--cacheinfo", "160000,"+libCommit+",shallow")
	deliverGit(t, work, "commit", "--quiet", "-m", "gitlinks")
	head := deliverGit(t, work, "rev-parse", "HEAD")

	delivered, left, err := sourceSubmodules(t.Context(), work, head)
	if err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered %+v, want none", delivered)
	}
	why := map[string]string{}
	for _, sub := range left {
		why[sub.path] = sub.left
	}
	if why["vendor/lib"] != submoduleOutside || why["shallow"] != submoduleShallow {
		t.Fatalf("left = %+v, want vendor/lib outside the source and shallow a shallow clone", left)
	}
}
