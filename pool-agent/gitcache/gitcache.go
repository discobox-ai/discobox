// Package gitcache is a pool's cache of Git: one bare repository per remote,
// holding one Git namespace per source of each sandbox (ADR 26-10-10-545).
//
// A client's push lands in a namespace, and because every namespace of a
// remote shares one object store the push carries only what the pool has not
// been sent before. A sandbox clones its own namespace and reaches no other.
// The pool also pulls remote sources over HTTPS (ADR 26-10-23-948).
//
// What a cache holds, by ref:
//
//   - refs/namespaces/<sandboxID>-<slug>/ — what was delivered for one source
//     of one sandbox, and nothing else.
//   - refs/cache/heads/, refs/cache/tags/ — the remote's own branches and
//     tags as a project member last delivered them. They keep a remote's
//     history after its last sandbox is gone, and are what a client fetches
//     before it fetches the remote.
//   - refs/cache/HEAD — the remote's default tip, as a project member's
//     delivery, a pull (anonymous or with a member's lent credential) or a
//     refresh of every branch last saw it.
//
// Everything else is unreachable, and Sweep prunes it.
package gitcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/gitbackend"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/childproc"
)

const (
	// RemoteRefPrefix is where a cache keeps its remote's own branches and
	// tags, outside every namespace.
	RemoteRefPrefix = "refs/cache/"
	remoteHeads     = RemoteRefPrefix + "heads/"
	remoteTags      = RemoteRefPrefix + "tags/"
	// The default tip is a peer of heads/, so a branch such as HEAD/tools
	// can still be recorded independently of the default tip.
	remoteHead = RemoteRefPrefix + "HEAD"

	// namespacesDir, inside a cache, holds one file per namespace, named for
	// it and holding its sandbox's id. It is the index Sweep reads: listing a
	// cache's namespaces from its refs means reading every ref it has.
	namespacesDir = "discobox-namespaces"
	// keyFile, inside a cache, holds the key the cache was made for. The
	// directory is named by the key's digest, which nobody can read back.
	keyFile = "discobox-cache-key"
	// usedFile is touched by every delivery, so a cache nothing uses can be
	// told from one in use.
	usedFile = "discobox-used"
	// unheldSuffix names the file that records when a namespace's sandbox was
	// first found to be one the control plane no longer holds.
	unheldSuffix = ".unheld"

	// pinLookups bounds how many objects a pin looks for in history rather
	// than at a ref's tip. Each is a walk; a client told an object is missing
	// pushes it, and the push is a delta.
	pinLookups = 32
)

// ErrInvalid is a request naming something a cache will not hold.
var ErrInvalid = errors.New("invalid git cache request")

// Store is a pool's caches.
type Store struct {
	root string

	mu    sync.Mutex
	locks map[string]*cacheLocks
	// packNoExclude is set once git has refused pack-refs --exclude.
	packNoExclude atomic.Bool
	// fetches are the fetches running now (fetchFlight); draining is set
	// once DrainFetches has run, and stopped once StopFetches has: all
	// guarded by mu.
	fetches  map[*fetchFlight]struct{}
	draining bool
	stopped  bool
	// skipped are the caches a sweep left because they were in use
	// (lockForSweep), each with when it was first left, which SweepIfDue
	// retries until each is swept: guarded by mu.
	skipped map[string]time.Time
	warmMu  sync.RWMutex
	warm    map[string]warmPin
}

// cacheLocks are what one cache is held by, in process: only one pool agent
// writes a pool's caches.
type cacheLocks struct {
	// use is held shared by everything that reads or writes the cache, and
	// exclusively by Sweep (Use).
	use sync.RWMutex
	// shared is held by every write of a ref the cache's users share, while
	// use is held shared: the remote's record under refs/cache/, and any
	// delete, which takes packed-refs.lock. Concurrent deliveries of one
	// remote otherwise race on those lock files, and git waits for one only
	// briefly before it fails the write. Sweep's deletes need it not: it
	// holds use exclusively. A namespace's refs are not shared: deliveries
	// into different namespaces never meet on a lock file.
	shared sync.Mutex
	// namespaces are the namespaces a pin or a pull is reading and writing
	// now, or waiting to (lockNamespace), guarded by Store.mu.
	namespaces map[string]*namespaceLock
	// flight is the anonymous fetch of the cache's remote running now, which
	// another anonymous pull joins rather than fetching again (fetchRemote),
	// guarded by Store.mu.
	flight *fetchFlight
	// packing is a packRefs running now, and packs how the packs that ran
	// have gone, both guarded by Store.mu.
	packing bool
	packs   packHealth
	// sweepQueued is set, under Store.mu, while a sweep waits in line for
	// use (lockForSweep): a fetch started then ends with its pull, so the
	// sweep queues behind request-bound holds alone.
	sweepQueued bool
}

