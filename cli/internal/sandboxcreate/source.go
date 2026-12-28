package sandboxcreate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/gitunborn"
	"github.com/discobox-ai/discobox/cli/internal/origin"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/discobox-ai/discobox/internal/hostid"
	"github.com/discobox-ai/discobox/internal/originkey"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pkg/sourceref"
	"github.com/discobox-ai/x/gitutil"
	"github.com/discobox-ai/x/id"
)

const (
	runSourceKindGit       = "git"
	runWorkspaceModeClean  = "clean"
	runWorkspaceModeDirty  = "dirty"
	runSourceRefTypeBranch = "branch"
	runSourceRefTypeTag    = "tag"
	runSourceRefTypeCommit = "commit"
	runSnapshotRefPrefix   = "refs/discobox/run/"
	// defaultRunSourceName is the subdirectory of the sandbox's working root a
	// local source with no host path of its own to keep goes in, and a remote
	// one whose name cannot be its directory (defaultRunSourceDir).
	defaultRunSourceName = "source"
	defaultRemoteBranch  = "HEAD"
	// wslDriveRoot is where WSL mounts the Windows drives, and so where a
	// Windows host path is mirrored to inside a sandbox.
	wslDriveRoot = "/mnt"
	// maxRunSourceSlugLen is the API's slug limit.
	maxRunSourceSlugLen      = 63
	runSnapshotCommitMessage = "discobox run workspace snapshot\n"
	runEmptyBaseMessage      = "discobox run empty base\n"
)

// IncludeDirty decides whether uncommitted local work on top of a checked-out
// commit is carried into the sandbox as a workspace snapshot. A frontend
// settles it before the create: `discobox run` from its --include-dirty bool,
// the console from its create card's row or its own dialog.
type IncludeDirty string

const (
	// IncludeDirtyAuto is the question not yet answered, which a frontend
	// answers before the create; one that reaches the create includes the work.
	IncludeDirtyAuto IncludeDirty = "auto"
	// IncludeDirtyAlways always snapshots a dirty local workspace.
	IncludeDirtyAlways IncludeDirty = "true"
	// IncludeDirtyNever starts from the checked-out commit and leaves
	// uncommitted work behind.
	IncludeDirtyNever IncludeDirty = "false"
)

// DirectoryCopy describes a source directory that is in no Git repository, so a
// frontend can ask whether to copy it into the sandbox. Everything in such a
// directory is uncommitted work, so the whole of it is what the answer decides
// about.
type DirectoryCopy struct {
	Dir string
	// Size is counting what copying would carry, and keeps counting while the
	// question is on screen: a frontend polls it until it reports Done rather
	// than making the user wait for a number before being asked anything. It
	// stops when the confirmation returns.
	Size *DirectoryWalk
}

// ConfirmCopyDirectoryFunc asks the user whether to copy a directory in no Git
// repository into the sandbox. A nil func means nobody can be asked, and the
// directory is copied rather than a sandbox coming up with nothing in it.
type ConfirmCopyDirectoryFunc func(context.Context, DirectoryCopy) (bool, error)

// runSourceOptions carries the caller's policy for what local content reaches
// the sandbox into source resolution.
type runSourceOptions struct {
	// Platform is the sandbox's, which every path placed in it is judged by
	// (ADR 0145 §6).
	Platform      platform.Platform
	IncludeDirty  IncludeDirty
	ConfirmCopy   ConfirmCopyDirectoryFunc
	CopyDirectory *bool
	// Warn is told about uncommitted work left out, which would otherwise
	// vanish without a word. Nil says nothing.
	Warn func(string)
	// Remote holds the create's remote ref lookups, started ahead of the
	// sources that need them (remoteRefs). Nil looks each one up in its turn.
	Remote *remoteRefs
}

type resolvedRunSource struct {
	Kind string
	// Slug names this source's repository in the sandbox, and is what a push
	// addresses. It is set only for a source code reference, whose name is the
	// client's to choose; the primary source leaves it to the server, which
	// calls it "primary".
	Slug           string
	URL            string
	LocalDirectory string
	// RepoRoot is where git commands for this source run: the repository root
	// of a local source, and the throwaway repository built over the directory
	// when the directory is in no repository at all.
	RepoRoot string
	// NoLocalRepository states that LocalDirectory holds no repository, so
	// nothing can be cloned from it however reachable it is.
	NoLocalRepository bool
	// NoLocalCommits states that the repository at LocalDirectory has no
	// commits, so a clone of it yields nothing either. Unlike
	// NoLocalRepository the commits are still here afterwards: they were
	// written into the user's own repository (ADR 0083).
	NoLocalCommits bool
	// NoLocalGitDirectory states that the repository at LocalDirectory has no
	// Git directory in place at its .git — a linked worktree or submodule
	// checkout — so there is nothing there a sandbox's origin may be bound to
	// (ADR 0093). Its commits stay here, as NoLocalCommits' do.
	NoLocalGitDirectory bool
	// UpstreamURL is the local repository's remote, which the sandbox has as
	// its origin and which names the pool cache the source is delivered into.
	// Empty when the repository has none a sandbox could reach (localRemote).
	UpstreamURL string
	SSH         *sandboxconfig.SourceSSH
	// DefaultBranch is the branch UpstreamURL's HEAD names, as this client
	// last knew it: the local checkout's own <remote>/HEAD, or what a remote
	// source's remote answered. The sandbox's origin/HEAD names it. Empty
	// when that is not known here.
	DefaultBranch string
	Checkout      resolvedRunSourceCheckout
	Workspace     resolvedRunSourceWorkspace
	Destination   resolvedRunSourceDestination
	// cleanup releases the throwaway repository, and is nil for a source that
	// did not need one.
	cleanup func()
}

// LocalSources holds the repositories used for source delivery. Before create,
// non-Git snapshots are published to the private pending-sources store. Close
// releases temporary resources and delivery locks; durable entries survive
// until aggregate delivery is confirmed (ADR 26-11-05-928).
type LocalSources struct {
	sources []localSource
}

// localSource is one resolved source's repository, addressed by the same key
// the create request filed the source under: empty for the primary source, and
// the source code reference key — the sandbox directory it lands in — for a
// reference.
type localSource struct {
	key      string
	repoRoot string
	cleanup  func()
	pending  string
	release  func()
}

// add records the repository a resolved source was built from. The zero key is
// the primary source.
func (s *LocalSources) add(key string, resolved resolvedRunSource) {
	s.sources = append(s.sources, localSource{key: key, repoRoot: resolved.RepoRoot, cleanup: resolved.cleanup})
}

// Close releases every local source. It is safe to call on a nil value and to
// call more than once, so a caller can defer it and still close early.
func (s *LocalSources) Close() {
	if s == nil {
		return
	}
	for i := range s.sources {
		if s.sources[i].release != nil {
			s.sources[i].release()
			s.sources[i].release = nil
		}
		if s.sources[i].cleanup == nil {
			continue
		}
		s.sources[i].cleanup()
		s.sources[i].cleanup = nil
	}
}

// resolved reports whether resolution produced a source at all. The zero value
// is the answer for a directory in no repository whose copy was declined:
// nothing of it travels, so there is nothing to check out, and the sandbox is
// built with no source the way --no-source asks for outright (ADR 0077 §1).
func (s resolvedRunSource) resolved() bool { return s.Kind != "" }

// close releases the throwaway repository a resolved source built, for the
// paths that fail before it is handed to a LocalSources.
func (s resolvedRunSource) close() {
	if s.cleanup != nil {
		s.cleanup()
	}
}

