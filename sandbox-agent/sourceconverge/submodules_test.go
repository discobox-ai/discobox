package sourceconverge

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// submoduleRepo is a repository of its own with one commit, for a source to
// carry as a submodule.
func submoduleRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	gitT(t, t.TempDir(), "init", "--quiet", "--initial-branch=main", dir)
	writeFile(t, filepath.Join(dir, name+".txt"), name+"\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-m", name)
	return dir
}

// addSubmodule adds the repository at url to dir at path and commits it.
func addSubmodule(t *testing.T, dir, url, path string) string {
	t.Helper()
	gitT(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", url, path)
	gitT(t, dir, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-m", "add "+path)
	return strings.TrimSpace(gitT(t, dir, "rev-parse", "HEAD:"+path))
}

// deliverSubmodule puts a submodule's commit into the served origin as a
// client delivers it.
func (o *origin) deliverSubmodule(from, path, commit string) {
	o.t.Helper()
	gitT(o.t, from, "push", "--quiet", "--force", o.bare, commit+":"+sourcecache.SubmoduleRef(path))
}

func materializeWithSubmodules(t *testing.T, o *origin, spec sandboxconfig.Source, pinned string) (*harness, string) {
	t.Helper()
	target := spec.Target
	if target == "" {
		target = filepath.Join(t.TempDir(), "workspace")
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	spec.Slug, spec.Target = "primary", target
	h := newHarness(t, spec)
	source := sandboxconfig.RuntimeSource{Slug: "primary", Target: target, OriginURL: o.url, OriginToken: testToken, Commit: pinned}
	if state := h.pass(t, document(1, source), "primary"); state.State != StateMaterialized {
		t.Fatalf("state = %+v, want materialized", state)
	}
	return h, target
}

// Every delivered submodule, at every depth, is checked out as `git submodule
// update --init --recursive` would have left it, with its remote resolved as
// git resolves it; one the client did not have checked out is left empty and
// named.
func TestDeliveredSubmodulesAreCheckedOutAndTheRestNamed(t *testing.T) {
	testDeliveredSubmodules(t, "")
}

func testDeliveredSubmodules(t *testing.T, target string) {
	t.Helper()
	o := newOrigin(t)
	o.commit("README.md", "superproject\n")
	inner := submoduleRepo(t, "inner")
	library := submoduleRepo(t, "library")
	deep := addSubmodule(t, library, inner, "deep")
	skipped := submoduleRepo(t, "skipped")
	lib := addSubmodule(t, o.work, library, "vendor/lib")
	addSubmodule(t, o.work, skipped, "skipped")
	// A relative URL, resolved against the source's own remote.
	gitT(t, o.work, "config", "--file", ".gitmodules", "submodule.vendor/lib.url", "../library.git")
	gitT(t, o.work, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-am", "relative")
	pinned := strings.TrimSpace(gitT(t, o.work, "rev-parse", "HEAD"))
	o.deliverSubmodule(library, "vendor/lib", lib)
	o.deliverSubmodule(inner, "vendor/lib/deep", deep)
	o.publish("main", "main:"+sourcecache.SubmodulesConsideredRef)

	const remoteURL = "https://git.invalid/acme/widget.git"
	h, target := materializeWithSubmodules(t, o, sandboxconfig.Source{Target: target, RefName: "main", RefType: "branch", UpstreamURL: remoteURL, PoolRemote: "discobox"}, pinned)
	read := func(dir string, args ...string) string {
		t.Helper()
		out, err := h.git(t, dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(out)
	}
	status := read(target, "submodule", "status", "--recursive")
	for _, want := range []string{" " + lib + " vendor/lib", " " + deep + " vendor/lib/deep", "-"} {
		if !strings.Contains(status, want) {
			t.Fatalf("git submodule status --recursive =\n%s\nwant a line with %q", status, want)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(target, "vendor", "lib", "deep", "inner.txt")); string(got) != "inner\n" {
		t.Fatalf("the nested submodule's file = %q", got)
	}
	if got := read(filepath.Join(target, "vendor", "lib"), "remote", "get-url", "origin"); got != "https://git.invalid/acme/library.git" {
		t.Fatalf("the submodule's origin = %q, want its URL resolved against the source's remote", got)
	}
	if got := read(target, "config", "submodule.vendor/lib.url"); got != "https://git.invalid/acme/library.git" {
		t.Fatalf("submodule.vendor/lib.url = %q", got)
	}
	if got := read(target, "status", "--porcelain"); got != "" {
		t.Fatalf("the checkout is not clean:\n%s", got)
	}
	if got := read(filepath.Join(target, "vendor", "lib"), "log", "--format=%s"); got != "add deep\nlibrary" {
		t.Fatalf("the submodule's history = %q, want all of it", got)
	}
	gitDir := read(filepath.Join(target, "vendor", "lib"), "rev-parse", "--absolute-git-dir")
	// Compared as files: on Windows git spells the path with forward slashes
	// and the long name where the temporary directory has a short one.
	wantDir := filepath.Join(target, ".git", "modules", "vendor", "lib")
	if got, err := os.Stat(gitDir); err != nil {
		t.Fatalf("the submodule's Git directory %s: %v", gitDir, err)
	} else if wantInfo, err := os.Stat(wantDir); err != nil || !os.SameFile(got, wantInfo) {
		t.Fatalf("the submodule's Git directory = %s, want %s", gitDir, wantDir)
	}

	want := []UninitializedSubmodule{{Path: "skipped", Reason: SubmoduleNotCheckedOut}}
	if got := UninitializedSubmodules(target); !reflect.DeepEqual(got, want) {
		t.Fatalf("uninitialised = %+v, want %+v", got, want)
	}
	// Brought in by hand, it is not the box's lack any more.
	read(target, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--", "skipped")
	if got := UninitializedSubmodules(target); got != nil {
		t.Fatalf("uninitialised after an update = %+v, want none", got)
	}
}

// A submodule no ref arrived for says why: a client that delivers none, or a
// source that is a remote URL, which nobody delivers submodules with.
func TestAnUndeliveredSubmoduleSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		remoteURL bool
		want      SubmoduleReason
	}{
		"a client that delivers none": {false, SubmoduleNotDelivered},
		"a remote URL":                {true, SubmoduleRemoteSource},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOrigin(t)
			o.commit("README.md", "superproject\n")
			addSubmodule(t, o.work, submoduleRepo(t, "library"), "lib")
			pinned := strings.TrimSpace(gitT(t, o.work, "rev-parse", "HEAD"))
			o.publish("main")
			_, target := materializeWithSubmodules(t, o, sandboxconfig.Source{RefName: "main", RefType: "branch", PoolRemote: "discobox", RemoteURLSource: test.remoteURL}, pinned)
			want := []UninitializedSubmodule{{Path: "lib", Reason: test.want}}
			if got := UninitializedSubmodules(target); !reflect.DeepEqual(got, want) {
				t.Fatalf("uninitialised = %+v, want %+v", got, want)
			}
		})
	}
}

// A delivered submodule .gitmodules does not name is not checked out, and the
// source still materializes, saying so.
func TestADeliveredSubmoduleGitmodulesDoesNotNameFails(t *testing.T) {
	o := newOrigin(t)
	o.commit("README.md", "superproject\n")
	library := submoduleRepo(t, "library")
	lib := addSubmodule(t, o.work, library, "lib")
	gitT(t, o.work, "rm", "--quiet", "--cached", ".gitmodules")
	gitT(t, o.work, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-m", "no .gitmodules")
	pinned := strings.TrimSpace(gitT(t, o.work, "rev-parse", "HEAD"))
	o.deliverSubmodule(library, "lib", lib)
	o.publish("main", "main:"+sourcecache.SubmodulesConsideredRef)
	_, target := materializeWithSubmodules(t, o, sandboxconfig.Source{RefName: "main", RefType: "branch", PoolRemote: "discobox"}, pinned)
	got := UninitializedSubmodules(target)
	if len(got) != 1 || got[0].Path != "lib" || got[0].Reason != SubmoduleFailed || !strings.Contains(got[0].Error, ".gitmodules names no submodule at lib") {
		t.Fatalf("uninitialised = %+v, want lib failed for want of a name", got)
	}
}

// A submodule whose checkout fails is reported failed, and leaves no .git
// behind that would read as brought in.
func TestASubmoduleWhoseCheckoutFailsStaysNamed(t *testing.T) {
	o := newOrigin(t)
	o.commit("README.md", "superproject\n")
	library := submoduleRepo(t, "library")
	addSubmodule(t, o.work, library, "lib")
	pinned := strings.TrimSpace(gitT(t, o.work, "rev-parse", "HEAD"))
	// The ref names a commit that is not the one the gitlink records.
	other := submoduleRepo(t, "other")
	o.deliverSubmodule(other, "lib", strings.TrimSpace(gitT(t, other, "rev-parse", "HEAD")))
	o.publish("main", "main:"+sourcecache.SubmodulesConsideredRef)
	_, target := materializeWithSubmodules(t, o, sandboxconfig.Source{RefName: "main", RefType: "branch", PoolRemote: "discobox"}, pinned)
	if _, err := os.Lstat(filepath.Join(target, "lib", ".git")); err == nil {
		t.Fatal("a failed checkout left lib/.git behind")
	}
	got := UninitializedSubmodules(target)
	if len(got) != 1 || got[0].Path != "lib" || got[0].Reason != SubmoduleFailed || got[0].Error == "" {
		t.Fatalf("uninitialized = %+v, want lib failed, with why", got)
	}
}

// A dirty workspace's submodule is checked out at the commit its snapshot
// records, which is where the client had moved it.
func TestADirtyWorkspacesSubmoduleIsCheckedOutAtTheSnapshotsCommit(t *testing.T) {
	o := newOrigin(t)
	o.commit("README.md", "superproject\n")
	library := submoduleRepo(t, "library")
	addSubmodule(t, o.work, library, "lib")
	base := strings.TrimSpace(gitT(t, o.work, "rev-parse", "HEAD"))
	o.publish("main")
	moved := filepath.Join(o.work, "lib")
	writeFile(t, filepath.Join(moved, "more.txt"), "more\n")
	gitT(t, moved, "add", "-A")
	gitT(t, moved, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-m", "moved")
	head := strings.TrimSpace(gitT(t, moved, "rev-parse", "HEAD"))
	gitT(t, o.work, "add", "lib")
	gitT(t, o.work, "-c", "user.name=dev", "-c", "user.email=dev@example.com", "commit", "--quiet", "-m", "snapshot")
	gitT(t, o.work, "update-ref", "refs/discobox/run/run-1", "HEAD")
	gitT(t, o.work, "reset", "--quiet", "--soft", base)
	o.deliverSubmodule(moved, "lib", head)
	o.publish("refs/discobox/run/run-1", "refs/discobox/run/run-1:"+sourcecache.SubmodulesConsideredRef)

	h, target := materializeWithSubmodules(t, o, sandboxconfig.Source{
		RefName: "main", RefType: "branch", PoolRemote: "discobox",
		Workspace: &sandboxconfig.SourceWorkspace{BaseCommit: base, SnapshotRef: "refs/discobox/run/run-1"},
	}, base)
	out, err := h.git(t, filepath.Join(target, "lib"), "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(out) != head {
		t.Fatalf("lib is at %q (%v), want the snapshot's %s", out, err, head)
	}
	if status, _ := h.git(t, target, "status", "--porcelain"); strings.TrimSpace(status) != "M lib" {
		t.Fatalf("status = %q, want lib moved and unstaged, as on the client", status)
	}
}

// The submodules a client delivers land before the source's own refs, and an
// origin holding nothing else has nothing to clone yet.
func TestAnOriginHoldingOnlySubmodulesHasNoSource(t *testing.T) {
	if holdsSource("") || holdsSource("abc\t"+sourcecache.SubmoduleRef("lib")+"\n") {
		t.Fatal("an origin with no refs, or only submodules, holds a source")
	}
	if !holdsSource("abc\t" + sourcecache.SubmoduleRef("lib") + "\ndef\trefs/heads/main\n") {
		t.Fatal("an origin with a branch holds no source")
	}
}