// namespaceLock is held by a pin's or a pull's read of a namespace's branch
// and its write of the namespace's refs, while use is held shared, and taken
// before shared when both are. Two deliveries into one namespace (a retried
// or repaired launch, a concurrent client) otherwise both read its branch as
// absent, and meet on its lock files. It is the namespace's alone: a pin
// names as many refs as its caller chooses, and must not hold up another
// namespace's delivery while it works through them. A push into the
// namespace is not held by it, which createRefs answers.
type namespaceLock struct {
	sync.Mutex
	// holders counts those holding it or waiting for it; the last to let go
	// removes it, so nothing is left to reap.
	holders int
}

// New returns the store rooted at root, which need not exist yet.
func New(root string) *Store {
	return &Store{root: root, locks: map[string]*cacheLocks{}}
}

// Namespace is the Git namespace of one source of one sandbox.
func Namespace(sandboxID, slug string) string {
	return sandboxID + "-" + slug
}

// id names a cache's directory: the key's digest, since a key is a remote or
// a path and is not a file name.
func id(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:20])
}

func (s *Store) path(key string) string {
	return filepath.Join(s.root, id(key)+".git")
}

func (s *Store) lock(path string) *cacheLocks {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock := s.locks[path]
	if lock == nil {
		lock = &cacheLocks{}
		s.locks[path] = lock
	}
	return lock
}

// lockNamespace holds namespace of the cache at path against every other
// pin's or pull's read and write of it (namespaceLock), until unlock.
func (s *Store) lockNamespace(path, namespace string) (unlock func()) {
	locks := s.lock(path)
	s.mu.Lock()
	lock := locks.namespaces[namespace]
	if lock == nil {
		if locks.namespaces == nil {
			locks.namespaces = map[string]*namespaceLock{}
		}
		lock = &namespaceLock{}
		locks.namespaces[namespace] = lock
	}
	lock.holders++
	s.mu.Unlock()
	lock.Lock()
	return func() {
		lock.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if lock.holders--; lock.holders == 0 {
			delete(locks.namespaces, namespace)
		}
	}
}

// writeShared runs write, which writes refs every user of the cache at path
// shares, alone among such writes (cacheLocks.shared). The caller holds the
// cache (Use). How long it waited for the lock is added to trace, a pull's,
// or nil.
func (s *Store) writeShared(path string, trace *pullTrace, write func() error) error {
	lock := s.lock(path)
	waiting := time.Now()
	lock.shared.Lock()
	trace.waitedShared(time.Since(waiting))
	defer lock.shared.Unlock()
	// Nothing of this process's holds packed-refs.lock now: every git that
	// takes it runs under this lock, or under the sweep's exclusive hold.
	// One that has sat there for staleLockAge is a git killed before it
	// could remove it, and would fail this write and every later one.
	removeStaleLock(path, packedRefsLock)
	return write()
}

// Use returns the cache for key, made if it does not exist, held against
// Sweep until release is called. Everything that reads or writes a cache
// holds it this way: pruning creates no ref and a delivery creates refs at
// objects that may be old, so the two never overlap.
func (s *Store) Use(ctx context.Context, key string) (path string, release func(), err error) {
	if strings.TrimSpace(key) == "" {
		return "", nil, fmt.Errorf("%w: no cache key", ErrInvalid)
	}
	path = s.path(key)
	lock := s.lock(path)
	lock.use.RLock()
	if err := s.ensure(ctx, path, key); err != nil {
		lock.use.RUnlock()
		return "", nil, err
	}
	return path, lock.use.RUnlock, nil
}

func (s *Store) ensure(ctx context.Context, path, key string) error {
	if _, err := os.Stat(filepath.Join(path, keyFile)); err == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(filepath.Join(path, keyFile)); err == nil {
		return nil
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return err
	}
	// Made beside its name and renamed onto it, so a cache that exists is
	// whole: the key file is what says so, and it is written last.
	tmp, err := os.MkdirTemp(s.root, ".new-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if _, err := git(ctx, "", nil, nil, "init", "--quiet", "--bare", tmp); err != nil {
		return fmt.Errorf("initialize git cache: %w", err)
	}
	if err := os.Mkdir(filepath.Join(tmp, namespacesDir), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, keyFile), []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	// Synced before the rename and the root after it: a hard stop of the
	// pool's host must not leave a cache whose key file says it is whole over
	// files that were never written out.
	if err := fsdurable.SyncTree(tmp); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return fsdurable.SyncDir(s.root)
}