type resolvedRunSourceCheckout struct {
	Commit  string
	RefName string
	RefType string
}

type resolvedRunSourceWorkspace struct {
	Mode        string
	SnapshotRef string
	BaseCommit  string
}

type resolvedRunSourceDestination struct {
	Directory        string
	WorkingDirectory string
}

func resolveRunSource(ctx context.Context, sourceArg string, opts runSourceOptions) (resolvedRunSource, error) {
	source, err := ParseSource(sourceArg)
	if err != nil {
		return resolvedRunSource{}, err
	}
	explicitRef := source.Ref != ""
	if source.Kind == sourceref.Git {
		// A remote repository has no working tree, so it has no uncommitted
		// work for --include-dirty to decide about, whatever its value.
		resolved, err := resolveRemoteRunSource(ctx, source.Location, source.Ref, explicitRef, opts)
		if err != nil {
			return resolved, err
		}
		resolved.SSH = sourceSSH(ctx, source.Location)
		if source.Path == "" {
			return resolved, nil
		}
		// //PATH is where the harness starts, beneath where the repository is
		// placed. Whether the commit holds it is asked where the commit is
		// fetched: when the source is delivered (remoteWorkingPath).
		paths := sandboxpath.For(opts.Platform)
		resolved.Destination.WorkingDirectory = paths.Join(resolved.Destination.Directory, source.Path)
		return resolved, nil
	}
	// DIR//PATH is DIR/PATH: a directory inside the repository the harness
	// starts in, which a local source has always been able to name.
	resolved, err := resolveLocalRunSource(ctx, SourceDirectory(source), source.Ref, explicitRef, opts)
	if err == nil {
		resolved.SSH = sourceSSH(ctx, resolved.UpstreamURL)
	}
	return resolved, err
}

// ParseSource reads a source argument (ADR 26-10-15-664) and settles it
// on this machine: a GitHub shorthand that is not a directory here is the
// repository, and a directory is made absolute.
func ParseSource(sourceArg string) (sourceref.Ref, error) {
	if strings.TrimSpace(sourceArg) == "" {
		return sourceref.Ref{}, errors.New("source directory or Git repository is required")
	}
	source, err := sourceref.Parse(sourceArg)
	if err != nil {
		return sourceref.Ref{}, fmt.Errorf("source %s: %w", sourceArg, err)
	}
	return source.Resolve("")
}

// SourceDirectory is the directory a local source names: its location, and
// its //PATH beneath that.
func SourceDirectory(source sourceref.Ref) string {
	if source.Path == "" {
		return source.Location
	}
	return filepath.Join(source.Location, filepath.FromSlash(source.Path))
}

// OriginKeys are the origin keys `discobox ls` lists for sourceArg (ADR 0111
// §3): the one a discobox cut from sourceArg on this machine is filed under,
// and this machine's own, which files its discoboxes with no source. Any @REF
// suffix is dropped, so every discobox cut from one place shares its key
// whatever ref it checked out.
func OriginKeys(ctx context.Context, sourceArg string) (sourceKey, hostKey string, err error) {
	host, err := hostid.Get()
	if err != nil {
		return "", "", err
	}
	root, err := SourceRoot(ctx, sourceArg)
	if err != nil {
		return "", "", err
	}
	return originkey.Of(host, root), originkey.Host(host), nil
}

// SourceRoot is the root a create from sourceArg records for its primary
// source — what the server's GitSource.Root reads back, and so what an origin
// key hashes: a remote URL in the form the request carries it, and a
// directory's repository root, or the directory itself outside one.
func SourceRoot(ctx context.Context, sourceArg string) (string, error) {
	if strings.TrimSpace(sourceArg) == "" {
		sourceArg = "."
	}
	source, err := ParseSource(sourceArg)
	if err != nil {
		return "", err
	}
	if source.Kind == sourceref.Git {
		return remoteSourceRoot(source.Location), nil
	}
	return origin.ProjectPath(ctx, SourceDirectory(source))
}

// remoteSourceRoot is a remote URL in the form the create request carries it:
// parsed and printed again (apiGitSource), which is the string the server
// stores. A URL that does not parse is left as written; the create refuses it
// before anything is filed under it.
func remoteSourceRoot(source string) string {
	u, err := url.Parse(source)
	if err != nil {
		return source
	}
	return u.String()
}

// LocalProjectDirectory is the directory on this machine a command acting on
// sourceArg works in: a local source's repository root, or the working
// directory's when the source is a remote repository, which has no local
// directory of its own. It is where the launcher keeps its prompt draft and
// reads its branch from. It is not where a discobox is filed; that is its
// origin key.
func LocalProjectDirectory(ctx context.Context, sourceArg string) (string, error) {
	dir := ""
	if strings.TrimSpace(sourceArg) != "" {
		source, err := ParseSource(sourceArg)
		if err != nil {
			return "", err
		}
		if source.Kind != sourceref.Git {
			dir = SourceDirectory(source)
		}
	}
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		dir = cwd
	}
	return origin.ProjectPath(ctx, dir)
}

func (s resolvedRunSource) apiGitSource() (*apimodel.GitSource, error) {
	source := &apimodel.GitSource{Kind: apiclientgen.GitSourceKindGit}
	source.SetSlug(optionalString(s.Slug))
	if s.URL != "" {
		u, err := url.Parse(s.URL)
		if err != nil {
			return nil, err
		}
		source.SetURL(apiclientgen.NewOptURI(*u))
	}
	source.SetLocalDirectory(optionalString(s.LocalDirectory))
	if s.NoLocalRepository {
		source.SetNoLocalRepository(apiclientgen.NewOptBool(true))
	}
	if s.NoLocalCommits {
		source.SetNoLocalCommits(apiclientgen.NewOptBool(true))
	}
	if s.NoLocalGitDirectory {
		source.SetNoLocalGitDirectory(apiclientgen.NewOptBool(true))
	}
	source.SetUpstreamUrl(optionalString(s.UpstreamURL))
	if ssh := s.SSH; ssh != nil {
		meta := apimodel.GitSourceSSH{Alias: ssh.Alias, Hostname: optionalString(ssh.Hostname), User: optionalString(ssh.User), KnownHosts: ssh.KnownHosts}
		if ssh.Port != 0 {
			meta.Port = apiclientgen.NewOptInt(ssh.Port)
		}
		source.SetSSH(apiclientgen.NewOptGitSourceSSH(meta))
	}
	source.SetDefaultBranch(optionalString(s.DefaultBranch))
	checkout := apimodel.GitSourceCheckout{}
	checkout.SetCommit(optionalString(s.Checkout.Commit))
	checkout.SetRefName(optionalString(s.Checkout.RefName))
	checkout.SetRefType(optionalString(s.Checkout.RefType))
	source.SetCheckout(apiclientgen.NewOptGitSourceCheckout(checkout))
	workspace := apimodel.GitSourceWorkspace{}
	switch s.Workspace.Mode {
	case runWorkspaceModeDirty:
		workspace.SetMode(apiclientgen.NewOptGitSourceWorkspaceMode(apiclientgen.GitSourceWorkspaceModeDirty))
	default:
		workspace.SetMode(apiclientgen.NewOptGitSourceWorkspaceMode(apiclientgen.GitSourceWorkspaceModeClean))
	}
	workspace.SetSnapshotRef(optionalString(s.Workspace.SnapshotRef))
	workspace.SetBaseCommit(optionalString(s.Workspace.BaseCommit))
	source.SetWorkspace(apiclientgen.NewOptGitSourceWorkspace(workspace))
	destination := apimodel.GitSourceDestination{}
	destination.SetDirectory(optionalString(s.Destination.Directory))
	destination.SetWorkingDirectory(optionalString(s.Destination.WorkingDirectory))
	source.SetDestination(apiclientgen.NewOptGitSourceDestination(destination))
	return source, nil
}

