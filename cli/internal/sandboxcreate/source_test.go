package sandboxcreate

import (
	"context"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/cli/internal/gitunborn"
	"github.com/discobox-ai/discobox/pkg/platform"
)

func TestResolveRunSourceCleanLocalBranch(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	baseCommit := strings.TrimSpace(git("rev-parse", "HEAD"))

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.Kind != runSourceKindGit || source.LocalDirectory != repo || source.RepoRoot != repo {
		t.Fatalf("source identity = %#v, want local git repo %s", source, repo)
	}
	if want := wantRunDestination(t, repo, repo); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
	if source.Checkout.Commit != baseCommit || source.Checkout.RefName != "feature-foo" || source.Checkout.RefType != runSourceRefTypeBranch {
		t.Fatalf("checkout = %#v, want feature branch at %s", source.Checkout, baseCommit)
	}
	if source.Workspace.Mode != runWorkspaceModeClean || source.Workspace.SnapshotRef != "" {
		t.Fatalf("workspace = %#v, want clean without snapshot", source.Workspace)
	}
	if source.NoLocalGitDirectory {
		t.Fatalf("source = %#v, want a repository with its Git directory in place", source)
	}
	if source.UpstreamURL != "" {
		t.Fatalf("upstream URL = %q, want none for a branch that tracks nothing", source.UpstreamURL)
	}
}

// The remote the checked-out branch tracks travels with the source, whatever
// it is called here, without the credentials written into it.
func TestResolveRunSourceCarriesTheBranchsUpstreamURL(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	git("remote", "add", "fork", "https://x-access-token:secret@github.com/example/project.git")
	git("config", "branch.feature-foo.remote", "fork")
	git("config", "branch.feature-foo.merge", "refs/heads/feature-foo")
	// The remote as written, not as this machine's config rewrites it.
	git("config", "url.git@github.com:.insteadOf", "https://github.com/")

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if want := "https://github.com/example/project.git"; source.UpstreamURL != want {
		t.Fatalf("upstream URL = %q, want %q", source.UpstreamURL, want)
	}
}

// A remote written as an alias is only a URL once this machine's insteadOf
// rewrites it, and a remote with several URLs fetches from the first.
func TestResolveRunSourceResolvesAnAliasedUpstreamToItsFirstURL(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	git("config", "url.https://github.com/.insteadOf", "gh:")
	git("remote", "add", "origin", "gh:example/project.git")
	git("config", "--add", "remote.origin.url", "https://mirror.example.com/project.git")
	git("config", "branch.feature-foo.remote", "origin")

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if want := "https://github.com/example/project.git"; source.UpstreamURL != want {
		t.Fatalf("upstream URL = %q, want %q", source.UpstreamURL, want)
	}
}

// A branch that tracks another local branch, or a remote that is a path on
// this machine, has no upstream a sandbox could reach.
func TestResolveRunSourceLeavesOutAnUpstreamTheSandboxCannotReach(t *testing.T) {
	for name, configure := range map[string][]string{
		"local branch": {"config", "branch.feature-foo.remote", "."},
		"local path":   {"remote", "add", "elsewhere", "/srv/git/project.git"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRunSourceTestRepo(t)
			git := runSourceTestGit(t, repo)
			git(configure...)
			if configure[0] == "remote" {
				git("config", "branch.feature-foo.remote", "elsewhere")
			}
			source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
			if err != nil {
				t.Fatalf("resolveRunSource: %v", err)
			}
			if source.UpstreamURL != "" {
				t.Fatalf("upstream URL = %q, want none", source.UpstreamURL)
			}
		})
	}
}

// A checkout's remote is the one its branch tracks, else origin, else its only
// remote (ADR 26-10-10-545 §2). A branch that tracks nothing is how most work
// starts, and it must not move the checkout out of its remote's cache.
func TestALocalCheckoutsRemoteIsTrackedThenOriginThenItsOnlyRemote(t *testing.T) {
	const origin, fork, only = "https://github.com/example/project.git", "https://github.com/me/project.git", "https://git.example.com/solo.git"
	for name, tc := range map[string]struct {
		configure [][]string
		wantName  string
		wantURL   string
	}{
		"a branch that tracks a fork is in the fork's cache": {
			configure: [][]string{{"remote", "add", "origin", origin}, {"remote", "add", "fork", fork}, {"config", "branch.feature-foo.remote", "fork"}},
			wantName:  "fork", wantURL: fork,
		},
		"a branch that tracks nothing is in origin's": {
			configure: [][]string{{"remote", "add", "origin", origin}, {"remote", "add", "fork", fork}},
			wantName:  "origin", wantURL: origin,
		},
		"with no origin, the only remote": {
			configure: [][]string{{"remote", "add", "company", only}},
			wantName:  "company", wantURL: only,
		},
		"several remotes and none of them origin name no remote": {
			configure: [][]string{{"remote", "add", "one", origin}, {"remote", "add", "two", fork}},
		},
		"a tracked remote that is a path falls back to origin": {
			configure: [][]string{{"remote", "add", "origin", origin}, {"remote", "add", "disk", "/srv/git/project.git"}, {"config", "branch.feature-foo.remote", "disk"}},
			wantName:  "origin", wantURL: origin,
		},
		// Inside a discobox, the checkout's route to its own pool is plumbing.
		"a remote on a pool's origins host is passed over": {
			configure: [][]string{
				{"remote", "add", "discobox", "https://git.discobox.internal/api/project/p/pool/q/sandboxes/sbx-1/git-origins/primary.git"},
				{"config", "branch.feature-foo.remote", "discobox"},
				{"remote", "add", "origin", origin},
			},
			wantName: "origin", wantURL: origin,
		},
		"a checkout whose only remote is its pool has none": {
			configure: [][]string{{"remote", "add", "origin", "https://git.discobox.internal/api/project/p/pool/q/sandboxes/sbx-1/git-origins/primary.git"}},
		},
		"a branch tracking a URL written out has a remote and no name for it": {
			configure: [][]string{{"config", "branch.feature-foo.remote", fork}},
			wantURL:   fork,
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newRunSourceTestRepo(t)
			git := runSourceTestGit(t, repo)
			for _, args := range tc.configure {
				git(args...)
			}
			checkout := resolvedRunSourceCheckout{RefName: "feature-foo", RefType: runSourceRefTypeBranch}
			gotName, gotURL := localRemote(context.Background(), repo, checkout)
			if gotName != tc.wantName || gotURL != tc.wantURL {
				t.Fatalf("localRemote = %q %q, want %q %q", gotName, gotURL, tc.wantName, tc.wantURL)
			}
			source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
			if err != nil {
				t.Fatalf("resolveRunSource: %v", err)
			}
			if source.UpstreamURL != tc.wantURL {
				t.Fatalf("reported remote = %q, want %q", source.UpstreamURL, tc.wantURL)
			}
		})
	}
}