// ReceiveConfig is the configuration every push into a cache is received
// under, given on the command line so nothing in a cache's own configuration
// can loosen it.
//
// A cache is never shallow: a repository's shallow file is the repository's,
// not a namespace's, and one shallow push would truncate every other
// sandbox's clone of that remote. Deletes are refused and non-fast-forwards
// allowed, as for the per-sandbox origin a namespace replaces (ADR 0058 §§1,
// 6). Nothing is collected by a push: collecting is Sweep's, with the cache
// to itself.
func ReceiveConfig() []string {
	return []string{
		"-c", "http.receivepack=true",
		"-c", "receive.shallowUpdate=false",
		"-c", "receive.denyDeletes=true",
		"-c", "receive.denyNonFastForwards=false",
		"-c", "receive.autogc=false",
		"-c", "gc.auto=0",
	}
}

// ValidRef reports whether a delivery may name ref: a branch, a tag, one of
// the remote's branches, or another ref of its own, and never a namespace or
// the cache's own refs.
func ValidRef(ref string) bool {
	rest, ok := strings.CutPrefix(ref, "refs/")
	if !ok || !strings.Contains(strings.Trim(rest, "/"), "/") {
		return false
	}
	if strings.HasPrefix(ref, "refs/namespaces/") || strings.HasPrefix(ref, RemoteRefPrefix) {
		return false
	}
	if strings.ContainsAny(ref, " \t\r\n\x00~^:?*[\\") || strings.Contains(ref, "..") || strings.Contains(ref, "//") ||
		strings.Contains(ref, "@{") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func validObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	return strings.Trim(value, "0123456789abcdef") == ""
}

func validNamespace(value string) bool {
	if value == "" || len(value) > 200 || strings.HasPrefix(value, ".") || strings.HasPrefix(value, "-") {
		return false
	}
	return strings.Trim(value, "abcdefghijklmnopqrstuvwxyz0123456789-_.") == "" && !strings.Contains(value, "..")
}

// namespaceRef is ref as the cache stores it for namespace.
func namespaceRef(namespace, ref string) string {
	return "refs/namespaces/" + namespace + "/" + ref
}