func resolveLocalRunSource(ctx context.Context, source, ref string, explicitRef bool, opts runSourceOptions) (resolvedRunSource, error) {
	absSource, err := filepath.Abs(source)
	if err != nil {
		return resolvedRunSource{}, fmt.Errorf("resolve source directory: %w", err)
	}
	info, err := os.Stat(absSource)
	if err != nil {
		return resolvedRunSource{}, fmt.Errorf("stat source directory %s: %w", absSource, err)
	}
	if !info.IsDir() {
		return resolvedRunSource{}, fmt.Errorf("source %s is not a directory", absSource)
	}
	repoRoot, err := gitutil.Root(ctx, absSource)
	if errors.Is(err, gitutil.ErrNotARepository) {
		return resolveDirectoryRunSource(ctx, absSource, ref, explicitRef, opts)
	}
	if err != nil {
		return resolvedRunSource{}, err
	}
	if err := refuseShallowRepository(ctx, repoRoot); err != nil {
		return resolvedRunSource{}, err
	}
	noGitDirectory, err := noLocalGitDirectory(repoRoot)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if gitunborn.HeadIsUnborn(ctx, repoRoot) {
		resolved, err := resolveUnbornRunSource(ctx, repoRoot, absSource, ref, explicitRef, opts)
		if err != nil {
			return resolvedRunSource{}, err
		}
		resolved.NoLocalGitDirectory = noGitDirectory
		resolved.UpstreamURL, resolved.DefaultBranch = localUpstream(ctx, repoRoot, resolved.Checkout)
		return resolved, nil
	}
	destination := localRunDestination(opts.Platform, repoRoot, absSource)
	resolved := resolvedRunSource{
		Kind:                runSourceKindGit,
		LocalDirectory:      repoRoot,
		RepoRoot:            repoRoot,
		NoLocalGitDirectory: noGitDirectory,
		Workspace: resolvedRunSourceWorkspace{
			Mode: runWorkspaceModeClean,
		},
		Destination: destination,
	}
	if explicitRef {
		// A snapshot is only ever built on top of HEAD, so an explicit ref and
		// uncommitted work are mutually exclusive rather than silently ignored.
		if opts.IncludeDirty == IncludeDirtyAlways {
			return resolvedRunSource{}, fmt.Errorf("--include-dirty=true cannot be combined with an explicit ref (%s@%s): uncommitted changes only apply on top of the checked-out commit", source, ref)
		}
		commit, err := gitutil.ResolveCommit(ctx, repoRoot, ref)
		if err != nil {
			return resolvedRunSource{}, err
		}
		resolved.Checkout = localRunCheckout(ctx, repoRoot, ref, commit)
		resolved.UpstreamURL, resolved.DefaultBranch = localUpstream(ctx, repoRoot, resolved.Checkout)
		return resolved, warnSubmodules(ctx, repoRoot, commit, false, opts)
	}
	baseCommit, err := gitutil.ResolveCommit(ctx, repoRoot, "HEAD")
	if err != nil {
		return resolvedRunSource{}, err
	}
	resolved.Checkout = localRunCheckout(ctx, repoRoot, "", baseCommit)
	resolved.UpstreamURL, resolved.DefaultBranch = localUpstream(ctx, repoRoot, resolved.Checkout)
	if opts.IncludeDirty == IncludeDirtyNever {
		if err := warnLeftOut(ctx, repoRoot, opts); err != nil {
			return resolvedRunSource{}, err
		}
		return resolved, warnSubmodules(ctx, repoRoot, baseCommit, false, opts)
	}
	workspaceTree, err := captureWorkspaceTree(ctx, repoRoot, repoRoot, baseCommit)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if !workspaceTree.Dirty {
		return resolved, warnSubmodules(ctx, repoRoot, baseCommit, true, opts)
	}
	workspace, err := snapshotWorkspace(ctx, repoRoot, workspaceTree)
	if err != nil {
		return resolvedRunSource{}, err
	}
	resolved.Workspace = workspace
	return resolved, warnSubmodules(ctx, repoRoot, workspace.SnapshotRef, true, opts)
}

// refuseShallowRepository refuses a shallow checkout as a source, saying what
// to do about it (ADR 26-10-10-545 §3).
//
// A source is delivered into a cache that every sandbox of its remote shares,
// and a shallow push would have to cut that cache's history short for all of
// them: a repository's shallow file is the repository's. Deepening someone's
// checkout is not this command's to do, so it says how.
func refuseShallowRepository(ctx context.Context, repoRoot string) error {
	out, err := gitutil.Output(ctx, repoRoot, nil, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || strings.TrimSpace(out) != "true" {
		// A git too old to answer has no way to say, and the pool refuses a
		// shallow push itself.
		return nil //nolint:nilerr // not knowing is not a refusal
	}
	return fmt.Errorf("%s is a shallow clone, and a discobox's source is delivered with its whole history; run `git fetch --unshallow` in it, then try again", repoRoot)
}

// noLocalGitDirectory reports whether repoRoot's .git is anything other than
// the repository's Git directory itself: a file naming one elsewhere, as a
// linked worktree and a submodule checkout have, a symlink, or nothing at all
// when git found the repository some other way.
//
// A clone-delivered source's origin is bound into the sandbox at exactly
// repoRoot/.git, and never at repoRoot, whose ignored files are the ones a
// developer keeps out of git on purpose (ADR 0093). Following the pointer is not
// the answer: for a worktree it is the main checkout's Git directory, a
// repository the source never named. So this is reported, and the server
// delivers the source by push.
func noLocalGitDirectory(repoRoot string) (bool, error) {
	info, err := os.Lstat(filepath.Join(repoRoot, ".git"))
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", filepath.Join(repoRoot, ".git"), err)
	}
	return !info.IsDir(), nil
}

// snapshotWorkspace records a dirty working tree as a commit on top of the
// commit it differs from, under a ref of our own so no branch is disturbed. The
// sandbox reads the difference between the two back out as uncommitted changes.
func snapshotWorkspace(ctx context.Context, repoRoot string, tree gitutil.WorkspaceTree) (resolvedRunSourceWorkspace, error) {
	snapshotID, err := id.New(id.PrefixSnapshot)
	if err != nil {
		return resolvedRunSourceWorkspace{}, err
	}
	snapshotCommit, err := gitutil.CommitTree(ctx, repoRoot, tree.Tree, tree.BaseCommit, runSnapshotCommitMessage)
	if err != nil {
		return resolvedRunSourceWorkspace{}, err
	}
	snapshotRef := runSnapshotRefPrefix + snapshotID
	if err := gitutil.UpdateRef(ctx, repoRoot, snapshotRef, snapshotCommit); err != nil {
		return resolvedRunSourceWorkspace{}, err
	}
	return resolvedRunSourceWorkspace{
		Mode:        runWorkspaceModeDirty,
		SnapshotRef: snapshotRef,
		BaseCommit:  tree.BaseCommit,
	}, nil
}