// A shallow checkout is refused, with what to do about it: it cannot be
// delivered into a cache every sandbox of its remote shares, and deepening
// someone's checkout is not this command's to do (ADR 26-10-10-545 §3).
func TestAShallowCheckoutIsRefusedAsASource(t *testing.T) {
	full := newRunSourceTestRepo(t)
	runSourceTestGit(t, full)("commit", "--allow-empty", "-m", "second")
	shallow := filepath.Join(t.TempDir(), "shallow")
	runSourceTestGit(t, full)("clone", "--quiet", "--depth=1", "file://"+filepath.ToSlash(full), shallow)

	_, err := resolveRunSource(context.Background(), shallow, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever})
	if err == nil || !strings.Contains(err.Error(), "shallow clone") || !strings.Contains(err.Error(), "git fetch --unshallow") {
		t.Fatalf("a shallow checkout resolved: %v", err)
	}
	if _, err := resolveRunSource(context.Background(), full, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever}); err != nil {
		t.Fatalf("a complete checkout was refused: %v", err)
	}
}

func TestNetworkRemoteURL(t *testing.T) {
	//nolint:gosec // G101: fake credentials, here to prove they are stripped.
	for in, want := range map[string]string{
		"https://github.com/example/project.git":             "https://github.com/example/project.git",
		"https://token@github.com/example/project.git":       "https://github.com/example/project.git",
		"https://user:secret@github.com/example/project.git": "https://github.com/example/project.git",
		"ssh://git:secret@github.com/example/project.git":    "ssh://git@github.com/example/project.git",
		"git@github.com:example/project.git":                 "git@github.com:example/project.git",
		"github.com:example/project.git":                     "github.com:example/project.git",
		"file:///srv/git/project.git":                        "",
		"/srv/git/project.git":                               "",
		"../project":                                         "",
		"./host:path":                                        "",
		`C:\src\project`:                                     "",
		"":                                                   "",
	} {
		if got := networkRemoteURL(in); got != want {
			t.Errorf("networkRemoteURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// A linked worktree's .git is a file naming the main checkout's Git directory.
// The only thing a clone-delivered source may bind as a sandbox's origin is the
// repository's own .git directory (ADR 0093), so the client reports that this
// one has none, and the create request carries the fact to the server.
func TestResolveRunSourceLinkedWorktreeReportsNoLocalGitDirectory(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	worktree := filepath.Join(filepath.Dir(repo), "linked")
	runSourceTestGit(t, repo)("worktree", "add", "-b", "linked", worktree)

	source, err := resolveRunSource(context.Background(), worktree, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.LocalDirectory != worktree || source.RepoRoot != worktree {
		t.Fatalf("source identity = %#v, want the worktree at %s itself", source, worktree)
	}
	if !source.NoLocalGitDirectory || source.NoLocalRepository || source.NoLocalCommits {
		t.Fatalf("source = %#v, want only a repository reported as having no Git directory in place", source)
	}
	apiSource, err := source.apiGitSource()
	if err != nil {
		t.Fatalf("apiGitSource: %v", err)
	}
	if !apiSource.NoLocalGitDirectory.Or(false) {
		t.Fatalf("api source = %#v, want noLocalGitDirectory", apiSource)
	}
}

func TestResolveRunSourceDirtyLocalCreatesHiddenSnapshotRef(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	baseCommit := strings.TrimSpace(git("rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statusBefore := git("status", "--porcelain=v1", "--untracked-files=all")

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.Checkout.Commit != baseCommit || source.Checkout.RefName != "feature-foo" || source.Checkout.RefType != runSourceRefTypeBranch {
		t.Fatalf("checkout = %#v, want current branch at base commit", source.Checkout)
	}
	if source.Workspace.Mode != runWorkspaceModeDirty || !strings.HasPrefix(source.Workspace.SnapshotRef, runSnapshotRefPrefix) || source.Workspace.BaseCommit != baseCommit {
		t.Fatalf("workspace = %#v, want dirty snapshot based on %s", source.Workspace, baseCommit)
	}
	snapshotCommit := strings.TrimSpace(git("rev-parse", source.Workspace.SnapshotRef+"^{commit}"))
	parentCommit := strings.TrimSpace(git("rev-parse", snapshotCommit+"^"))
	if parentCommit != baseCommit {
		t.Fatalf("snapshot parent = %s, want %s", parentCommit, baseCommit)
	}
	if statusAfter := git("status", "--porcelain=v1", "--untracked-files=all"); statusAfter != statusBefore {
		t.Fatalf("status changed after resolution:\nbefore:\n%s\nafter:\n%s", statusBefore, statusAfter)
	}
}

func TestResolveRunSourceIncludeDirtyNeverKeepsDirtyWorkspaceOutOfTheSandbox(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	baseCommit := strings.TrimSpace(git("rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.Checkout.Commit != baseCommit || source.Checkout.RefName != "feature-foo" {
		t.Fatalf("checkout = %#v, want current branch at base commit", source.Checkout)
	}
	if source.Workspace.Mode != runWorkspaceModeClean || source.Workspace.SnapshotRef != "" {
		t.Fatalf("workspace = %#v, want clean without snapshot", source.Workspace)
	}
	// The dirty answer is "no", so nothing about the repo may change: no
	// snapshot commit means no snapshot ref either.
	if refs := strings.TrimSpace(git("for-each-ref", "--format=%(refname)", runSnapshotRefPrefix)); refs != "" {
		t.Fatalf("snapshot refs = %q, want none", refs)
	}
}

func TestResolveRunSourceIncludeDirtyAlwaysRejectsAnExplicitRef(t *testing.T) {
	repo := newRunSourceTestRepo(t)

	if _, err := resolveRunSource(context.Background(), repo+"@feature-foo", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAlways}); err == nil {
		t.Fatal("explicit ref with --include-dirty=true: want error, got none")
	}
}

func TestResolveRunSourceIncludeDirtyAlwaysIgnoresARemoteSource(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	remoteURL := "file://" + filepath.ToSlash(repo)

	source, err := resolveRunSource(context.Background(), remoteURL, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAlways})
	if err != nil {
		t.Fatalf("remote source with --include-dirty=true: %v", err)
	}
	if source.Workspace.Mode != runWorkspaceModeClean {
		t.Fatalf("workspace = %#v, want clean", source.Workspace)
	}
}

// //PATH on the primary source is where the harness starts: a directory of a
// local repository, as DIR/PATH always was, and beneath where a remote one is
// placed (ADR 26-10-15-664 §3).
func TestResolveRunSourceStartsInItsPath(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	subdir := filepath.Join(repo, "nested", "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(testWorkspace(t))
	opts := runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto}

	local, err := resolveRunSource(context.Background(), repo+"//nested/work", opts)
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if want := wantRunDestination(t, repo, subdir); local.Destination != want {
		t.Fatalf("destination = %#v, want %#v", local.Destination, want)
	}
	if _, err := resolveRunSource(context.Background(), repo+"//not/there", opts); err == nil {
		t.Fatal("a local //PATH that is not there was accepted")
	}

	remote, err := resolveRunSource(context.Background(), "file://"+filepath.ToSlash(repo)+"@HEAD//nested/work", opts)
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	name := slugifySource(filepath.Base(repo))
	if remote.Destination.Directory != "/workspace/"+name || remote.Destination.WorkingDirectory != "/workspace/"+name+"/nested/work" {
		t.Fatalf("destination = %#v, want the checkout with the harness in nested/work", remote.Destination)
	}
	if remote.Checkout.Commit == "" {
		t.Fatalf("checkout = %#v, want HEAD resolved", remote.Checkout)
	}
}

// The create takes only the three answers a frontend settles on; anything else
// is a frontend's bug, refused rather than read as one of them.
func TestPromptOptionsRefuseAnUnknownIncludeDirty(t *testing.T) {
	if _, err := ParsePromptOptions(PromptOptions{Source: ".", IncludeDirty: "maybe"}, nil); err == nil {
		t.Fatal("an IncludeDirty that is none of auto, true or false was accepted")
	}
	opts, err := ParsePromptOptions(PromptOptions{Source: "."}, nil)
	if err != nil || opts.IncludeDirty != IncludeDirtyAuto {
		t.Fatalf("empty IncludeDirty = %q, %v, want auto", opts.IncludeDirty, err)
	}
}

func TestResolveRunSourceLocalSubdirectoryUsesRepoRootDestinationAndSubdirWorkingDirectory(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	subdir := filepath.Join(repo, "nested", "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(subdir)

	source, err := resolveRunSource(context.Background(), ".", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.LocalDirectory != repo || source.RepoRoot != repo {
		t.Fatalf("source identity = %#v, want repo root %s", source, repo)
	}
	if want := wantRunDestination(t, repo, subdir); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
}

func TestResolveRunSourceLocalSubdirectoryOutsideCurrentWorkingDirectoryKeepsSubdirWorkingDirectory(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	subdir := filepath.Join(repo, "nested", "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(testWorkspace(t))

	source, err := resolveRunSource(context.Background(), subdir, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if want := wantRunDestination(t, repo, subdir); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
}

func TestResolveRunSourceLocalRepoRootOutsideCurrentWorkingDirectoryUsesRepoRoot(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	t.Chdir(testWorkspace(t))

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if want := wantRunDestination(t, repo, repo); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
}

func TestResolvedRunSourceConvertsToAPIGitSource(t *testing.T) {
	source := resolvedRunSource{
		Kind:           runSourceKindGit,
		LocalDirectory: "/repo",
		UpstreamURL:    "git@github.com:example/project.git",
		Checkout: resolvedRunSourceCheckout{
			Commit:  "abc123",
			RefName: "feature-foo",
			RefType: runSourceRefTypeBranch,
		},
		Workspace: resolvedRunSourceWorkspace{
			Mode:        runWorkspaceModeDirty,
			SnapshotRef: "refs/discobox/run/snapshot",
			BaseCommit:  "abc123",
		},
		Destination: resolvedRunSourceDestination{
			Directory:        "/workspace/source",
			WorkingDirectory: "/workspace/source",
		},
	}

	apiSource, err := source.apiGitSource()
	if err != nil {
		t.Fatalf("apiGitSource: %v", err)
	}
	if apiSource.Kind != apiclientgen.GitSourceKindGit || apiSource.LocalDirectory.Value != "/repo" {
		t.Fatalf("api source identity = %#v", apiSource)
	}
	if got := apiSource.UpstreamUrl.Or(""); got != "git@github.com:example/project.git" {
		t.Fatalf("api upstream URL = %q", got)
	}
	checkout, ok := apiSource.Checkout.Get()
	if !ok || checkout.Commit.Value != "abc123" || checkout.RefName.Value != "feature-foo" || checkout.RefType.Value != runSourceRefTypeBranch {
		t.Fatalf("api checkout = %#v, ok=%t", checkout, ok)
	}
	workspace, ok := apiSource.Workspace.Get()
	if !ok || workspace.Mode.Value != apiclientgen.GitSourceWorkspaceModeDirty || workspace.SnapshotRef.Value != "refs/discobox/run/snapshot" || workspace.BaseCommit.Value != "abc123" {
		t.Fatalf("api workspace = %#v, ok=%t", workspace, ok)
	}
	destination, ok := apiSource.Destination.Get()
	if !ok || destination.Directory.Value != "/workspace/source" || destination.WorkingDirectory.Value != "/workspace/source" {
		t.Fatalf("api destination = %#v, ok=%t", destination, ok)
	}
}

func TestResolveRunSourceExplicitHEADIgnoresDirtyWorkspace(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	baseCommit := strings.TrimSpace(git("rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	source, err := resolveRunSource(context.Background(), repo+"@HEAD", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.Checkout.Commit != baseCommit || source.Checkout.RefName != "" || source.Checkout.RefType != runSourceRefTypeCommit {
		t.Fatalf("checkout = %#v, want explicit HEAD as commit", source.Checkout)
	}
	if source.Workspace.Mode != runWorkspaceModeClean || source.Workspace.SnapshotRef != "" {
		t.Fatalf("workspace = %#v, want clean explicit checkout", source.Workspace)
	}
}

func TestResolveRunSourceRemoteBranchPinsCommitAndKeepsBranchName(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	commit := strings.TrimSpace(git("rev-parse", "HEAD"))
	remoteURL := "file://" + filepath.ToSlash(repo)

	source, err := resolveRunSource(context.Background(), remoteURL+"@feature-foo", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.URL != remoteURL || source.LocalDirectory != "" {
		t.Fatalf("source identity = %#v, want remote URL", source)
	}
	if source.Checkout.Commit != commit || source.Checkout.RefName != "feature-foo" || source.Checkout.RefType != runSourceRefTypeBranch {
		t.Fatalf("checkout = %#v, want remote branch pinned to %s", source.Checkout, commit)
	}
	if source.Workspace.Mode != runWorkspaceModeClean {
		t.Fatalf("workspace = %#v, want clean", source.Workspace)
	}
}

func newRunSourceTestRepo(t *testing.T) string {
	t.Helper()
	repo := testWorkspace(t)
	git := runSourceTestGit(t, repo)
	git("init", "-b", "feature-foo")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	git("commit", "-m", "base")
	return repo
}

func runSourceTestGit(t *testing.T, dir string) func(...string) string {
	t.Helper()
	return func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, string(out))
		}
		return string(out)
	}
}

func TestResolveRunSourceDirectoryWithoutRepositoryCarriesEverythingAsASnapshot(t *testing.T) {
	dir := testWorkspace(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	source, err := resolveRunSource(context.Background(), dir, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	local := testLocalSources(source)

	// The directory is what the sandbox mirrors and what apply comes back to;
	// the repository the source was built in is somewhere else entirely.
	if source.LocalDirectory != dir || !source.NoLocalRepository {
		t.Fatalf("source identity = %#v, want %s recorded as a directory with no repository", source, dir)
	}
	if source.RepoRoot == dir || !filepath.IsAbs(source.RepoRoot) {
		t.Fatalf("repo root = %q, want a repository outside %s", source.RepoRoot, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("stat %s/.git = %v, want the user's directory left alone", dir, err)
	}
	if want := wantRunDestination(t, dir, dir); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
	if source.Checkout.Commit == "" || source.Checkout.RefName == "" || source.Checkout.RefType != runSourceRefTypeBranch {
		t.Fatalf("checkout = %#v, want a branch at the empty base commit", source.Checkout)
	}
	if source.Workspace.Mode != runWorkspaceModeDirty || !strings.HasPrefix(source.Workspace.SnapshotRef, runSnapshotRefPrefix) || source.Workspace.BaseCommit != source.Checkout.Commit {
		t.Fatalf("workspace = %#v, want a snapshot on the checked-out commit", source.Workspace)
	}

	git := runSourceTestGit(t, source.RepoRoot)
	// The base is a root commit of nothing, and the whole directory is the
	// uncommitted work on top of it.
	if parents := strings.TrimSpace(git("rev-list", "--parents", "-n", "1", source.Checkout.Commit)); parents != source.Checkout.Commit {
		t.Fatalf("base commit parents = %q, want the root commit %s alone", parents, source.Checkout.Commit)
	}
	if branchHead := strings.TrimSpace(git("rev-parse", "refs/heads/"+source.Checkout.RefName)); branchHead != source.Checkout.Commit {
		t.Fatalf("branch %s = %s, want the base commit %s", source.Checkout.RefName, branchHead, source.Checkout.Commit)
	}
	added := strings.Fields(git("diff", "--name-only", source.Checkout.Commit, source.Workspace.SnapshotRef))
	if strings.Join(added, ",") != "a.txt,sub/b.txt" {
		t.Fatalf("snapshot contents = %v, want every file in the directory", added)
	}

	local.Close()
	if _, err := os.Stat(source.RepoRoot); !os.IsNotExist(err) {
		t.Fatalf("stat %s = %v, want the repository removed once the source is delivered", source.RepoRoot, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatalf("the directory did not survive its repository: %v", err)
	}
}

func TestResolveRunSourceEmptyDirectoryWithoutRepositoryStartsFromTheEmptyCommit(t *testing.T) {
	dir := testWorkspace(t)

	source, err := resolveRunSource(context.Background(), dir, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	defer testLocalSources(source).Close()

	// Nothing to carry is not an error: an empty directory is a legitimate
	// place to start, and the sandbox gets the empty commit it checks out.
	if source.Workspace.Mode != runWorkspaceModeClean || source.Workspace.SnapshotRef != "" {
		t.Fatalf("workspace = %#v, want a clean checkout with no snapshot", source.Workspace)
	}
	git := runSourceTestGit(t, source.RepoRoot)
	if files := strings.TrimSpace(git("ls-tree", "-r", "--name-only", source.Checkout.Commit)); files != "" {
		t.Fatalf("base commit contains %q, want an empty tree", files)
	}
}

func TestResolveRunSourceDirectoryWithoutRepositoryRejectsARefItCannotHave(t *testing.T) {
	dir := testWorkspace(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// There is no history to name a ref in.
	if _, err := resolveRunSource(context.Background(), dir+"@main", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto}); err == nil {
		t.Fatal("an explicit ref against a directory with no repository was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("stat %s/.git = %v, want a rejected source to leave nothing behind", dir, err)
	}
}

// Declining the copy is an answer, not a cancel: it resolves to no source at
// all — not a repository of nothing at the directory's path — and the directory
// stays here untouched (ADR 0077 §1).
func TestResolveRunSourceDirectoryWithoutRepositoryNotCopiedResolvesToNoSource(t *testing.T) {
	dir := testWorkspace(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	asked := 0
	decline := func(_ context.Context, directory DirectoryCopy) (bool, error) {
		asked++
		if directory.Dir != dir {
			t.Fatalf("asked about %q, want the source directory %s", directory.Dir, dir)
		}
		if directory.Size == nil {
			t.Fatal("asked with nothing measuring the directory")
		}
		return false, nil
	}

	source, err := resolveRunSource(context.Background(), dir, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto, ConfirmCopy: decline})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	defer testLocalSources(source).Close()
	if asked != 1 {
		t.Fatalf("asked %d times, want exactly one question", asked)
	}
	if source.resolved() {
		t.Fatalf("source = %#v, want no source at all", source)
	}
	// Declining costs nothing: the repository the copy would have been indexed
	// into is never built, which is the whole reason the question comes first.
	if source.RepoRoot != "" || source.cleanup != nil {
		t.Fatalf("source = %#v, want nothing built over the directory", source)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("stat %s/.git = %v, want the user's directory left alone", dir, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatalf("the directory did not survive being left out: %v", err)
	}
}

// CopyDirectory=false is the same answer given ahead of time, and answering it
// that way asks nobody anything.
func TestResolveRunSourceDirectoryWithoutRepositoryCopyDirectoryFalseResolvesToNoSource(t *testing.T) {
	dir := testWorkspace(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	confirm := func(context.Context, DirectoryCopy) (bool, error) {
		t.Fatal("a copy answered ahead of time asked again")
		return false, nil
	}
	no := false

	source, err := resolveRunSource(context.Background(), dir, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever, CopyDirectory: &no, ConfirmCopy: confirm})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	defer testLocalSources(source).Close()
	if source.resolved() {
		t.Fatalf("source = %#v, want no source at all", source)
	}
}

// Accepting is the behavior the directory source has always had, and the
// question is not asked at all when there is no answer to it: nobody to ask,
// an answer already given, or nothing in the directory to copy.
func TestResolveRunSourceDirectoryWithoutRepositoryCopiesWhenItIsMeantTo(t *testing.T) {
	newDir := func(t *testing.T) string {
		t.Helper()
		dir := testWorkspace(t)
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	refuse := func(context.Context, DirectoryCopy) (bool, error) {
		t.Helper()
		t.Error("a question was asked that had already been answered")
		return false, nil
	}
	accept := func(context.Context, DirectoryCopy) (bool, error) { return true, nil }
	yes := true

	for _, tc := range []struct {
		name     string
		dir      func(*testing.T) string
		opts     runSourceOptions
		snapshot bool
	}{
		{name: "answered yes", dir: newDir, opts: runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto, ConfirmCopy: accept}, snapshot: true},
		{name: "answered ahead of time", dir: newDir, opts: runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto, CopyDirectory: &yes, ConfirmCopy: refuse}, snapshot: true},
		{name: "nobody to ask", dir: newDir, opts: runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto}, snapshot: true},
		// --include-dirty is about work on top of a commit; a directory with
		// no repository has none, so leaving dirty work out still copies it.
		{name: "include-dirty=false", dir: newDir, opts: runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever}, snapshot: true},
		{name: "empty directory", dir: testWorkspace, opts: runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto, ConfirmCopy: refuse}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := resolveRunSource(context.Background(), tc.dir(t), tc.opts)
			if err != nil {
				t.Fatalf("resolveRunSource: %v", err)
			}
			defer testLocalSources(source).Close()
			if snapshot := source.Workspace.Mode == runWorkspaceModeDirty; snapshot != tc.snapshot {
				t.Fatalf("workspace = %#v, want snapshot = %v", source.Workspace, tc.snapshot)
			}
		})
	}
}

func TestResolveRunSourceLocalRepositoryPushesOutOfThatRepository(t *testing.T) {
	repo := newRunSourceTestRepo(t)

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	if source.NoLocalRepository {
		t.Fatal("a real repository was reported as having none")
	}
	local := testLocalSources(source)
	root, err := local.pushRoot("")
	if err != nil || root != repo {
		t.Fatalf("pushRoot = %q, %v, want the repository %s", root, err, repo)
	}
	// Closing a real repository releases nothing: it was here before the run
	// and stays after it.
	local.Close()
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("stat %s/.git = %v, want the user's repository untouched", repo, err)
	}
}

// testLocalSources is the single-source LocalSources a create builds for a
// sandbox with no source code references.
func testLocalSources(source resolvedRunSource) *LocalSources {
	local := &LocalSources{}
	local.add("", source)
	return local
}

// wantRunDestination is where a local repo root and working directory land
// inside the sandbox on the platform the test is running on.
//
// On a POSIX host the destination mirrors the host path, because a POSIX path
// is already usable inside the sandbox. A Windows path is not -- the sandbox
// runs Linux -- so it is mirrored under the /mnt name WSL gives that same path.
// The invariant both share, and what these tests are really about, is that the
// working directory sits at the same relative position under the source root.
func wantRunDestination(t *testing.T, repoRoot, workingDirectory string) resolvedRunSourceDestination {
	t.Helper()
	if runtime.GOOS != "windows" {
		return resolvedRunSourceDestination{Directory: repoRoot, WorkingDirectory: workingDirectory}
	}
	return resolvedRunSourceDestination{
		Directory:        wantWSLPath(t, repoRoot),
		WorkingDirectory: wantWSLPath(t, workingDirectory),
	}
}

// wantSandboxPath is the path a host directory has inside the sandbox on the
// platform the test is running on.
func wantSandboxPath(t *testing.T, hostPath string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return hostPath
	}
	return wantWSLPath(t, hostPath)
}

// wantWSLPath spells a Windows path the way WSL mounts it, written out here
// rather than taken from the code under test.
func wantWSLPath(t *testing.T, hostPath string) string {
	t.Helper()
	volume := filepath.VolumeName(hostPath)
	if len(volume) != 2 || volume[1] != ':' {
		t.Fatalf("test path %s has no drive letter to mount", hostPath)
	}
	return path.Clean("/mnt/" + strings.ToLower(volume[:1]) + filepath.ToSlash(hostPath[len(volume):]))
}

func TestWSLPathLowercasesTheDriveAndKeepsTheRestOfTheCase(t *testing.T) {
	for _, tt := range []struct {
		hostPath string
		want     string
		ok       bool
	}{
		{hostPath: `E:\src\disco2`, want: "/mnt/e/src/disco2", ok: true},
		{hostPath: `C:\Users\darre`, want: "/mnt/c/Users/darre", ok: true},
		{hostPath: "C:/Users/darre", want: "/mnt/c/Users/darre", ok: true},
		{hostPath: `c:\`, want: "/mnt/c", ok: true},
		// A path on a share, or already inside a distro, has no /mnt name.
		{hostPath: `\\wsl$\Ubuntu\home\darre`},
		{hostPath: `\\server\share\src`},
		{hostPath: "/home/darre"},
		{hostPath: "relative/path"},
	} {
		got, ok := wslPath(tt.hostPath)
		if ok != tt.ok || got != tt.want {
			t.Errorf("wslPath(%q) = %q, %t, want %q, %t", tt.hostPath, got, ok, tt.want, tt.ok)
		}
	}
}

func TestResolveRunSourceUnbornRepositoryCarriesTheWorkingTreeAsASnapshot(t *testing.T) {
	repo := newUnbornRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Staged for a first commit the user has not made yet: the real index must
	// come back exactly as it was.
	git("add", "a.txt")
	statusBefore := git("status", "--porcelain=v1", "--untracked-files=all")

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}

	// The repository is the user's own, so it is what the sandbox mirrors and
	// what a later push delivers out of — no repository was built anywhere else.
	if source.LocalDirectory != repo || source.RepoRoot != repo || source.NoLocalRepository {
		t.Fatalf("source identity = %#v, want the repository at %s itself", source, repo)
	}
	if !source.NoLocalCommits {
		t.Fatalf("source = %#v, want a repository reported as having no commits", source)
	}
	if want := wantRunDestination(t, repo, repo); source.Destination != want {
		t.Fatalf("destination = %#v, want %#v", source.Destination, want)
	}
	if source.Checkout.RefName != "main" || source.Checkout.RefType != runSourceRefTypeBranch || source.Checkout.Commit == "" {
		t.Fatalf("checkout = %#v, want the unborn branch at the empty base commit", source.Checkout)
	}
	if source.Workspace.Mode != runWorkspaceModeDirty || !strings.HasPrefix(source.Workspace.SnapshotRef, runSnapshotRefPrefix) || source.Workspace.BaseCommit != source.Checkout.Commit {
		t.Fatalf("workspace = %#v, want a snapshot on the checked-out commit", source.Workspace)
	}

	if parents := strings.TrimSpace(git("rev-list", "--parents", "-n", "1", source.Checkout.Commit)); parents != source.Checkout.Commit {
		t.Fatalf("base commit parents = %q, want the root commit %s alone", parents, source.Checkout.Commit)
	}
	if files := strings.TrimSpace(git("ls-tree", "-r", "--name-only", source.Checkout.Commit)); files != "" {
		t.Fatalf("base commit contains %q, want an empty tree", files)
	}
	added := strings.Fields(git("diff", "--name-only", source.Checkout.Commit, source.Workspace.SnapshotRef))
	if strings.Join(added, ",") != "a.txt,sub/b.txt" {
		t.Fatalf("snapshot contents = %v, want every file in the working tree", added)
	}

	// HEAD is still unborn and the branch still does not exist: the user's
	// first commit is theirs to write.
	if !gitunborn.HeadIsUnborn(context.Background(), repo) {
		t.Fatalf("HEAD is born after resolving, want %s left with no commits", repo)
	}
	if statusAfter := git("status", "--porcelain=v1", "--untracked-files=all"); statusAfter != statusBefore {
		t.Fatalf("status = %q, want the index and working tree untouched (%q)", statusAfter, statusBefore)
	}
}

func TestResolveRunSourceEmptyUnbornRepositoryStartsFromTheEmptyCommit(t *testing.T) {
	repo := newUnbornRunSourceTestRepo(t)

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}

	// `git init` in an empty directory is how a project that does not exist yet
	// gets started: the sandbox comes up on the empty base at that path.
	if source.Workspace.Mode != runWorkspaceModeClean || source.Workspace.SnapshotRef != "" {
		t.Fatalf("workspace = %#v, want a clean checkout with no snapshot", source.Workspace)
	}
	if !source.NoLocalCommits || source.Checkout.Commit == "" {
		t.Fatalf("source = %#v, want the empty base commit reported as having no local commits", source)
	}
	// Nothing else in the repository points at the base commit, so it has to be
	// a ref or a later delivery is racing git's own pruning.
	git := runSourceTestGit(t, repo)
	refs := strings.TrimSpace(git("for-each-ref", "--format=%(objectname)", runSnapshotRefPrefix))
	if !strings.Contains(refs, source.Checkout.Commit) {
		t.Fatalf("refs under %s = %q, want the base commit %s held by one", runSnapshotRefPrefix, refs, source.Checkout.Commit)
	}
}

// A repository with no commits has no committed history to start from, so
// leaving --include-dirty off does not cut it from nothing: its files are
// carried in, as with the flag.
func TestResolveRunSourceUnbornRepositoryCarriesItsFilesWithoutTheFlag(t *testing.T) {
	repo := newUnbornRunSourceTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	source, err := resolveRunSource(context.Background(), repo, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever})
	if err != nil {
		t.Fatalf("resolveRunSource: %v", err)
	}
	defer testLocalSources(source).Close()

	if source.Kind != runSourceKindGit || source.LocalDirectory != repo {
		t.Fatalf("source = %#v, want the repository kept at %s", source, repo)
	}
	if source.Workspace.Mode != runWorkspaceModeDirty || source.Workspace.SnapshotRef == "" {
		t.Fatalf("workspace = %#v, want the working tree carried in", source.Workspace)
	}
}

func TestResolveRunSourceUnbornRepositoryRefusesAnExplicitRef(t *testing.T) {
	repo := newUnbornRunSourceTestRepo(t)

	_, err := resolveRunSource(context.Background(), repo+"@main", runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
	if err == nil {
		t.Fatal("resolveRunSource accepted a ref in a repository with no commits")
	}
	// git's own "Needed a single revision" names neither the repository nor
	// what is actually wrong with the request.
	if !strings.Contains(err.Error(), "no commits yet") || !strings.Contains(err.Error(), repo) {
		t.Fatalf("error = %v, want it to name %s and its missing history", err, repo)
	}
}

// newUnbornRunSourceTestRepo is what `git init` leaves behind: a repository
// whose HEAD names a branch that has no commits.
func newUnbornRunSourceTestRepo(t *testing.T) string {
	t.Helper()
	repo := testWorkspace(t)
	git := runSourceTestGit(t, repo)
	git("init", "-b", "main")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test User")
	return repo
}

// The rule itself: a source keeps its own path inside the sandbox only from a
// root the sandbox may hold, and is placed at the default location otherwise
// (ADR 26-09-09-044 on source host paths). The unsafe half is what matters — /tmp is a
// tmpfs systemd mounts over during boot, so a source targeted there is a mount
// point that comes up empty.
func TestLocalRunDestinationMirrorsOnlySafeRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX roots; the Windows mapping is TestLocalRunDestinationWindows*")
	}
	for _, tc := range []struct {
		repo string
		want string
	}{
		{"/home/darren/src/app", "/home/darren/src/app"},
		{"/Users/darren/src/app", "/Users/darren/src/app"},
		{"/mnt/c/src/app", "/mnt/c/src/app"},
		{"/mnt/data/app", "/mnt/data/app"},
		{"/workspace/app", "/workspace/app"},
		{"/Volumes/External/app", "/Volumes/External/app"},
		{"/media/darren/stick/app", "/media/darren/stick/app"},
		{"/srv/app", "/srv/app"},
		{"/opt/app", "/opt/app"},
		{"/data/app", "/data/app"},
		// An ostree home, which is what git reports on Silverblue and friends.
		{"/var/home/me/src/app", "/var/home/me/src/app"},

		{"/tmp/scratch/app", defaultRunSourceDir(linuxSandbox)},
		{"/var/lib/app", defaultRunSourceDir(linuxSandbox)},
		{"/var/tmp/app", defaultRunSourceDir(linuxSandbox)},
		// udisks2 mounts removable media here on Fedora and Arch, and it
		// cannot be mirrored: /run is systemd's tmpfs inside the sandbox.
		{"/run/media/me/stick/app", defaultRunSourceDir(linuxSandbox)},
		{"/etc/app", defaultRunSourceDir(linuxSandbox)},
		{"/usr/local/src/app", defaultRunSourceDir(linuxSandbox)},
		{"/app", defaultRunSourceDir(linuxSandbox)},
		// What the image installs into a root that is otherwise the user's:
		// mounting over it takes the discobox's own runc with it.
		{"/opt/discobox", defaultRunSourceDir(linuxSandbox)},
		{"/opt/discobox/checkout", defaultRunSourceDir(linuxSandbox)},
		// The roots themselves are not sources: a repository at /home is not a
		// checkout, and mounting over the whole of one is what this prevents.
		{"/home", defaultRunSourceDir(linuxSandbox)},
		{"/workspace", defaultRunSourceDir(linuxSandbox)},
	} {
		got := localRunDestination(linuxSandbox, tc.repo, tc.repo)
		if got.Directory != tc.want || got.WorkingDirectory != tc.want {
			t.Errorf("%s -> %#v, want %s", tc.repo, got, tc.want)
		}
	}
}

// A clamped source still starts the harness in the subdirectory that was asked
// for: what it loses is the spelling on this machine, not the position within
// the repository.
func TestLocalRunDestinationClampKeepsTheSubdirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX roots")
	}
	got := localRunDestination(linuxSandbox, "/tmp/scratch/app", "/tmp/scratch/app/services/api")
	want := resolvedRunSourceDestination{
		Directory:        "/workspace/source",
		WorkingDirectory: "/workspace/source/services/api",
	}
	if got != want {
		t.Fatalf("destination = %#v, want %#v", got, want)
	}
}

// Two references from an unmirrorable root are placed by their own names, not
// both onto the primary's default directory — which is the collision the
// by-name placement exists to prevent.
func TestReferenceDestinationPlacesUnmirrorableSourcesByName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX roots")
	}
	api := resolvedRunSource{
		LocalDirectory: "/tmp/scratch/api",
		Destination:    localRunDestination(linuxSandbox, "/tmp/scratch/api", "/tmp/scratch/api"),
	}
	web := resolvedRunSource{
		LocalDirectory: "/tmp/other/web",
		Destination:    localRunDestination(linuxSandbox, "/tmp/other/web", "/tmp/other/web"),
	}

	apiDir, apiName := referenceDestination(linuxSandbox, api, referencePlacement{})
	webDir, _ := referenceDestination(linuxSandbox, web, referencePlacement{})
	if apiDir != "/workspace/api" || apiName != "api" {
		t.Fatalf("api -> %q named %q, want /workspace/api named api", apiDir, apiName)
	}
	if webDir != "/workspace/web" {
		t.Fatalf("web -> %q, want /workspace/web", webDir)
	}
	if apiDir == webDir {
		t.Fatal("two clamped references landed on one directory")
	}
}

// A reference whose path the sandbox may hold still keeps it, which is the
// whole point of the mirroring rule.
func TestReferenceDestinationKeepsAMirrorablePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX roots")
	}
	source := resolvedRunSource{
		LocalDirectory: "/home/darren/src/api",
		Destination:    localRunDestination(linuxSandbox, "/home/darren/src/api", "/home/darren/src/api"),
	}
	dir, name := referenceDestination(linuxSandbox, source, referencePlacement{})
	if dir != "/home/darren/src/api" || name != "api" {
		t.Fatalf("reference -> %q named %q, want its own path named api", dir, name)
	}
}

// Only a Linux sandbox keeps a source's host path. Any other is a VM sharing
// no filesystem with this machine, so a source goes under its working root by
// name, spelled the way that platform spells a path (ADR 0145 §6).
func TestLocalRunDestinationOnANonLinuxSandboxIsTheWorkingRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX host paths")
	}
	for _, tc := range []struct {
		name    string
		sandbox platform.Platform
		want    resolvedRunSourceDestination
	}{
		{
			name:    "darwin",
			sandbox: platform.Platform{OS: "darwin", Arch: "arm64"},
			want:    resolvedRunSourceDestination{Directory: "/workspace/source", WorkingDirectory: "/workspace/source/services/api"},
		},
		{
			name:    "windows",
			sandbox: platform.Platform{OS: "windows", Arch: "amd64"},
			want:    resolvedRunSourceDestination{Directory: `C:\workspace\source`, WorkingDirectory: `C:\workspace\source\services\api`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := localRunDestination(tc.sandbox, "/Users/darren/src/app", "/Users/darren/src/app/services/api")
			if got != tc.want {
				t.Fatalf("destination = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// A reference on a Windows sandbox lands under its working root, by name.
func TestReferenceDestinationOnAWindowsSandbox(t *testing.T) {
	windows := platform.Platform{OS: "windows", Arch: "amd64"}
	source := resolvedRunSource{URL: "https://github.com/discobox-ai/discobox.git"}
	dir, name := referenceDestination(windows, source, referencePlacement{})
	if dir != `C:\workspace\discobox` || name != "discobox" {
		t.Fatalf("reference -> %q named %q, want C:\\workspace\\discobox named discobox", dir, name)
	}
	if got := defaultRunDestination(windows); got.Directory != `C:\workspace\source` || got.WorkingDirectory != got.Directory {
		t.Fatalf("default destination = %#v", got)
	}
}

// What a source is on GitHub is asked without creating anything: a URL names
// its repository, a clone names the one its checkout's remote does, and a
// directory with no remote there names none.
func TestSourceGitHubRepository(t *testing.T) {
	ctx := context.Background()
	const want = "https://github.com/example/project"
	for _, remote := range []string{want, want + ".git", want + ".git@main", "git@github.com:example/project.git"} {
		if got := SourceGitHubRepository(ctx, remote); got != want {
			t.Fatalf("SourceGitHubRepository(%q) = %q, want %q", remote, got, want)
		}
	}

	repoRoot := newRunSourceTestRepo(t)
	if got := SourceGitHubRepository(ctx, repoRoot); got != "" {
		t.Fatalf("a clone with no remote = %q, want none", got)
	}
	git := runSourceTestGit(t, repoRoot)
	git("remote", "add", "origin", "git@github.com:example/project.git")
	if got := SourceGitHubRepository(ctx, repoRoot); got != want {
		t.Fatalf("a clone of it = %q, want %q", got, want)
	}
	git("remote", "set-url", "origin", "https://gitlab.com/example/project.git")
	if got := SourceGitHubRepository(ctx, repoRoot); got != "" {
		t.Fatalf("a clone of a repository somewhere else = %q, want none", got)
	}
}

// Leaving uncommitted work out is the default, so it is said: a person who
// forgot --include-dirty hears that their edits are not in the discobox. A
// clean working tree says nothing.
func TestResolveRunSourceWarnsAboutWorkLeftOut(t *testing.T) {
	repo := newRunSourceTestRepo(t)
	var warnings []string
	opts := runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever, Warn: func(w string) { warnings = append(warnings, w) }}

	source, err := resolveRunSource(context.Background(), repo, opts)
	if err != nil {
		t.Fatalf("resolveRunSource (clean): %v", err)
	}
	testLocalSources(source).Close()
	if len(warnings) != 0 {
		t.Fatalf("a clean tree warned: %q", warnings)
	}

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	source, err = resolveRunSource(context.Background(), repo, opts)
	if err != nil {
		t.Fatalf("resolveRunSource (dirty): %v", err)
	}
	defer testLocalSources(source).Close()
	if source.Workspace.Mode == runWorkspaceModeDirty {
		t.Fatal("the work was carried in although --include-dirty was not given")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "1 uncommitted change left out (--include-dirty carries them)") {
		t.Fatalf("warnings = %q", warnings)
	}
}

// A submodule this machine has not checked out is not brought in, and the
// create says which; with uncommitted work carried, so is the work inside a
// submodule that is, since a submodule arrives at its commit.
func TestResolveRunSourceNamesSubmodulesItDoesNotBringIn(t *testing.T) {
	library := newRunSourceTestRepoIn(t, t.TempDir(), "library")
	other := newRunSourceTestRepoIn(t, t.TempDir(), "other")
	repo := newRunSourceTestRepo(t)
	git := runSourceTestGit(t, repo)
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", library, "lib")
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", other, "third party/other")
	git("commit", "-q", "-m", "submodules")
	git("submodule", "deinit", "-q", "--force", "third party/other")
	if err := os.WriteFile(filepath.Join(repo, "lib", "edited.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		dirty IncludeDirty
		want  []string
	}{
		{IncludeDirtyNever, []string{"1 submodule is not brought in: third party/other (not checked out here)"}},
		{IncludeDirtyAlways, []string{"1 submodule is not brought in: third party/other (not checked out here)", "uncommitted changes inside lib left out"}},
	} {
		var warnings []string
		opts := runSourceOptions{Platform: linuxSandbox, IncludeDirty: tc.dirty, Warn: func(w string) { warnings = append(warnings, w) }}
		source, err := resolveRunSource(context.Background(), repo, opts)
		if err != nil {
			t.Fatalf("resolveRunSource (include-dirty %s): %v", tc.dirty, err)
		}
		testLocalSources(source).Close()
		for _, want := range tc.want {
			if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) }) {
				t.Errorf("include-dirty %s: warnings = %q, want one saying %q", tc.dirty, warnings, want)
			}
		}
		if tc.dirty == IncludeDirtyNever && slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "inside lib") }) {
			t.Errorf("include-dirty false named the work inside a submodule apart from the work left out: %q", warnings)
		}
	}
}

// A remote source learns the branch its remote's HEAD names in the lookup that
// pins it, whichever ref it pins, so the sandbox's origin/HEAD can name it.
// The remote's own HEAD, and any ref of the remote ending in /HEAD, is listed
// beside an explicit ref and never taken for it.
func TestResolveRunSourceRemoteKnowsItsDefaultBranch(t *testing.T) {
	repo := newRunSourceTestRepoIn(t, t.TempDir(), "widget")
	git := runSourceTestGit(t, repo)
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("tag", "v1")
	git("checkout", "-q", "-b", "feature")
	git("commit", "-q", "--allow-empty", "-m", "on feature")
	feature := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("checkout", "-q", "main")
	git("commit", "-q", "--allow-empty", "-m", "on main")
	head := strings.TrimSpace(git("rev-parse", "HEAD"))
	// A ref named like a remote's HEAD, at a commit no answer below is.
	git("update-ref", "refs/remotes/upstream/HEAD", feature)
	remoteURL := "file://" + filepath.ToSlash(repo)

	for _, tc := range []struct {
		arg, commit, name, refType string
	}{
		{remoteURL, head, "main", runSourceRefTypeBranch},
		{remoteURL + "@feature", feature, "feature", runSourceRefTypeBranch},
		{remoteURL + "@v1", base, "v1", runSourceRefTypeTag},
	} {
		source, err := resolveRunSource(context.Background(), tc.arg, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyAuto})
		if err != nil {
			t.Fatalf("resolveRunSource(%s): %v", tc.arg, err)
		}
		if source.Checkout.Commit != tc.commit || source.Checkout.RefName != tc.name || source.Checkout.RefType != tc.refType {
			t.Fatalf("%s: checkout = %#v, want %s %q at %s", tc.arg, source.Checkout, tc.refType, tc.name, tc.commit)
		}
		if source.DefaultBranch != "main" {
			t.Fatalf("%s: default branch = %q, want main", tc.arg, source.DefaultBranch)
		}
		api, err := source.apiGitSource()
		if err != nil {
			t.Fatal(err)
		}
		if got := api.DefaultBranch.Or(""); got != "main" {
			t.Fatalf("%s: request's defaultBranch = %q, want main", tc.arg, got)
		}
	}
}

// A local checkout's default branch is its own record of its remote's HEAD,
// as a clone wrote it, and nothing when it has none.
func TestResolveRunSourceLocalKnowsItsRemotesDefaultBranch(t *testing.T) {
	remote := newRunSourceTestRepoIn(t, t.TempDir(), "widget")
	runSourceTestGit(t, remote)("branch", "trunk")
	clone := filepath.Join(testWorkspace(t), "widget")
	runSourceTestGit(t, filepath.Dir(clone))("clone", "--quiet", remote, clone)
	git := runSourceTestGit(t, clone)
	git("remote", "set-url", "origin", "https://git.invalid/acme/widget.git")
	git("checkout", "-q", "-b", "work")

	resolve := func() resolvedRunSource {
		t.Helper()
		source, err := resolveRunSource(context.Background(), clone, runSourceOptions{Platform: linuxSandbox, IncludeDirty: IncludeDirtyNever})
		if err != nil {
			t.Fatalf("resolveRunSource: %v", err)
		}
		return source
	}
	if got := resolve().DefaultBranch; got != "main" {
		t.Fatalf("default branch = %q, want main, as the clone recorded it", got)
	}
	git("remote", "set-head", "origin", "trunk")
	if got := resolve().DefaultBranch; got != "trunk" {
		t.Fatalf("default branch = %q, want trunk, as the checkout now records it", got)
	}
	git("remote", "set-head", "origin", "--delete")
	if got := resolve().DefaultBranch; got != "" {
		t.Fatalf("default branch = %q, want none for a checkout with no origin/HEAD", got)
	}
}