// ownNamespaces are the namespaces of the cache at path that belong to the
// sandbox caller. A namespace's name is no proof of that: a sandbox id ends
// where a source slug begins and both are letters, digits and hyphens, so a
// longer id can begin with this one. Each namespace's recorded sandbox id is
// what decides.
func ownNamespaces(path, caller string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(path, namespacesDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, unheldSuffix) || !strings.HasPrefix(name, caller+"-") {
			continue
		}
		owner, err := os.ReadFile(filepath.Join(path, namespacesDir, name))
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(owner)) == caller {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// PinResult is what a pin did.
type PinResult struct {
	// Pinned are the refs the namespace now holds at the object asked for.
	Pinned []string `json:"pinned"`
	// Missing are the refs the cache could not create: it does not hold their
	// object where the caller may reach it. The client pushes them.
	Missing []string `json:"missing"`
}

// Pin creates, in namespace, each of refs whose object the cache already
// holds reachable from a ref, and reports the rest. Nothing is transferred:
// it is how a second sandbox from a commit the pool has seen costs nothing.
//
// A branch is what the sandbox starts from, and a sandbox clones as soon as
// its namespace has one. So branches are created only when no ref of the
// request is missing — otherwise the client's push delivers them, with
// everything else, at once.
//
// caller is empty for a project member, who is trusted with everything a
// cache holds. For a sandbox delivering to another discobox it is that
// sandbox's id, and an object is held only where the caller's own namespaces
// reach it (ADR 26-10-10-545 §7).
func (s *Store) Pin(ctx context.Context, path, sandboxID, slug string, refs map[string]string, caller string) (PinResult, error) {
	namespace := Namespace(sandboxID, slug)
	if !validNamespace(namespace) {
		return PinResult{}, fmt.Errorf("%w: namespace %q", ErrInvalid, namespace)
	}
	names := make([]string, 0, len(refs))
	for ref, object := range refs {
		if !ValidRef(ref) {
			return PinResult{}, fmt.Errorf("%w: ref %q", ErrInvalid, ref)
		}
		if !validObjectID(object) {
			return PinResult{}, fmt.Errorf("%w: object %q for %s", ErrInvalid, object, ref)
		}
		names = append(names, ref)
	}
	sort.Strings(names)
	result := PinResult{Pinned: []string{}, Missing: []string{}}
	if len(names) == 0 {
		return result, nil
	}

	patterns, err := reachScope(path, caller)
	if err != nil {
		return PinResult{}, err
	}
	// A sandbox caller with no namespace of its own in this cache reaches
	// nothing in it.
	scoped := caller != ""
	tips := map[string]struct{}{}
	if !scoped || len(patterns) > 0 {
		if tips, err = refTips(ctx, path, patterns); err != nil {
			return PinResult{}, err
		}
	}
	lookups := 0
	held := map[string]bool{}
	holds := func(object string) bool {
		if known, ok := held[object]; ok {
			return known
		}
		_, ok := tips[object]
		if !ok && (!scoped || len(patterns) > 0) && lookups < pinLookups {
			lookups++
			ok = reachable(ctx, path, object, patterns)
		}
		held[object] = ok
		return ok
	}

	var updates bytes.Buffer
	var branches []string
	creates := map[string]string{}
	for _, ref := range names {
		if !holds(refs[ref]) {
			result.Missing = append(result.Missing, ref)
			continue
		}
		if strings.HasPrefix(ref, "refs/heads/") {
			branches = append(branches, ref)
			continue
		}
		fmt.Fprintf(&updates, "update %s %s\n", namespaceRef(namespace, ref), refs[ref])
		result.Pinned = append(result.Pinned, ref)
	}
	defer s.lockNamespace(path, namespace)()
	reaches := func(want, current string) bool {
		return current == want || isAncestor(ctx, path, want, current)
	}
	if len(result.Missing) == 0 {
		for _, ref := range branches {
			current := resolve(ctx, path, namespaceRef(namespace, ref))
			switch {
			case current == "":
				creates[namespaceRef(namespace, ref)] = refs[ref]
			case reaches(refs[ref], current):
				// The branch already reaches the commit: a delivery made
				// before, or one `discobox push` has since moved on from.
			default:
				// Moving a branch that holds something else is a push's to
				// do, under its lease.
				result.Missing = append(result.Missing, ref)
				continue
			}
			result.Pinned = append(result.Pinned, ref)
		}
	} else {
		result.Missing = append(result.Missing, branches...)
		sort.Strings(result.Missing)
	}
	before, err := s.Receiving(ctx, path, sandboxID, slug)
	if err != nil {
		return PinResult{}, err
	}
	// A branch a push created since it was read is judged as one found
	// above; one that lost goes to the push, and the rest is pinned.
	for {
		lost, err := createRefs(ctx, path, updates.Bytes(), creates, reaches)
		if err != nil {
			return PinResult{}, fmt.Errorf("pin refs into namespace %s: %w", namespace, err)
		}
		if len(lost) == 0 {
			break
		}
		for _, target := range lost {
			delete(creates, target)
			ref := strings.TrimPrefix(target, "refs/namespaces/"+namespace+"/")
			result.Pinned = slices.DeleteFunc(result.Pinned, func(pinned string) bool { return pinned == ref })
			result.Missing = append(result.Missing, ref)
		}
		sort.Strings(result.Missing)
	}
	sort.Strings(result.Pinned)
	if err := s.Delivered(ctx, path, sandboxID, slug, caller == "", before); err != nil {
		return PinResult{}, err
	}
	return result, nil
}

// reachScope is the for-each-ref patterns a caller's reach is read through:
// none for a project member, which is every ref, and the caller's own
// namespaces for a sandbox.
func reachScope(path, caller string) ([]string, error) {
	if caller == "" {
		return nil, nil
	}
	own, err := ownNamespaces(path, caller)
	if err != nil {
		return nil, err
	}
	patterns := make([]string, 0, len(own))
	for _, namespace := range own {
		patterns = append(patterns, "refs/namespaces/"+namespace+"/")
	}
	return patterns, nil
}

// refTips is every object a ref matching patterns names, and what each
// annotated tag among them peels to.
func refTips(ctx context.Context, path string, patterns []string) (map[string]struct{}, error) {
	args := append([]string{"for-each-ref", "--format=%(objectname) %(*objectname)"}, patterns...)
	out, err := git(ctx, path, nil, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("list git cache refs: %w", err)
	}
	tips := map[string]struct{}{}
	for _, field := range strings.Fields(out) {
		tips[field] = struct{}{}
	}
	return tips, nil
}

// reachable reports whether object is a commit, or a tag of one, that a ref
// matching patterns reaches. A tag object must itself be what a ref names: a
// tag nothing points at is not held, whatever its commit is.
func reachable(ctx context.Context, path, object string, patterns []string) bool {
	commit, err := git(ctx, path, nil, nil, "rev-parse", "--verify", "--quiet", object+"^{commit}")
	if err != nil || commit == "" {
		return false
	}
	if commit != object {
		args := append([]string{"for-each-ref", "--count=1", "--format=%(refname)", "--points-at=" + object}, patterns...)
		if out, err := git(ctx, path, nil, nil, args...); err != nil || out == "" {
			return false
		}
	}
	args := append([]string{"for-each-ref", "--count=1", "--format=%(refname)", "--contains=" + commit}, patterns...)
	out, err := git(ctx, path, nil, nil, args...)
	return err == nil && out != ""
}

func resolve(ctx context.Context, path, ref string) string {
	out, err := git(ctx, path, nil, nil, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return out
}

// createRefs writes updates and creates each ref of creates at its object,
// in one update-ref transaction. A push into the namespace is not held by
// its namespaceLock, so it can create a ref between the caller's read and
// this write, which fails the whole transaction. Each such ref is then judged by settled,
// given the object wanted and the one it holds: settled, it is left as it is
// and the rest is written again; not, it is returned in lost and nothing is
// written. A failure no created ref explains is returned as it is.
func createRefs(ctx context.Context, path string, updates []byte, creates map[string]string, settled func(want, current string) bool) (lost []string, err error) {
	creates = maps.Clone(creates)
	for {
		transaction := bytes.NewBuffer(slices.Clone(updates))
		for _, ref := range slices.Sorted(maps.Keys(creates)) {
			fmt.Fprintf(transaction, "create %s %s\n", ref, creates[ref])
		}
		if transaction.Len() == 0 {
			return nil, nil
		}
		_, err = git(ctx, path, transaction.Bytes(), nil, "update-ref", "--stdin")
		if err == nil {
			return nil, nil
		}
		raced := false
		for ref, want := range creates {
			current := resolve(ctx, path, ref)
			if current == "" {
				continue
			}
			raced = true
			delete(creates, ref)
			if !settled(want, current) {
				lost = append(lost, ref)
			}
		}
		if !raced {
			return nil, err
		}
		if len(lost) > 0 {
			sort.Strings(lost)
			return lost, nil
		}
	}
}

func isAncestor(ctx context.Context, path, ancestor, descendant string) bool {
	_, err := git(ctx, path, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// markNamespace records that namespace is sandboxID's, before anything is
// written into it: a namespace with refs and no record is one Sweep could not
// attribute, and so could never remove.
func (s *Store) markNamespace(path, namespace, sandboxID string) error {
	dir := filepath.Join(path, namespacesDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	marker := filepath.Join(dir, namespace)
	if owner, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(owner)) == sandboxID {
		return nil
	}
	// Durable: a marker a hard stop left empty reads as nobody's, and Sweep
	// would remove a live sandbox's refs.
	return fsdurable.WriteFile(marker, []byte(sandboxID+"\n"), 0o600)
}

// Receiving prepares the cache at path to take a push into one source's
// namespace: it records whose the namespace is, and returns what the
// namespace says of the remote's branches now, for Delivered to tell whether
// the push said anything new of them.
func (s *Store) Receiving(ctx context.Context, path, sandboxID, slug string) (RemoteView, error) {
	namespace := Namespace(sandboxID, slug)
	if !validNamespace(namespace) {
		return "", fmt.Errorf("%w: namespace %q", ErrInvalid, namespace)
	}
	if err := s.markNamespace(path, namespace, sandboxID); err != nil {
		return "", err
	}
	return remoteView(ctx, path, namespace)
}

// RemoteView is what a namespace holds of its remote's branches, tags and
// HEAD at one moment.
type RemoteView string

// viewHead is the remote's HEAD as view records it for namespace, or "".
func viewHead(view RemoteView, namespace string) string {
	ref := namespaceRef(namespace, sourcecache.DefaultHeadRef)
	for _, line := range strings.Split(string(view), "\n") {
		if object, name, ok := strings.Cut(line, " "); ok && name == ref {
			return object
		}
	}
	return ""
}

func remoteView(ctx context.Context, path, namespace string) (RemoteView, error) {
	// Tags too: a delivery from a checkout with no remote-tracking branch
	// still says which tags there are, and a later push never carries one.
	out, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)",
		namespaceRef(namespace, "refs/remotes/origin/"), namespaceRef(namespace, "refs/tags/"),
		namespaceRef(namespace, sourcecache.DefaultHeadRef))
	if err != nil {
		return "", fmt.Errorf("read the remote's branches and tags in git cache namespace %s: %w", namespace, err)
	}
	return RemoteView(out), nil
}

// Delivered settles a namespace after a pin or a push wrote it: its HEAD
// names a branch it holds, and — for a project member's delivery that said
// something of the remote's branches — the cache's record of the remote
// follows what was delivered. before is what the namespace held of them when
// the delivery began (Receiving).
//
// A later `discobox push` into the namespace moves a branch and says nothing
// of the remote, so it leaves the record alone: the namespace's view of the
// remote is as old as its sandbox, and must not be written back over what a
// newer delivery recorded. A sandbox's word on where a remote's branches are
// is never recorded: the cache it names is its own claim (ADR 26-10-10-545
// §7).
func (s *Store) Delivered(ctx context.Context, path, sandboxID, slug string, member bool, before RemoteView) error {
	namespace := Namespace(sandboxID, slug)
	_ = os.WriteFile(filepath.Join(path, usedFile), nil, 0o600)
	if err := s.EnsureHead(ctx, path, sandboxID, slug, ""); err != nil {
		return err
	}
	defer s.packRefs(ctx, path)
	if !member {
		return nil
	}
	after, err := remoteView(ctx, path, namespace)
	if err != nil || after == before {
		return err
	}
	return s.writeShared(path, nil, func() error { return recordRemote(ctx, path, namespace, before) })
}

// packRefs packs the cache's loose refs into packed-refs (#2275). A delivery
// writes a namespace's refs loose, a few hundred of them, and every git
// command in the cache reads every loose ref it holds: a cache of many boxes
// otherwise holds tens of thousands of files, which a networked disk reads
// slowly, until the daily sweep packs them.
//
// It runs under writeShared, as every write packed-refs.lock takes does, and
// makes one pass. A delivery that lands while one runs does not wait for
// another: its refs are packed by the next delivery's, or the sweep. It first
// deletes the scratch refs of pulls that have finished whose own delete failed
// (removeFinishedScratch). Scratch refs are left loose, where git supports it,
// so that deleting them does not rewrite packed-refs. A pack that fails is
// logged and counted (packHealth); the refs are written either way.
//
// The pack outlives its caller's request, under a bound of its own: it holds
// packed-refs.lock for as long as it rewrites every ref.
func (s *Store) packRefs(ctx context.Context, path string) {
	locks := s.lock(path)
	s.mu.Lock()
	if locks.packing {
		s.mu.Unlock()
		return
	}
	locks.packing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		locks.packing = false
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), packTimeout)
	defer cancel()
	err := s.writeShared(path, nil, func() error {
		removeFinishedScratch(ctx, path)
		if !s.packNoExclude.Load() {
			_, err := git(ctx, path, nil, nil, "pack-refs", "--all", "--prune", "--exclude", pullRefPrefix+"*")
			if !isUsage(err) {
				return err
			}
			// A git before 2.42 has no --exclude; it packs the scratch too.
			s.packNoExclude.Store(true)
		}
		_, err := git(ctx, path, nil, nil, "pack-refs", "--all", "--prune")
		return err
	})
	s.packed(path, err, time.Now())
}