// resolveUnbornRunSource prepares a source from a repository that has no
// commits.
//
// It is the shape ADR 0045 gives a directory in no repository at all, for the
// same reason: nothing has ever been committed, so the working tree is
// uncommitted work — all of it — on a base of nothing. The base is a root
// commit of the empty tree and the working tree is snapshotted on top of it, so
// the sandbox comes up with the files as the uncommitted changes they are
// rather than as a first commit the user did not write.
//
// Unlike that case there is no repository to build: this directory holds one,
// and it is where the base commit, the snapshot, and their refs are written.
// `refs/heads/<branch>` is never touched, so HEAD stays unborn and the user's
// first commit stays theirs; the objects stay reachable, so a later
// `discobox push` can still deliver this source (ADR 0083 §2).
//
// Nobody is asked, and --include-dirty does not decide it. The question a
// directory in no repository gets exists because it may be a home directory
// somebody ran in by accident, and `git init` here is the user saying it is
// not. The dirty-workspace question has nothing to offer either: its
// alternative is the last commit, and there is none, so leaving the work out
// would cut a discobox from nothing.
func resolveUnbornRunSource(ctx context.Context, repoRoot, absSource, ref string, explicitRef bool, opts runSourceOptions) (resolvedRunSource, error) {
	if explicitRef {
		return resolvedRunSource{}, fmt.Errorf("%s has no commits yet, so it has no ref %q to check out", repoRoot, ref)
	}
	branch, ok := gitutil.CurrentBranch(ctx, repoRoot)
	if !ok {
		return resolvedRunSource{}, fmt.Errorf("repository %s has no commits and no branch checked out", repoRoot)
	}
	emptyTree, err := gitutil.EmptyTree(ctx, repoRoot)
	if err != nil {
		return resolvedRunSource{}, err
	}
	baseCommit, err := gitutil.CommitTree(ctx, repoRoot, emptyTree, "", runEmptyBaseMessage)
	if err != nil {
		return resolvedRunSource{}, err
	}
	// The base commit is what the sandbox checks out and what the snapshot is
	// measured against on both ends, so it has to be a ref in this repository
	// rather than a loose object in it: nothing else here points at it, and a
	// delivery that happens later would be racing git's own pruning.
	baseID, err := id.New(id.PrefixSnapshot)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if err := gitutil.UpdateRef(ctx, repoRoot, runSnapshotRefPrefix+baseID, baseCommit); err != nil {
		return resolvedRunSource{}, err
	}
	resolved := resolvedRunSource{
		Kind:           runSourceKindGit,
		LocalDirectory: repoRoot,
		RepoRoot:       repoRoot,
		NoLocalCommits: true,
		Checkout: resolvedRunSourceCheckout{
			Commit:  baseCommit,
			RefName: branch,
			RefType: runSourceRefTypeBranch,
		},
		Workspace:   resolvedRunSourceWorkspace{Mode: runWorkspaceModeClean},
		Destination: localRunDestination(opts.Platform, repoRoot, absSource),
	}
	tree, err := captureWorkspaceTree(ctx, repoRoot, repoRoot, baseCommit)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if !tree.Dirty {
		return resolved, nil
	}
	workspace, err := snapshotWorkspace(ctx, repoRoot, tree)
	if err != nil {
		return resolvedRunSource{}, err
	}
	resolved.Workspace = workspace
	return resolved, nil
}

// resolveDirectoryRunSource prepares a source from a directory that is in no
// Git repository.
//
// The directory's content is the uncommitted work of a repository that does not
// exist yet, so this builds that repository outside the directory, commits an
// empty root commit as the base, and snapshots the whole directory on top of it
// as a dirty workspace. The sandbox comes up with the directory's files as
// uncommitted changes, which is what they are, and the user's directory is left
// untouched — no .git appears in it, and the repository is deleted once the
// source has been delivered.
//
// The user is asked first, because the answer is not obvious the way it is for
// a repository: a directory in no repository is as likely to be a home
// directory somebody ran `discobox run` in as it is to be a project, and the
// whole of it is what would be carried.
//
// Declining is not a cancel: it resolves to no source at all, the request
// --no-source builds outright (ADR 0077 §1). It is not a repository of nothing
// at the directory's path either — that put an empty checkout over whatever
// lives at that path in the sandbox, which is $HOME in the case the question
// exists to catch. Nothing is built over the directory to reach that answer,
// so declining costs nothing at all.
func resolveDirectoryRunSource(ctx context.Context, dir, ref string, explicitRef bool, opts runSourceOptions) (resolvedRunSource, error) {
	if explicitRef {
		return resolvedRunSource{}, fmt.Errorf("%s is not a Git repository, so it has no ref %q to check out", dir, ref)
	}
	copyContent, err := copyDirectoryContent(ctx, dir, opts)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if !copyContent {
		return resolvedRunSource{}, nil
	}
	repoRoot, cleanup, err := gitutil.InitOverWorkTree(ctx, dir)
	if err != nil {
		return resolvedRunSource{}, err
	}
	resolved, err := directoryRunSource(ctx, dir, repoRoot, opts.Platform)
	if err != nil {
		cleanup()
		return resolvedRunSource{}, err
	}
	resolved.cleanup = cleanup
	return resolved, nil
}

// copyDirectoryContent decides whether the content of a directory in no Git
// repository is carried into the sandbox.
//
// It is not --include-dirty's to decide. That flag is about work on top of a
// commit, and here there is no commit to start from instead: the choice is the
// directory's content or no source at all, and the content is what running
// against a directory asks for. CopyDirectory answers it ahead of time;
// otherwise it is the frontend's question, with copying as the answer it leads
// with, asked against a measurement of the directory that is still running
// while it is on screen — the size is the reason to ask. It is asked before the
// repository is built over the directory: indexing a home directory takes long
// enough that doing it first would answer the question by making it too late.
//
// With nobody to ask, the content is copied. An empty directory is not worth
// asking about either, and answers yes: there is nothing in it to carry, and
// the sandbox that results is a workspace at that directory's own path — which
// is what standing in an empty directory and running asks for (ADR 0077 §3).
func copyDirectoryContent(ctx context.Context, dir string, opts runSourceOptions) (bool, error) {
	if opts.CopyDirectory != nil {
		return *opts.CopyDirectory, nil
	}
	if opts.ConfirmCopy == nil {
		return true, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read source directory %s: %w", dir, err)
	}
	if len(entries) == 0 {
		return true, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return opts.ConfirmCopy(ctx, DirectoryCopy{Dir: dir, Size: MeasureDirectory(ctx, dir)})
}

// warnLeftOut tells opts.Warn about the uncommitted work in repoRoot that
// leaving --include-dirty off is leaving behind.
// Leaving it out is the default, and a person who forgot the flag should hear
// that their edits are not in there before an agent works without them.
func warnLeftOut(ctx context.Context, repoRoot string, opts runSourceOptions) error {
	if opts.Warn == nil {
		return nil
	}
	changes, err := gitutil.StatusChanges(ctx, repoRoot)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}
	noun := "changes"
	if len(changes) == 1 {
		noun = "change"
	}
	opts.Warn(fmt.Sprintf("%s: %d uncommitted %s left out (--include-dirty carries them); the discobox starts from the last commit", repoRoot, len(changes), noun))
	return nil
}

