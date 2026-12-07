package sourceconverge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// A source's submodules are checked out once, at materialization, from what a
// client delivered beside it (ADR 26-12-01-215 §3): each gitlink with a ref in
// the source's namespace is left as `git submodule update --init` would have
// left it, and every other is left uninitialised and named, with the reason,
// in a report this agent keeps in the source's .git (§4).

// SubmoduleReason is why a submodule was left uninitialised.
type SubmoduleReason string

const (
	// SubmoduleNotCheckedOut is one the client that delivered the source had
	// not checked out, or whose Git directory there lacked the commit.
	SubmoduleNotCheckedOut SubmoduleReason = "not_checked_out"
	// SubmoduleRemoteSource is one of a source that is a remote URL, which
	// nobody delivers submodules with.
	SubmoduleRemoteSource SubmoduleReason = "remote_source"
	// SubmoduleNotDelivered is one no ref arrived for, from a client that
	// delivers no submodules.
	SubmoduleNotDelivered SubmoduleReason = "not_delivered"
	// SubmoduleFailed is one that was delivered and could not be checked out:
	// .gitmodules names no submodule at its path, or one under a name no Git
	// directory may have, or its fetch or checkout failed. Error says which.
	SubmoduleFailed SubmoduleReason = "failed"
)

// UninitializedSubmodule is a gitlink a source's checkout left uninitialised.
type UninitializedSubmodule struct {
	// Path is the submodule's path from the source's root, slash-separated.
	Path   string          `json:"path"`
	Reason SubmoduleReason `json:"reason"`
	Error  string          `json:"error,omitempty"`
}

const (
	// submoduleReportFile, in a source's .git, is what its materialization
	// left uninitialised.
	submoduleReportFile = "discobox-submodules.json"
	// fetchedSubmodulePrefix is where the checkout keeps the submodule refs
	// it fetched from the pool: plumbing, which nothing else reads.
	fetchedSubmodulePrefix = "refs/discobox/submodules/"
	// maxSubmoduleReport bounds what is read back of a report.
	maxSubmoduleReport = 1 << 20
)