// packTimeout bounds one pack of a cache's refs.
const packTimeout = 5 * time.Minute

// gitStopGrace is how long a git asked to stop has before it is killed
// (stopGently).
const gitStopGrace = 30 * time.Second

// isUsage reports whether git refused its arguments, as it does an option
// it does not know.
func isUsage(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 129
}

// recordRemote makes the cache's record of its remote what namespace was
// just delivered: the remote's branches exactly — one the remote no longer
// has is dropped, which is also what lets a branch be replaced by branches
// beneath its name — and every tag delivered, added to those it has — and the
// remote's HEAD, if this delivery moved the namespace's (before is what the
// namespace held when it began). It reads the record and rewrites it, so it
// runs under writeShared.
func recordRemote(ctx context.Context, path, namespace string, before RemoteView) error {
	prefix := "refs/namespaces/" + namespace + "/"
	out, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)",
		prefix+"refs/remotes/origin/", prefix+"refs/tags/", prefix+sourcecache.DefaultHeadRef)
	if err != nil {
		return fmt.Errorf("read delivered remote refs: %w", err)
	}
	heads := map[string]string{}
	var head string
	var updates bytes.Buffer
	for _, line := range strings.Split(out, "\n") {
		object, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		ref = strings.TrimPrefix(ref, prefix)
		if ref == sourcecache.DefaultHeadRef {
			head = object
		} else if ref == "refs/remotes/origin/HEAD" {
			continue
		} else if branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/"); ok {
			heads[remoteHeads+branch] = object
		} else if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
			fmt.Fprintf(&updates, "update %s%s %s\n", remoteTags, tag, object)
		}
	}
	if len(heads) > 0 {
		// A delivery that names no branch of the remote says nothing about
		// them: a source with no remote, or a checkout that never fetched.
		current, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname)", remoteHeads)
		if err != nil {
			return fmt.Errorf("read recorded remote refs: %w", err)
		}
		var deletes bytes.Buffer
		for _, ref := range strings.Fields(current) {
			if _, ok := heads[ref]; !ok {
				fmt.Fprintf(&deletes, "delete %s\n", ref)
			}
		}
		// Its own transaction, first: a ref cannot be created beneath the
		// name of one that still exists.
		if deletes.Len() > 0 {
			if _, err := git(ctx, path, deletes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
				return fmt.Errorf("drop remote refs the remote no longer has: %w", err)
			}
		}
		for ref, object := range heads {
			fmt.Fprintf(&updates, "update %s %s\n", ref, object)
		}
	}
	// Only a delivery that names the remote's HEAD moves the record of it.
	// One that does not (a CLI from before it was delivered, a checkout with
	// no origin/HEAD) says nothing about it, so what was recorded stands; a
	// pull, which asks the remote itself, is what clears it. The namespace's
	// copy is read, not the delivery's, so one it held before this delivery
	// (an earlier pull's or delivery's) is not what this one named: replayed,
	// it would move the record back over a newer pull's or refresh's.
	if head != "" && head != viewHead(before, namespace) {
		// Nor does a delivery move it back to an ancestor of what is
		// recorded: a client names the HEAD it last fetched (its own cache's,
		// or a checkout's origin/HEAD), which a pull or refresh, asking the
		// remote itself, may since have moved past. A remote whose HEAD really
		// went back is recorded by the next pull or refresh, which move the
		// record either way (ADR 26-11-23-564 §3).
		recorded, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(objectname)", remoteHead)
		if err != nil {
			return fmt.Errorf("read the recorded remote HEAD: %w", err)
		}
		if recorded == "" || recorded == head || !isAncestor(ctx, path, head, recorded) {
			fmt.Fprintf(&updates, "update %s %s\n", remoteHead, head)
		}
	}
	if updates.Len() == 0 {
		return nil
	}
	if _, err := git(ctx, path, updates.Bytes(), nil, "update-ref", "--stdin"); err != nil {
		return fmt.Errorf("record delivered remote refs: %w", err)
	}
	return nil
}