// directoryRunSource fills in the source that repoRoot, a fresh repository over
// dir, describes: the directory's content snapshotted onto an empty base commit,
// and the empty base commit alone when the directory holds nothing.
func directoryRunSource(ctx context.Context, dir, repoRoot string, sandbox platform.Platform) (resolvedRunSource, error) {
	emptyTree, err := gitutil.EmptyTree(ctx, repoRoot)
	if err != nil {
		return resolvedRunSource{}, err
	}
	baseCommit, err := gitutil.CommitTree(ctx, repoRoot, emptyTree, "", runEmptyBaseMessage)
	if err != nil {
		return resolvedRunSource{}, err
	}
	branch, ok := gitutil.CurrentBranch(ctx, repoRoot)
	if !ok {
		return resolvedRunSource{}, fmt.Errorf("new git repository for %s has no branch checked out", dir)
	}
	// The base commit has to be on the branch, not just in the object database:
	// it is what the sandbox checks out, and what the snapshot is measured
	// against on both ends.
	if err := gitutil.UpdateRef(ctx, repoRoot, "refs/heads/"+branch, baseCommit); err != nil {
		return resolvedRunSource{}, err
	}
	resolved := resolvedRunSource{
		Kind:              runSourceKindGit,
		LocalDirectory:    dir,
		RepoRoot:          repoRoot,
		NoLocalRepository: true,
		Checkout: resolvedRunSourceCheckout{
			Commit:  baseCommit,
			RefName: branch,
			RefType: runSourceRefTypeBranch,
		},
		Workspace:   resolvedRunSourceWorkspace{Mode: runWorkspaceModeClean},
		Destination: localRunDestination(sandbox, dir, dir),
	}
	workspaceTree, err := captureWorkspaceTree(ctx, dir, repoRoot, baseCommit)
	if err != nil {
		return resolvedRunSource{}, err
	}
	if !workspaceTree.Dirty {
		// An empty directory. There is nothing to snapshot, and the sandbox
		// starts on the empty base commit — which is the point of running in
		// one.
		return resolved, nil
	}
	workspace, err := snapshotWorkspace(ctx, repoRoot, workspaceTree)
	if err != nil {
		return resolvedRunSource{}, err
	}
	resolved.Workspace = workspace
	return resolved, nil
}

func resolveRemoteRunSource(ctx context.Context, source, ref string, explicitRef bool, opts runSourceOptions) (resolvedRunSource, error) {
	pinned, err := opts.Remote.resolve(ctx, source, ref, explicitRef)
	if err != nil {
		return resolvedRunSource{}, err
	}
	return resolvedRunSource{
		Kind:          runSourceKindGit,
		URL:           source,
		DefaultBranch: pinned.defaultBranch,
		Checkout: resolvedRunSourceCheckout{
			Commit:  pinned.commit,
			RefName: pinned.name,
			RefType: pinned.refType,
		},
		Workspace: resolvedRunSourceWorkspace{
			Mode: runWorkspaceModeClean,
		},
		Destination: remoteRunDestination(opts.Platform, source),
	}, nil
}

func localRunCheckout(ctx context.Context, repoRoot, ref, commit string) resolvedRunSourceCheckout {
	if ref == "" || ref == "HEAD" {
		branch, ok := gitutil.CurrentBranch(ctx, repoRoot)
		if ok && ref == "" {
			return resolvedRunSourceCheckout{Commit: commit, RefName: branch, RefType: runSourceRefTypeBranch}
		}
		return resolvedRunSourceCheckout{Commit: commit, RefType: runSourceRefTypeCommit}
	}
	if gitRefExists(ctx, repoRoot, "refs/heads/"+ref) {
		return resolvedRunSourceCheckout{Commit: commit, RefName: ref, RefType: runSourceRefTypeBranch}
	}
	if gitRefExists(ctx, repoRoot, "refs/tags/"+ref) {
		return resolvedRunSourceCheckout{Commit: commit, RefName: ref, RefType: runSourceRefTypeTag}
	}
	return resolvedRunSourceCheckout{Commit: commit, RefType: runSourceRefTypeCommit}
}

// localUpstream is a local checkout's remote (localRemote): its URL, and the
// branch this checkout last saw the remote's HEAD name, which a clone records
// as <remote>/HEAD. The branch is empty when the checkout has no such
// symbolic ref, or the remote is a URL with no remote-tracking refs.
func localUpstream(ctx context.Context, repoRoot string, checkout resolvedRunSourceCheckout) (remoteURL, defaultBranch string) {
	name, remoteURL := localRemote(ctx, repoRoot, checkout)
	if name == "" {
		return remoteURL, ""
	}
	prefix := "refs/remotes/" + name + "/"
	head, err := gitutil.Output(ctx, repoRoot, nil, nil, "symbolic-ref", "--quiet", prefix+"HEAD")
	if head = strings.TrimSpace(head); err != nil || !strings.HasPrefix(head, prefix) {
		return remoteURL, ""
	}
	return remoteURL, strings.TrimPrefix(head, prefix)
}

// localRemote is a local checkout's remote, by the name this repository
// configures it under and its URL: the remote the checked-out branch tracks,
// else origin, else the repository's only remote.
//
// Tracking is the first answer and not the only one. A branch that tracks
// nothing is how most work starts, and it must not move a checkout out of its
// remote's cache; a branch that tracks a fork is in the fork's. The name is
// empty when the branch tracks a URL written out rather than a configured
// remote, which has no remote-tracking refs to deliver.
//
// Only a remote the sandbox could reach counts: a branch that tracks another
// local branch ("."), or a remote that is a path on this machine, is passed
// over (networkRemoteURL). So is a remote on a pool's origins host — inside a
// discobox that is the checkout's route to its own pool, another sandbox's
// plumbing, and no repository's remote.
//
// A URL already written in full is sent as it is, not as this machine's
// url.*.insteadOf rewrites it: those are this machine's way of reaching it
// (https rewritten to ssh for a key the sandbox does not hold), and the sandbox
// has its own Git config. Anything else — an alias such as gh:org/repo, or an
// scp-style address — is only a URL after the rewrite, so it is sent as Git
// resolves it here. Either way it is the remote's first URL, the one Git
// fetches from. Credentials written into the URL are dropped
// (networkRemoteURL): the URL is stored on the sandbox and the sandbox's own
// credentials are what reach the remote.
func localRemote(ctx context.Context, repoRoot string, checkout resolvedRunSourceCheckout) (name, remoteURL string) {
	configured := map[string]struct{}{}
	if out, err := gitutil.Output(ctx, repoRoot, nil, nil, "remote"); err == nil {
		for _, remote := range strings.Fields(out) {
			configured[remote] = struct{}{}
		}
	}
	var candidates []string
	if checkout.RefType == runSourceRefTypeBranch && checkout.RefName != "" {
		if tracked, err := gitutil.Output(ctx, repoRoot, nil, nil, "config", "--get", "branch."+checkout.RefName+".remote"); err == nil {
			if tracked = strings.TrimSpace(tracked); tracked != "" && tracked != "." {
				candidates = append(candidates, tracked)
			}
		}
	}
	if _, ok := configured["origin"]; ok {
		candidates = append(candidates, "origin")
	}
	if len(configured) == 1 {
		for remote := range configured {
			candidates = append(candidates, remote)
		}
	}
	for _, candidate := range candidates {
		value := remoteFetchURL(ctx, repoRoot, candidate)
		if value == "" || sourcecache.OnPoolOriginsHost(value) {
			continue
		}
		if _, ok := configured[candidate]; !ok {
			candidate = ""
		}
		return candidate, value
	}
	return "", ""
}

// remoteFetchURL is the network URL remote is fetched from, or empty when it
// has none; see localRemote for which spelling of it is taken.
func remoteFetchURL(ctx context.Context, repoRoot, remote string) string {
	// The name may be a URL rather than a configured remote; ls-remote
	// --get-url resolves either, and is the first URL rewritten.
	resolved, err := gitutil.Output(ctx, repoRoot, nil, nil, "ls-remote", "--get-url", remote)
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(resolved)
	if configured, err := gitutil.Output(ctx, repoRoot, nil, nil, "config", "--get-all", "remote."+remote+".url"); err == nil {
		first, _, _ := strings.Cut(strings.TrimSpace(configured), "\n")
		if first = strings.TrimSpace(first); strings.Contains(first, "://") {
			value = first
		}
	}
	return networkRemoteURL(value)
}