// UninitializedSubmodules is what the source at target's materialization left
// uninitialised and still is: a submodule someone has since initialized in
// the box is not the box's lack any more. A source this agent materialized
// with no submodules, or before it checked them out, reports none.
func UninitializedSubmodules(target string) []UninitializedSubmodule {
	data, err := readBounded(filepath.Join(target, ".git", submoduleReportFile), maxSubmoduleReport)
	if err != nil {
		return nil
	}
	var report []UninitializedSubmodule
	if json.Unmarshal(data, &report) != nil {
		return nil
	}
	out := report[:0]
	for _, sub := range report {
		if !validSubmodulePath(sub.Path) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(target, filepath.FromSlash(sub.Path), ".git")); err == nil {
			continue
		}
		out = append(out, sub)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// readBounded reads a regular file of at most limit bytes. The box owns the
// directory and can swap a FIFO or a link in at any moment, so the open
// itself neither waits nor follows (openReport), and what it opened is
// checked.
func readBounded(name string, limit int64) ([]byte, error) {
	file, err := openReport(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("not a report")
	}
	data := make([]byte, info.Size())
	_, err = file.ReadAt(data, 0)
	return data, err
}

// validSubmodulePath reports whether a path read back from a report names a
// place inside the source.
func validSubmodulePath(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

// submoduleCheckout is one pass of checking out a source's submodules.
type submoduleCheckout struct {
	repo *repository
	// gitDir is the source's own Git directory, which the delivered
	// submodule refs are fetched into and every submodule fetched from.
	gitDir string
	// delivered is each submodule ref the pool holds, by name.
	delivered map[string]bool
	// considered says the delivering client read the tree for submodules.
	considered bool
	remoteURL  bool
	report     []UninitializedSubmodule
}

// checkoutSubmodules checks out every delivered submodule of the tree the
// source was materialized at — the snapshot's when the workspace was dirty —
// at every depth, and records the rest. It fails only when the pool cannot be
// read; a submodule that cannot be checked out is recorded as failed, and
// the source materializes without it.
func (r *repository) checkoutSubmodules(ctx context.Context, pool string, spec sandboxconfig.Source) error {
	tree := "HEAD"
	if spec.Workspace != nil {
		tree = strings.TrimSpace(spec.Workspace.SnapshotRef)
	}
	reportPath := filepath.Join(r.dir, ".git", submoduleReportFile)
	links, err := r.gitlinks(ctx, r.dir, tree)
	if err != nil {
		return err
	}
	if len(links) == 0 {
		if err := os.Remove(reportPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	// The materializer put .git directly under r.dir. Use that same path
	// prefix for both sides of the relative paths in each submodule. Git
	// resolves symlinked ancestors (such as /var on macOS), so mixing its
	// absolute Git directory with r.dir can give the wrong number of "..".
	gitDir := filepath.Join(r.dir, ".git")
	pass := &submoduleCheckout{repo: r, gitDir: gitDir, delivered: map[string]bool{}, remoteURL: spec.RemoteURLSource}
	// Only a namespace in the pool's cache is one a client delivers into
	// (ADR 26-10-10-545 §3); any other origin has nothing to ask about.
	if spec.PoolRemote != "" && !spec.RemoteURLSource {
		listed, err := r.output(ctx, r.dir, nil, "ls-remote", pool, sourcecache.SubmoduleRefPrefix+"*", sourcecache.SubmodulesConsideredRef)
		if err != nil {
			return fmt.Errorf("list the submodules delivered with the source: %w", err)
		}
		for _, line := range strings.Split(listed, "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			if fields[1] == sourcecache.SubmodulesConsideredRef {
				pass.considered = true
				continue
			}
			pass.delivered[fields[1]] = true
		}
		if len(pass.delivered) > 0 {
			refspec := "+" + sourcecache.SubmoduleRefPrefix + "*:" + fetchedSubmodulePrefix + "*"
			if err := r.run(ctx, nil, "fetch", "--quiet", "--no-tags", pool, refspec); err != nil {
				return fmt.Errorf("fetch the submodules delivered with the source: %w", err)
			}
		}
	}
	pass.checkout(ctx, r.dir, gitDir, "", links)
	data, err := json.Marshal(pass.report)
	if err != nil {
		return err
	}
	return r.writeMarker(reportPath, string(data))
}

// checkout checks out each of links, gitlinks of the repository whose
// working tree is dir and whose Git directory is gitDir, which sits at prefix
// in the source; and then, in each it checked out, its own.
func (p *submoduleCheckout) checkout(ctx context.Context, dir, gitDir, prefix string, links []gitlink) {
	var names map[string]string
	for _, link := range links {
		full := path.Join(prefix, link.path)
		ref := sourcecache.SubmoduleRef(full)
		if !p.delivered[ref] {
			p.report = append(p.report, UninitializedSubmodule{Path: full, Reason: p.missingReason()})
			continue
		}
		if names == nil {
			names = p.repo.submoduleNames(ctx, dir)
		}
		worktree, subGitDir, err := p.checkoutOne(ctx, dir, gitDir, full, link, names[link.path])
		if err != nil {
			p.report = append(p.report, UninitializedSubmodule{Path: full, Reason: SubmoduleFailed, Error: err.Error()})
			continue
		}
		nested, err := p.repo.gitlinks(ctx, worktree, link.commit)
		if err != nil {
			p.report = append(p.report, UninitializedSubmodule{Path: full, Reason: SubmoduleFailed, Error: err.Error()})
			continue
		}
		p.checkout(ctx, worktree, subGitDir, full, nested)
	}
}

// missingReason is why a gitlink no ref arrived for was not delivered.
func (p *submoduleCheckout) missingReason() SubmoduleReason {
	switch {
	case p.remoteURL:
		return SubmoduleRemoteSource
	case p.considered:
		return SubmoduleNotCheckedOut
	}
	return SubmoduleNotDelivered
}

// checkoutOne leaves the submodule at full, a gitlink of the repository at dir
// whose Git directory is gitDir, as `git submodule update --init` would: its
// URL in that repository's configuration as `git submodule init` writes it,
// its Git directory at modules/<name> there holding the delivered commit,
// its origin at the URL, and its working tree detached at the commit. It
// returns the submodule's working tree and Git directory.
func (p *submoduleCheckout) checkoutOne(ctx context.Context, dir, gitDir, full string, link gitlink, name string) (string, string, error) {
	r := p.repo
	in := func(dir string, args ...string) error {
		_, err := r.rawOutput(ctx, dir, nil, args...)
		return err
	}
	if name == "" {
		return "", "", fmt.Errorf(".gitmodules names no submodule at %s", link.path)
	}
	if !validSubmoduleName(name) {
		return "", "", fmt.Errorf(".gitmodules names the submodule at %s %q, which no Git directory may be called", link.path, name)
	}
	// A relative URL is resolved against origin, the source's own remote, as
	// in a clone of it — not against the remote the checked-out branch
	// tracks, which is the pool's while the remote lacks the branch.
	initArgs := []string{"submodule", "--quiet", "init", "--", link.path}
	if branch, err := r.output(ctx, dir, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && branch != "" {
		initArgs = append([]string{"-c", "branch." + branch + ".remote=" + originRemote}, initArgs...)
	}
	if err := in(dir, initArgs...); err != nil {
		return "", "", err
	}
	url, err := r.configValues(ctx, dir, "submodule."+name+".url")
	if err != nil {
		return "", "", err
	}
	worktree := filepath.Join(r.dir, filepath.FromSlash(full))
	subGitDir := filepath.Join(gitDir, "modules", filepath.FromSlash(name))
	if err := r.ensureSubmoduleDir(full); err != nil {
		return "", "", err
	}
	if _, err := os.Stat(filepath.Join(subGitDir, "HEAD")); err != nil {
		if err := r.run(ctx, nil, "init", "--quiet", "--bare", subGitDir); err != nil {
			return "", "", err
		}
	}
	toWorktree, err := filepath.Rel(subGitDir, worktree)
	if err != nil {
		return "", "", err
	}
	toGitDir, err := filepath.Rel(worktree, subGitDir)
	if err != nil {
		return "", "", err
	}
	if err := r.run(ctx, nil, "--git-dir="+subGitDir, "config", "core.bare", "false"); err != nil {
		return "", "", err
	}
	if err := r.run(ctx, nil, "--git-dir="+subGitDir, "config", "core.worktree", filepath.ToSlash(toWorktree)); err != nil {
		return "", "", err
	}
	// Everything but the checkout is done in the Git directory alone, and
	// the working tree's .git file is written last of all: one that is there
	// says the submodule was brought in (UninitializedSubmodules), so it is
	// not left behind by an attempt that failed.
	if err := r.run(ctx, nil, "--git-dir="+subGitDir, "fetch", "--quiet", "--no-tags", p.gitDir, fetchedSubmodulePrefix+strings.TrimPrefix(sourcecache.SubmoduleRef(full), sourcecache.SubmoduleRefPrefix)); err != nil {
		return "", "", err
	}
	if len(url) == 1 && url[0] != "" {
		if err := r.run(ctx, nil, "--git-dir="+subGitDir, "config", "--replace-all", "remote.origin.url", url[0]); err != nil {
			return "", "", err
		}
		if err := r.run(ctx, nil, "--git-dir="+subGitDir, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return "", "", err
		}
	}
	if err := r.writeGitFile(full, "gitdir: "+filepath.ToSlash(toGitDir)+"\n"); err != nil {
		return "", "", err
	}
	if err := in(worktree, "checkout", "--quiet", "--force", "--detach", link.commit); err != nil {
		return "", "", errors.Join(err, r.removeGitFile(full))
	}
	return worktree, subGitDir, nil
}

// validSubmoduleName reports whether name may be a directory under a Git
// directory's modules, as git itself checks a submodule's name: no part of it
// may climb out.
func validSubmoduleName(name string) bool {
	if name == "" || filepath.IsAbs(name) || strings.HasPrefix(name, "/") {
		return false
	}
	for _, part := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}

// ensureSubmoduleDir makes sure the submodule's working tree at full is a
// directory, made by the checkout's owner when it is missing; a link in its
// place is refused, since the agent may be root.
func (r *repository) ensureSubmoduleDir(full string) error {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.FromSlash(full)
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := root.MkdirAll(name, 0o755); err != nil {
			return err
		}
		if r.owner != nil {
			return chownInRoot(root, name, r.owner)
		}
		return nil
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("submodule %s is not a directory", full)
	}
	return nil
}

// removeGitFile takes back the .git file writeGitFile wrote at full.
func (r *repository) removeGitFile(full string) error {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(filepath.Join(filepath.FromSlash(full), ".git")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// writeGitFile writes the .git file that points the submodule's working tree
// at full to its Git directory, inside the source and owned as the rest of it
// is.
func (r *repository) writeGitFile(full, content string) error {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Join(filepath.FromSlash(full), ".git")
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("submodule %s already has a .git that is not a file", full)
	}
	if err := root.WriteFile(name, []byte(content), 0o644); err != nil {
		return err
	}
	if r.owner != nil {
		return chownInRoot(root, name, r.owner)
	}
	return nil
}

// gitlink is one entry of a tree that records a submodule's commit.
type gitlink struct {
	// path is the entry's path in its own repository's tree.
	path   string
	commit string
}

// gitlinks lists the gitlinks of treeish in the repository at dir.
func (r *repository) gitlinks(ctx context.Context, dir, treeish string) ([]gitlink, error) {
	out, err := r.rawOutput(ctx, dir, nil, "ls-tree", "-r", "-z", "--full-tree", treeish)
	if err != nil {
		return nil, err
	}
	var links []gitlink
	for _, entry := range strings.Split(string(out), "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[0] != "160000" {
			continue
		}
		links = append(links, gitlink{path: name, commit: fields[2]})
	}
	return links, nil
}

// submoduleNames is each submodule's name by its path, as the .gitmodules in
// the working tree at dir gives them. One that does not read names none.
func (r *repository) submoduleNames(ctx context.Context, dir string) map[string]string {
	names := map[string]string{}
	out, err := r.rawOutput(ctx, dir, nil, "config", "--null", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		return names
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		if _, taken := names[value]; !taken {
			names[value] = name
		}
	}
	return names
}