// HasBranches reports whether a source's namespace holds a branch, which is
// what a sandbox starts from: a delivery has landed. A cache that cannot be
// read is an error, never "not yet": the caller would otherwise wait on a
// source that has arrived.
func (s *Store) HasBranches(ctx context.Context, path, sandboxID, slug string) (bool, error) {
	branch, err := firstBranch(ctx, path, Namespace(sandboxID, slug))
	return branch != "", err
}

func firstBranch(ctx context.Context, path, namespace string) (string, error) {
	out, err := git(ctx, path, nil, nil, "for-each-ref", "--count=1", "--format=%(refname)", namespaceRef(namespace, "refs/heads/"))
	if err != nil {
		return "", fmt.Errorf("list the branches of git cache namespace %s: %w", namespace, err)
	}
	return out, nil
}

// EnsureHead points a namespace's HEAD at branch when it holds it, and
// otherwise at the first branch it holds unless HEAD already resolves. HEAD
// is what a clone resolves the remote's HEAD from, and so the ref a source
// checked out at a bare commit or tag measures its changes against.
func (s *Store) EnsureHead(ctx context.Context, path, sandboxID, slug, branch string) error {
	namespace := Namespace(sandboxID, slug)
	head := namespaceRef(namespace, "HEAD")
	if branch != "" {
		target := namespaceRef(namespace, "refs/heads/"+branch)
		if resolve(ctx, path, target) != "" {
			_, err := git(ctx, path, nil, nil, "symbolic-ref", head, target)
			return err
		}
	}
	if resolve(ctx, path, head) != "" {
		return nil
	}
	target, err := firstBranch(ctx, path, namespace)
	if err != nil || target == "" {
		return err
	}
	_, err = git(ctx, path, nil, nil, "symbolic-ref", head, target)
	return err
}