// networkRemoteURL returns value when it is a Git URL reached over the network,
// with any password or token removed, and empty otherwise. Both forms Git
// accepts count: a URL with a scheme and a host, and the scp-like
// [user@]host:path, which is told from a local path the way Git tells them —
// no slash before the colon. A drive letter (C:\src) is a path.
func networkRemoteURL(value string) string {
	if value == "" {
		return ""
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || u.Scheme == "file" {
			return ""
		}
		switch {
		case u.User == nil:
		case u.Scheme == "http" || u.Scheme == "https":
			// A token is as often the username as the password here.
			u.User = nil
		default:
			u.User = url.User(u.User.Username())
		}
		return u.String()
	}
	host, _, ok := strings.Cut(value, ":")
	if !ok || host == "" || strings.ContainsAny(host, `/\`) || len(host) == 1 {
		return ""
	}
	return value
}

// resolveRemoteGitRef pins ref of the remote source to a commit, with one
// ls-remote run with env added to git's environment. ref is the remote's
// default branch (defaultRemoteBranch) when the source named none. The same
// run asks for the remote's HEAD, which names its default branch whatever ref
// is pinned: the sandbox's origin/HEAD names it, as a clone's would.
//
// runGit, when not nil, runs it with the terminal handed to git, which asks on
// /dev/tty; its output and messages are still captured here.
func resolveRemoteGitRef(ctx context.Context, source, ref string, explicitRef bool, env map[string]string, runGit func(context.Context, *exec.Cmd) error) (remoteRef, error) {
	refs := []string{ref}
	if explicitRef {
		refs = append(refs, "refs/heads/"+ref, "refs/tags/"+ref)
	}
	if ref != defaultRemoteBranch {
		refs = append(refs, defaultRemoteBranch)
	}
	args := append([]string{"ls-remote", "--symref", "--", source}, refs...)
	var out string
	var err error
	if runGit == nil {
		out, err = sandboxgit.Output(ctx, "", nil, env, args...)
	} else {
		cmd := sandboxgit.Command(ctx, "", env, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err = runGit(ctx, cmd); err != nil {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		out = stdout.String()
	}
	if err != nil {
		return remoteRef{}, fmt.Errorf("resolve remote git ref %q: %w", ref, err)
	}
	commit, symbolicRef, defaultBranch, err := parseRemoteRefOutput(out, ref)
	if err != nil {
		return remoteRef{}, err
	}
	pinned := remoteRef{commit: commit, refType: runSourceRefTypeCommit, defaultBranch: defaultBranch}
	switch {
	case symbolicRef != "":
		pinned.name, pinned.refType = strings.TrimPrefix(symbolicRef, "refs/heads/"), runSourceRefTypeBranch
	case !explicitRef:
	case remoteOutputHasRef(out, "refs/heads/"+ref):
		pinned.name, pinned.refType = ref, runSourceRefTypeBranch
	case remoteOutputHasRef(out, "refs/tags/"+ref):
		pinned.name, pinned.refType = ref, runSourceRefTypeTag
	}
	return pinned, nil
}

// parseRemoteRefOutput reads `ls-remote --symref` output for ref: the commit
// it names, the ref it points at when it is symbolic, and the branch the
// remote's HEAD names, if the output says. Only a line ls-remote would have
// matched to ref answers for it: the remote's HEAD, asked for alongside a ref
// named explicitly, matches its own pattern and is no answer for that ref.
func parseRemoteRefOutput(out, ref string) (commit, symbolicRef, defaultBranch string, err error) {
	matches := func(name string) bool { return name == ref || strings.HasSuffix(name, "/"+ref) }
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		switch {
		case len(fields) == 3 && fields[0] == "ref:":
			target, name := fields[1], fields[2]
			if name == defaultRemoteBranch {
				if branch, ok := strings.CutPrefix(target, "refs/heads/"); ok {
					defaultBranch = branch
				}
			}
			if symbolicRef == "" && matches(name) {
				symbolicRef = target
			}
		case len(fields) == 2:
			if commit == "" && len(fields[0]) == 40 && matches(fields[1]) {
				commit = fields[0]
			}
		}
	}
	if commit == "" {
		return "", "", "", fmt.Errorf("remote ref %q did not resolve to a commit", ref)
	}
	return commit, symbolicRef, defaultBranch, nil
}

func remoteOutputHasRef(out, ref string) bool {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[1] == ref {
			return true
		}
	}
	return false
}

func gitRefExists(ctx context.Context, repoRoot, ref string) bool {
	_, err := gitutil.Output(ctx, repoRoot, nil, nil, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

// SourceGitHubRepository is the GitHub repository a discobox cut from
// sourceArg now would belong to, as sourceref.GitHubURL spells it: the URL a
// remote source names, or the remote a local one's checkout would record as
// its upstream (localRemote). Empty when that is not on GitHub, and for a
// source that cannot be resolved — it answers what something is, and a
// source nothing can be cut from is refused where it is cut.
func SourceGitHubRepository(ctx context.Context, sourceArg string) string {
	source, err := ParseSource(sourceArg)
	if err != nil {
		return ""
	}
	if source.Kind == sourceref.Git {
		return sourceref.GitHubURL(source.Location)
	}
	root, err := origin.ProjectPath(ctx, SourceDirectory(source))
	if err != nil {
		return ""
	}
	_, remoteURL := localRemote(ctx, root, localRunCheckout(ctx, root, source.Ref, ""))
	return sourceref.GitHubURL(remoteURL)
}

// resolvedReference is one extra source brought into the sandbox alongside the
// primary one, and the key the create request files it under.
type resolvedReference struct {
	// Key is the SourceCodeReferences key, which is the directory the sandbox
	// places the source in.
	Key      string
	Resolved resolvedRunSource
	// APISource is the request shape of Resolved, built once the reference is
	// known to be one the request keeps.
	APISource *apimodel.GitSource
}

// referencePlacement decides what an extra source is called and, when it has no
// host path of its own, where it goes.
//
// `--include` leaves both to the source: `-i ../foo` is the source foo, and a
// remote one lands under /workspace. A declared source (.discobox/settings.json)
// sets both, because its whole point is that the sandbox looks the same however
// the source was obtained: it takes the name the repository declared, and a
// remote fallback is placed at the sibling path the local checkout would have
// occupied, so `../foo` from the primary source resolves inside the sandbox
// whether or not the caller had foo checked out.
type referencePlacement struct {
	// Name is the source's name; empty takes it from the source itself.
	Name string
	// Root is where a source with no host path of its own is placed; empty
	// means /workspace.
	Root string
}

// resolveRunSourceReference resolves an extra source brought in alongside the
// primary one.
//
// It is the same resolution the primary source gets — a local repository, a
// directory in no repository, or a remote URL, each asked about its own
// uncommitted work — and differs only in where the result lands and what it is
// called. A local source keeps its own absolute host path inside the sandbox
// exactly as the primary source does, wherever that path is one a sandbox may
// hold, so a path means the same thing on both sides of the sandbox boundary.
//
// used carries the names already taken by earlier references so two of them
// cannot both claim one; a collision with the primary source's own slug is the
// server's to resolve, and the client reads the resolved slug back off the
// created sandbox rather than assuming it.
func resolveRunSourceReference(ctx context.Context, arg string, placement referencePlacement, opts runSourceOptions, used map[string]struct{}) (resolvedReference, error) {
	// //PATH says where the harness starts, which only the primary source
	// does (ADR 26-10-15-664 §2).
	if source, err := sourceref.Parse(arg); err == nil && source.Path != "" {
		return resolvedReference{}, fmt.Errorf("source %s: //%s says where the harness starts, which only the primary source does", arg, source.Path)
	}
	resolved, err := resolveRunSource(ctx, arg, opts)
	if err != nil {
		return resolvedReference{}, err
	}
	if !resolved.resolved() {
		// A directory in no repository whose copy was declined. The primary
		// source's answer to that is a sandbox with no source; a reference's is
		// this source being left out of it (ADR 0077 §4).
		return resolvedReference{}, nil
	}
	directory, name := referenceDestination(opts.Platform, resolved, placement)
	if directory == "" {
		resolved.close()
		return resolvedReference{}, fmt.Errorf("cannot tell where to put source %s in the discobox", arg)
	}
	slug := uniqueSlug(slugifySource(name), used)
	resolved.Slug = slug
	// Only the primary source decides where the harness starts, so a reference
	// carries a directory and nothing else.
	resolved.Destination = resolvedRunSourceDestination{Directory: directory}
	return resolvedReference{Key: directory, Resolved: resolved}, nil
}

// referenceDestination is the sandbox directory an extra source is placed in,
// and the name it takes from.
//
// A source that keeps its own host path is placed at it. One that does not — a
// remote, or a local repository from a root a sandbox may not hold (ADR 26-09-09-044 on
// source host paths) — is placed by name under the reference root, which is
// also what keeps two such sources from both landing on the primary's default
// directory.
func referenceDestination(sandbox platform.Platform, resolved resolvedRunSource, placement referencePlacement) (directory, name string) {
	paths := sandboxpath.For(sandbox)
	if resolved.URL == "" {
		if _, mirrored := sandboxSourceRoot(sandbox, resolved.LocalDirectory); mirrored {
			// The local destination is the repository root, not the directory
			// that was named: running against a subdirectory brings in the
			// repository that holds it, and the source is named after what it
			// actually is unless the caller named it.
			directory = filepath.ToSlash(resolved.Destination.Directory)
			name = placement.Name
			if name == "" {
				name = path.Base(directory)
			}
			return directory, name
		}
	}
	name = placement.Name
	if name == "" {
		if resolved.URL != "" {
			name = sourceref.Ref{Kind: sourceref.Git, Location: resolved.URL}.Name()
		} else {
			// Named after the directory it came from, which is the name it
			// would have kept had its path been one a sandbox may hold.
			name = path.Base(filepath.ToSlash(resolved.LocalDirectory))
		}
	}
	root := placement.Root
	if _, home := sandboxpath.HomeRelative(root); home {
		// Below home (a skills source's root) the path is the sandbox's to
		// expand, and spelled with slashes until it does.
		return path.Join(root, slugifySource(name)), name
	}
	if root == "" {
		// The working root holds an extra source with no host path of its own
		// to keep: every remote one, and every local one whose path a sandbox
		// may not hold (sandboxSourceRoot).
		root = paths.WorkingRoot()
	}
	return paths.Join(root, slugifySource(name)), name
}

// uniqueSlug settles a slug this client can guarantee: the name itself when it
// is free, and a numbered variant when an earlier source already took it. The
// number has to fit inside the API's slug limit, so a name long enough to fill
// it gives up its tail rather than the suffix.
func uniqueSlug(base string, used map[string]struct{}) string {
	if base == "" {
		base = "source"
	}
	slug := base
	for i := 2; ; i++ {
		if _, taken := used[slug]; !taken {
			used[slug] = struct{}{}
			return slug
		}
		suffix := fmt.Sprintf("-%d", i)
		slug = strings.TrimRight(truncateSlug(base, maxRunSourceSlugLen-len(suffix)), "-") + suffix
	}
}

func truncateSlug(value string, maxLen int) string {
	if len(value) <= maxLen {
		return value
	}
	return value[:maxLen]
}

// slugifySource reduces a directory or repository name to the slug shape the
// API accepts: lowercase alphanumerics and dashes, no leading or trailing dash.
func slugifySource(value string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case b.Len() > 0 && !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxRunSourceSlugLen {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func defaultRunDestination(sandbox platform.Platform) resolvedRunSourceDestination {
	dir := defaultRunSourceDir(sandbox)
	return resolvedRunSourceDestination{Directory: dir, WorkingDirectory: dir}
}

// remoteRunDestination is where a remote primary source is cloned: by its
// repository's name under the sandbox's working root, so
// github.com/discobox-ai/discobox lands at /workspace/discobox. It is the
// directory the same repository would take as an --include
// (referenceDestination), which is what lets yieldPrimaryDirectory see the two
// meet. A name that slugs to nothing takes the default directory instead; so
// does one another source of the same create claims.
func remoteRunDestination(sandbox platform.Platform, url string) resolvedRunSourceDestination {
	dir, name := referenceDestination(sandbox, resolvedRunSource{URL: url}, referencePlacement{})
	if slug := slugifySource(name); slug == "" {
		return defaultRunDestination(sandbox)
	}
	return resolvedRunSourceDestination{Directory: dir, WorkingDirectory: dir}
}

// placedByName reports whether the primary source sits where it does only by
// its repository's name, and so gives that directory up to another source
// that claims it: a remote one not already at the default directory.
func (s resolvedRunSource) placedByName(sandbox platform.Platform) bool {
	return s.URL != "" && s.Destination.Directory != defaultRunSourceDir(sandbox)
}

// heldAgainst is the directory the primary source holds against a reference:
// its own, unless it is placed by name and the reference is not the primary
// itself, which it gives that directory up to. Only a declared source can be
// the primary itself — a repository's settings may declare every repository
// of a set, its own included — so the caller says (itself). An --include is
// always a source the caller asked for in its own right, even of the same
// repository at another ref.
func (s resolvedRunSource) heldAgainst(sandbox platform.Platform, itself bool) string {
	if s.placedByName(sandbox) && !itself {
		return ""
	}
	return s.Destination.Directory
}

// yieldPrimaryDirectory moves a primary source placed by name to the default
// directory when a reference other than the primary itself (heldAgainst)
// landed on that name, keeping the subdirectory the harness starts in. The reference wins because
// its directory is the one it is known by: a declared source is found at it,
// and an --include named it.
func yieldPrimaryDirectory(primary *resolvedRunSource, references apiclientgen.SandboxCreateConfigSourceCodeReferences, sandbox platform.Platform) error {
	if !primary.placedByName(sandbox) {
		return nil
	}
	dir := primary.Destination.Directory
	if _, claimed := references[dir]; !claimed {
		return nil
	}
	fallback := defaultRunSourceDir(sandbox)
	if _, claimed := references[fallback]; claimed {
		return fmt.Errorf("source %s lands at %s, and other sources already are at both %s and %s", primary.URL, dir, dir, fallback)
	}
	primary.Destination = resolvedRunSourceDestination{
		Directory:        fallback,
		WorkingDirectory: fallback + strings.TrimPrefix(primary.Destination.WorkingDirectory, dir),
	}
	return nil
}

// defaultRunSourceDir is where a local source with no host path of its own to
// keep goes, and a remote one that cannot be placed by its name
// (remoteRunDestination, yieldPrimaryDirectory): a subdirectory of the
// sandbox's working root. Derived from the sandbox platform's working root rather than spelled
// out, because a destination this names is explicit in the create request and
// so overrides pool-agent's own default: a CLI that spelled the root itself
// would keep checking out under the old one while the sandbox worked in the
// new.
func defaultRunSourceDir(sandbox platform.Platform) string {
	paths := sandboxpath.For(sandbox)
	return paths.Join(paths.WorkingRoot(), defaultRunSourceName)
}

// localRunDestination is where a local source lands inside the sandbox: the
// repository root at the path it keeps there, with the requested source
// directory as the working directory, so running against a subdirectory of a
// repo starts the harness in that subdirectory. The inside-repo guard covers
// cases where the source path does not sit under the resolved root lexically
// (e.g. symlinked paths).
//
// A repository whose host path is not one a sandbox may hold is placed at the
// default location instead (ADR 26-09-09-044 §2 on source host paths). That is a placement, not a refusal: the host directory is
// the caller's, the mount point inside the sandbox is ours, and only the second
// one can collide with the sandbox's own operating system.
func localRunDestination(sandbox platform.Platform, repoRoot, sourceDir string) resolvedRunSourceDestination {
	workingDirectory := repoRoot
	if dir := filepath.Clean(sourceDir); pathInsideDirectory(repoRoot, dir) {
		workingDirectory = dir
	}
	root, ok := sandboxSourceRoot(sandbox, repoRoot)
	if !ok {
		root = defaultRunSourceDir(sandbox)
	}
	return placeRunSource(sandboxpath.For(sandbox), repoRoot, workingDirectory, root)
}

// placeRunSource puts a repository at root inside the sandbox, carrying the
// working directory's position *within* the repository over to it rather than
// its spelling on this machine. A root that is the repository's own mirrored
// path reproduces both paths exactly; any other root keeps the subdirectory the
// caller asked for.
func placeRunSource(paths sandboxpath.Paths, repoRoot, workingDirectory, root string) resolvedRunSourceDestination {
	destination := resolvedRunSourceDestination{Directory: root, WorkingDirectory: root}
	rel, err := filepath.Rel(repoRoot, workingDirectory)
	if err != nil || rel == "." {
		return destination
	}
	destination.WorkingDirectory = paths.Join(root, filepath.ToSlash(rel))
	return destination
}

// mirrorableSourceRoots are the directories a source may occupy inside a
// sandbox under its own host path (ADR 26-09-09-044 §1 on source host paths): where
// user data lives on every platform Discobox runs on, and none of them
// systemd's inside the sandbox.
//
// It is not a claim that every path under them is free in there. /home is the
// one that is not: the sandbox user's home defaults to /home/<name>
// (sandbox-agent/boot/user.go) and a harness's volumes are mounted under it, so
// a repository whose root is exactly that path — /home/node against an image
// whose user is node — is mirrored over them. The client cannot see which user
// an image resolves to, so it cannot tell that path from a safe one. It is a
// known collision this rule does not close, recorded in ADR 26-09-09-044 §1 on source
// host paths; closing it needs the side that knows the resolved user, which is
// the server.
//
// It is an allow-list rather than a list of directories to keep out of, because
// the two fail in opposite directions. A source placed somewhere unexpected is
// a source at /workspace/source, which works; a source mounted onto a directory
// the sandbox's own systemd manages is a discobox that comes up healthy with an
// empty mount point where its code should be — /tmp is mounted over during boot
// and aged at 10 days — and says so only as a chdir failure hours later.
var mirrorableSourceRoots = []string{
	"/home",
	"/Users",
	"/mnt",
	"/workspace",
	"/Volumes",
	"/media",
	// Where code is kept on a server. None of them is systemd's: /srv is
	// created by tmpfiles with no age, so nothing cleans it; /data is not in
	// the image at all; /opt holds only what an image installs there, which is
	// sandboxOwnedPaths below.
	"/srv",
	"/opt",
	"/data",
	// The real path of a home on an ostree system — Silverblue, Kinoite,
	// Bluefin, CoreOS — where /home is a symlink to /var/home. It is what
	// arrives here, because the root comes from `git rev-parse --show-toplevel`
	// and git resolves through getcwd(). Without it every source on those
	// machines is clamped. /var itself is emphatically not on this list; this
	// is one directory under it that the sandbox image does not have.
	"/var/home",
}

// sandboxOwnedPaths are paths inside a mirrorable root that the sandbox image
// itself occupies, so a source cannot have them: mounting over one replaces
// something the discobox needs to run rather than something systemd would put
// back.
//
// It is a short list of what *we* install, not an attempt to guess at the
// system, and not the same thing as the /home collision above: this is a path
// the client can name, so it is refused by name. /opt/discobox holds the runc a
// nested Docker build runs through, so a checkout of this project deployed at
// that path would otherwise shadow it.
var sandboxOwnedPaths = []string{"/opt/discobox"}

// sandboxSourceRoot is the path a host directory keeps inside a sandbox, and
// whether it keeps one at all.
//
// The two platforms ask the same question and answer it differently: a Windows
// path is mirrored under the /mnt name WSL already gives it, and a POSIX path
// is mirrored as itself when it comes from a root a sandbox may hold. Either
// way, "no" means the source is placed where one with no host path is placed
// rather than refused (ADR 26-09-09-044 §2 on source host paths).
//
// Only a Linux sandbox keeps a host path. The mirror is a Linux container's:
// the roots above are judged against what its image and its systemd own, and
// WSL's /mnt is a Linux name. A sandbox of another platform is a VM that shares
// no filesystem with the host (ADR 0126), with its own account's directories
// where these roots would be, so every source in it is placed by name under its
// working root.
func sandboxSourceRoot(sandbox platform.Platform, hostPath string) (string, bool) {
	if sandbox.OS != "linux" {
		return "", false
	}
	if runtime.GOOS == "windows" {
		return wslPath(hostPath)
	}
	dir := path.Clean(filepath.ToSlash(hostPath))
	if !path.IsAbs(dir) {
		return "", false
	}
	for _, owned := range sandboxOwnedPaths {
		if dir == owned || strings.HasPrefix(dir, owned+"/") {
			return "", false
		}
	}
	for _, root := range mirrorableSourceRoots {
		// A child of the root, never the root itself: a source at /home is not
		// a checkout, and mounting over the whole of one of these is the case
		// this rule exists to prevent.
		if strings.HasPrefix(dir, root+"/") {
			return dir, true
		}
	}
	return "", false
}

// wslPath is the /mnt path WSL exposes a Windows drive path under, and reports
// whether the path has one at all. It parses the path itself rather than asking
// the filepath package, so it answers the same on every host.
//
// A Windows path cannot be mirrored verbatim — the sandbox runs Linux, and the
// daemon rejects "E:\src\project" outright as not absolute — but it does have a
// POSIX name, the one WSL already mounts it under, so the mapping stays
// one-to-one and reversible instead of collapsing every source onto one
// container directory. The drive letter is lowercased because that is how WSL
// spells /mnt, and the rest keeps the case it has on the host.
//
// A path with no drive letter — a UNC share, or a path already inside a WSL
// distro — has no /mnt name and no other path a sandbox may hold, which is the
// same answer sandboxSourceRoot gives a POSIX path from an unmirrorable root.
func wslPath(hostPath string) (string, bool) {
	if len(hostPath) < 2 || hostPath[1] != ':' {
		return "", false
	}
	drive := hostPath[0]
	switch {
	case drive >= 'a' && drive <= 'z':
	case drive >= 'A' && drive <= 'Z':
		drive += 'a' - 'A'
	default:
		return "", false
	}
	rest := strings.ReplaceAll(hostPath[2:], `\`, "/")
	return path.Join(wslDriveRoot, string(drive), rest), true
}

func pathInsideDirectory(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}
