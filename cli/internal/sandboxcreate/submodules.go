package sandboxcreate

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/x/gitutil"
)

// A local source's checked-out submodules are delivered with it (ADR
// 26-12-01-215): each one's recorded commit, with its history, pushed from
// the submodule's own repository into the source's namespace before the
// source's branch, so a box never checks out a superproject whose submodules
// are still on the way. One this machine has not checked out — uninitialised,
// or holding no such commit — is not, and the create says so.

// submodule is one gitlink in a delivered tree.
type submodule struct {
	// path is where it sits from the source's root, slash-separated; a nested
	// one's runs through its parent's.
	path string
	// commit is what the gitlink records.
	commit string
	// dir is its working tree on this machine, empty when it is not
	// delivered.
	dir string
	// left is why it is not delivered, empty when it is.
	left string
}

// Why a submodule is not delivered.
const (
	submoduleNotCheckedOut = "not checked out here"
	// A cache is never shallow (refuseShallowRepository), so a shallow
	// submodule's history cannot go into one.
	submoduleShallow = "a shallow clone here; `git fetch --unshallow` in it brings it in"
	// A path the delivered commit names, which can be anyone's commit, is
	// only followed inside the source.
	submoduleOutside = "a path outside the source"
)

// sourceSubmodules is every gitlink of commit's tree in repoRoot, and of each
// checked-out submodule's own commit in turn, split into those this machine
// can deliver and those it cannot. A submodule that is not checked out hides
// whatever it nests: there is no tree here to read them from.
func sourceSubmodules(ctx context.Context, repoRoot, commit string) (delivered, left []submodule, err error) {
	root, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return nil, nil, err
	}
	var walk func(dir, prefix, commit string) error
	walk = func(dir, prefix, commit string) error {
		links, err := gitlinks(ctx, dir, commit)
		if err != nil {
			return err
		}
		for _, link := range links {
			if !localPath(link.path) {
				// Named as the tree spells it, not cleaned into somewhere else.
				if prefix != "" {
					link.path = prefix + "/" + link.path
				}
				link.left = submoduleOutside
				left = append(left, link)
				continue
			}
			link.path = path.Join(prefix, link.path)
			worktree, why := checkedOutHere(ctx, root, link.path, link.commit)
			if why != "" {
				link.left = why
				left = append(left, link)
				continue
			}
			link.dir = worktree
			delivered = append(delivered, link)
			if err := walk(worktree, link.path, link.commit); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(repoRoot, "", commit); err != nil {
		return nil, nil, err
	}
	return delivered, left, nil
}

// gitlinks lists the gitlinks of commit's tree in the repository at dir.
func gitlinks(ctx context.Context, dir, commit string) ([]submodule, error) {
	out, err := gitutil.Output(ctx, dir, nil, nil, "ls-tree", "-r", "-z", "--full-tree", commit+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("list the submodules of %s in %s: %w", commit, dir, err)
	}
	var links []submodule
	for _, entry := range strings.Split(out, "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[0] != "160000" {
			continue
		}
		links = append(links, submodule{path: name, commit: fields[2]})
	}
	return links, nil
}

// localPath reports whether a gitlink's path, as a tree names it, stays where
// it says: relative, slash-separated, and climbing nowhere. git checks a path
// only when it writes one, and a commit named by ref is never written here.
func localPath(p string) bool {
	if p == "" || strings.ContainsAny(p, "\\\x00") || path.IsAbs(p) || filepath.IsAbs(filepath.FromSlash(p)) || filepath.VolumeName(filepath.FromSlash(p)) != "" {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// checkedOutHere is the working tree of the submodule at p, from the source's
// root (resolved, root), when it can be delivered: a repository of its own —
// not a directory of the one around it, which is what an uninitialised
// submodule is — inside the source once every link on the way is followed,
// whole, and holding commit. Otherwise it says why not.
func checkedOutHere(ctx context.Context, root, p, commit string) (string, string) {
	worktree, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(p)))
	if err != nil {
		return "", submoduleNotCheckedOut
	}
	if rel, err := filepath.Rel(root, worktree); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", submoduleOutside
	}
	prefix, err := gitutil.Output(ctx, worktree, nil, nil, "rev-parse", "--show-prefix")
	if err != nil || strings.TrimSpace(prefix) != "" {
		return "", submoduleNotCheckedOut
	}
	if _, err := gitutil.Output(ctx, worktree, nil, nil, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return "", submoduleNotCheckedOut
	}
	if shallow, err := gitutil.Output(ctx, worktree, nil, nil, "rev-parse", "--is-shallow-repository"); err == nil && strings.TrimSpace(shallow) == "true" {
		return "", submoduleShallow
	}
	return worktree, ""
}

// deliverSubmodules puts each submodule's commit in the source's namespace:
// a pin of every one, then a push, from its own repository, of each the pool
// could not create. It runs before the source's own refs are named, and
// returns once all of them are there.
func (d cacheDelivery) deliverSubmodules(ctx context.Context, source apimodel.GitSource, originURL string, submodules []submodule) error {
	if len(submodules) == 0 {
		return nil
	}
	refs := make(map[string]string, len(submodules))
	byRef := make(map[string]submodule, len(submodules))
	for _, sub := range submodules {
		ref := sourcecache.SubmoduleRef(sub.path)
		refs[ref], byRef[ref] = sub.commit, sub
	}
	missing, err := d.pin(ctx, source, refs)
	if err != nil {
		return err
	}
	sort.Strings(missing)
	for _, ref := range missing {
		sub, ok := byRef[ref]
		if !ok {
			continue
		}
		if err := d.push(ctx, sub.dir, originURL, []string{"+" + sub.commit + ":" + ref}); err != nil {
			return fmt.Errorf("deliver submodule %s: %w", sub.path, err)
		}
	}
	return nil
}

// warnSubmodules tells opts.Warn what of a local source's submodules the
// discobox will not have: those not checked out here, and — when the create
// carries uncommitted work — the uncommitted work inside the ones it does
// deliver, which arrive at their last commit.
func warnSubmodules(ctx context.Context, repoRoot, commit string, carryingDirty bool, opts runSourceOptions) error {
	if opts.Warn == nil {
		return nil
	}
	delivered, left, err := sourceSubmodules(ctx, repoRoot, commit)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		var paths []string
		for _, sub := range left {
			paths = append(paths, sub.path+" ("+sub.left+")")
		}
		noun := "submodules are"
		if len(left) == 1 {
			noun = "submodule is"
		}
		opts.Warn(fmt.Sprintf("%s: %d %s not brought in: %s; `git submodule update --init` in the discobox fetches one from its own remote",
			repoRoot, len(left), noun, strings.Join(paths, ", ")))
	}
	if !carryingDirty {
		return nil
	}
	var changed []string
	for _, sub := range delivered {
		out, err := gitutil.Output(ctx, sub.dir, nil, nil, "status", "--porcelain")
		if err == nil && strings.TrimSpace(out) != "" {
			changed = append(changed, sub.path)
		}
	}
	if len(changed) > 0 {
		opts.Warn(fmt.Sprintf("%s: uncommitted changes inside %s left out; the discobox gets each submodule at its checked-out commit",
			repoRoot, strings.Join(changed, ", ")))
	}
	return nil
}