// Export writes a source's namespace out as a bare repository of its own at
// dest, which is how it travels with its sandbox (ADR 26-10-10-545 §9).
func (s *Store) Export(ctx context.Context, path, sandboxID, slug, dest string) error {
	namespace := Namespace(sandboxID, slug)
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if _, err := git(ctx, "", nil, nil, "init", "--quiet", "--bare", dest); err != nil {
		return fmt.Errorf("initialize exported origin: %w", err)
	}
	prefix := "refs/namespaces/" + namespace + "/"
	if _, err := git(ctx, dest, nil, nil, "fetch", "--quiet", "--no-tags", path, "+"+prefix+"refs/*:refs/*"); err != nil {
		return fmt.Errorf("export origin: %w", err)
	}
	if target, err := git(ctx, path, nil, nil, "symbolic-ref", "--quiet", prefix+"HEAD"); err == nil && strings.HasPrefix(target, prefix) {
		if _, err := git(ctx, dest, nil, nil, "symbolic-ref", "HEAD", strings.TrimPrefix(target, prefix)); err != nil {
			return err
		}
	}
	return nil
}

// Import reads the bare repository at src, which an export wrote, into a
// source's namespace. src is whatever an archive's author put there, so git
// is never run in it (readImportedRepository): its objects are lent to the
// cache as an alternate while the cache packs what src's refs reach into its
// own store, and the refs are then created there.
func (s *Store) Import(ctx context.Context, path, sandboxID, slug, src string) error {
	namespace := Namespace(sandboxID, slug)
	if !validNamespace(namespace) {
		return fmt.Errorf("%w: namespace %q", ErrInvalid, namespace)
	}
	imported, err := readImportedRepository(src)
	if err != nil {
		return fmt.Errorf("import origin: %w", err)
	}
	if err := s.markNamespace(path, namespace, sandboxID); err != nil {
		return err
	}
	if len(imported.refs) > 0 {
		var tips, updates bytes.Buffer
		for ref, object := range imported.refs {
			tips.WriteString(object)
			tips.WriteByte('\n')
			fmt.Fprintf(&updates, "update %s %s\n", namespaceRef(namespace, ref), object)
		}
		if err := packImported(ctx, path, imported.objects, tips.Bytes()); err != nil {
			return fmt.Errorf("import origin: %w", err)
		}
		// Without the loan: a ref is created only at what the cache now holds.
		if _, err := git(ctx, path, updates.Bytes(), nil, "update-ref", "--stdin"); err != nil {
			return fmt.Errorf("import origin: %w", err)
		}
	}
	if err := s.EnsureHead(ctx, path, sandboxID, slug, imported.branch); err != nil {
		return err
	}
	return s.Delivered(ctx, path, sandboxID, slug, false, "")
}

