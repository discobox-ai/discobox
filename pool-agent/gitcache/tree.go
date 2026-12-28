package gitcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// ErrNotRegular is a tree entry that exists but cannot be read as a regular file.
var ErrNotRegular = errors.New("git cache tree entry is not a regular file")

// DefaultTip returns the commit from the cache's trusted record of the
// remote's HEAD. It never guesses from a checkout or a namespace.
// The caller holds path with Use.
func (s *Store) DefaultTip(ctx context.Context, path string) (string, error) {
	entry, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname) %(objectname)", "--count=1", remoteHead)
	ref, tip, _ := strings.Cut(entry, " ")
	if err != nil || ref != remoteHead {
		return "", err
	}
	return git(ctx, path, nil, nil, "rev-parse", "--verify", tip+"^{commit}")
}

// DeliveryCovers reports whether commit is reachable from the delivered
// namespace. A matching cache key alone says nothing about a delivery's
// access to a commit. The caller holds path with Use.
func (s *Store) DeliveryCovers(ctx context.Context, path, sandboxID, slug, commit string) bool {
	namespace := Namespace(sandboxID, slug)
	if !validNamespace(namespace) || !validObjectID(commit) {
		return false
	}
	return reachable(ctx, path, commit, []string{namespaceRef(namespace, "refs/")})
}

// TreeFile identifies a regular file in a cached commit. Reading the tree
// does not follow links or run any code from the repository.
type TreeFile struct {
	object     string
	Executable bool
}

// FileAt reads the entry for name in commit. The caller holds path with Use.
func (s *Store) FileAt(ctx context.Context, path, commit, name string) (TreeFile, error) {
	if !validObjectID(commit) {
		return TreeFile{}, fmt.Errorf("%w: tree commit", ErrInvalid)
	}
	entry, err := git(ctx, path, nil, nil, "--literal-pathspecs", "ls-tree", "--format=%(objectmode) %(objectname)", commit, "--", name)
	if err != nil {
		return TreeFile{}, err
	}
	if entry == "" {
		return TreeFile{}, fs.ErrNotExist
	}
	mode, object, ok := strings.Cut(entry, " ")
	if !ok || !validObjectID(object) || (mode != "100644" && mode != "100755") {
		return TreeFile{}, fmt.Errorf("%q at %s: %w", name, commit, ErrNotRegular)
	}
	return TreeFile{object: object, Executable: mode == "100755"}, nil
}

// Read reads this tree entry's blob with a size limit. Git objects are
// immutable, so the size check covers the same object that is read.
func (file TreeFile) Read(ctx context.Context, path string, limit int64) ([]byte, error) {
	if !validObjectID(file.object) {
		return nil, fmt.Errorf("%w: tree blob", ErrInvalid)
	}
	out, err := git(ctx, path, nil, nil, "cat-file", "-s", file.object)
	if err != nil {
		return nil, err
	}
	size, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("parse git cache blob size: %w", err)
	}
	if size > limit {
		return nil, fmt.Errorf("git cache blob exceeds %d bytes", limit)
	}
	return gitOutput(ctx, path, nil, nil, "cat-file", "blob", file.object)
}