// packImported copies into the cache at path everything tips reach, out of an
// imported repository's object directory.
//
// The loan is for reading only. What is read is packed to a file and then
// indexed into the cache without the loan and strictly, which hashes every
// object and checks every link: an object store out of an archive can hold
// anything under any name, and a cache shared by every sandbox of a remote
// must not take a blob on the archive's word for which blob it is. The
// imported store's commit-graph and multi-pack-index are not believed either.
func packImported(ctx context.Context, path, objects string, tips []byte) error {
	pack, err := os.CreateTemp(filepath.Join(path, "objects", "pack"), "tmp_import_")
	if err != nil {
		return err
	}
	defer func() {
		_ = pack.Close()
		_ = os.Remove(pack.Name())
	}()
	//nolint:gosec // The executable and switches are fixed; the tips are validated object ids.
	read := exec.CommandContext(ctx, "git", "-c", "core.commitGraph=false", "-c", "core.multiPackIndex=false",
		"pack-objects", "--revs", "--stdout", "--quiet")
	stopGently(read)
	read.Env = append(gitbackend.BaseEnv(), "GIT_DIR="+path, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects)
	read.Stdin = bytes.NewReader(tips)
	read.Stdout = pack
	var stderr bytes.Buffer
	read.Stderr = &stderr
	if err := childproc.Run(read); err != nil {
		return fmt.Errorf("read the imported objects: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if _, err := pack.Seek(0, io.SeekStart); err != nil {
		return err
	}
	//nolint:gosec // The executable and switches are fixed.
	index := exec.CommandContext(ctx, "git", "index-pack", "--stdin", "--strict")
	stopGently(index)
	index.Env = append(gitbackend.BaseEnv(), "GIT_DIR="+path)
	index.Stdin = pack
	stderr.Reset()
	index.Stderr = &stderr
	if err := childproc.Run(index); err != nil {
		return fmt.Errorf("the imported objects are not what their names say: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// git runs git in dir — a cache, or nowhere — in the environment every git
// beside a backend runs in, and returns what it printed.
func git(ctx context.Context, dir string, stdin []byte, env []string, args ...string) (string, error) {
	out, err := gitOutput(ctx, dir, stdin, env, args...)
	return strings.TrimSpace(string(out)), err
}

func gitOutput(ctx context.Context, dir string, stdin []byte, env []string, args ...string) ([]byte, error) {
	//nolint:gosec // The executable is fixed; refs and object ids are validated, paths are this pool's own.
	cmd := exec.CommandContext(ctx, "git", args...)
	stopGently(cmd)
	cmd.Env = append(gitbackend.BaseEnv(), env...)
	if dir != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+dir)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := childproc.Run(cmd); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
