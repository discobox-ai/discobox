package gitcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// Held answers which sandboxes the control plane still holds on this pool.
type Held func(context.Context) ([]string, error)

// SweepOptions are the windows Sweep keeps.
type SweepOptions struct {
	// NamespaceRetention is how long a namespace outlives the control plane
	// first saying its sandbox is gone. It covers a delivery that arrives
	// before its sandbox's row is listed, and an import, whose tree is
	// restored before its row (ADR 0123 §3).
	NamespaceRetention time.Duration
	// CacheRetention is how long a cache with no namespace is kept after its
	// last delivery before it is removed whole.
	CacheRetention time.Duration
}

// sweptFile, in the store's root, is touched when a sweep begins. Its age is
// how long ago that was, across restarts of the pool agent.
const sweptFile = ".swept"

// SweepIfDue runs Sweep when none has begun within interval, and records
// that one has. Between sweeps it sweeps again only the caches the last one
// skipped because they were in use, so a busy cache's sweep is late by the
// caller's tick, not by an interval. A store with no record — a new pool's, or one from before
// the record was kept — has it started now, so its first sweep is an interval
// away rather than at every start.
func (s *Store) SweepIfDue(ctx context.Context, interval time.Duration, held Held, opts SweepOptions, now time.Time, logger *slog.Logger) {
	stamp := filepath.Join(s.root, sweptFile)
	info, err := os.Stat(stamp)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := os.Stat(s.root); err != nil {
			// No cache has been made yet, so there is nothing to keep time for.
			return
		}
		if err := os.WriteFile(stamp, nil, 0o600); err != nil {
			logger.Warn("record the git cache sweep", "error", err)
		}
		return
	case err != nil:
		logger.Warn("read the git cache sweep record", "error", err)
		return
	case now.Sub(info.ModTime()) < interval:
		s.mu.Lock()
		skipped := slices.Collect(maps.Keys(s.skipped))
		s.mu.Unlock()
		if len(skipped) > 0 {
			s.sweepCaches(ctx, held, skipped, opts, now, logger)
		}
		return
	}
	if err := os.Chtimes(stamp, now, now); err != nil {
		logger.Warn("record the git cache sweep", "error", err)
		return
	}
	s.Sweep(ctx, held, opts, now, logger)
}

// Sweep is the pool's periodic care of its caches: it removes the namespaces
// of sandboxes the control plane no longer holds, removes a cache nothing has
// used for its retention, and collects what is left.
//
// Each cache is collected with the cache to itself. Git's prune grace runs
// from an object's age, and a pin or a delta push creates a ref at objects
// that may be old, so a delivery and a prune must not overlap: Use holds a
// cache shared, and this holds it exclusively, one cache at a time.
func (s *Store) Sweep(ctx context.Context, held Held, opts SweepOptions, now time.Time, logger *slog.Logger) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logger.Warn("scan git caches", "root", s.root, "error", err)
		}
		return
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), ".git") {
			continue
		}
		paths = append(paths, filepath.Join(s.root, entry.Name()))
	}
	s.sweepCaches(ctx, held, paths, opts, now, logger)
}

// sweepCaches sweeps the caches at paths, and records which it skipped.
func (s *Store) sweepCaches(ctx context.Context, held Held, paths []string, opts SweepOptions, now time.Time, logger *slog.Logger) {
	ids, err := held(ctx)
	if err != nil {
		// Without the control plane's answer nothing is known to be gone, so
		// nothing is removed. Collecting is still safe: a namespace keeps
		// everything it reaches.
		logger.Warn("list the sandboxes the control plane holds; removing no git cache namespaces this pass", "error", err)
		ids = nil
	}
	heldKnown := err == nil
	heldSet := map[string]struct{}{}
	for _, sandboxID := range ids {
		heldSet[strings.TrimSpace(sandboxID)] = struct{}{}
	}
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		since, wasSkipped := s.skipped[path]
		s.mu.Unlock()
		// A cache left for sweepSkipLimit is waited for, as any sweep once
		// was: one that is never idle is still collected.
		wait := wasSkipped && now.Sub(since) >= sweepSkipLimit
		swept := true
		if _, err := os.Stat(filepath.Join(path, keyFile)); err == nil {
			swept = s.sweepCache(ctx, path, heldSet, heldKnown, wait, opts, now, logger)
		}
		s.mu.Lock()
		switch {
		case swept:
			delete(s.skipped, path)
		case !wasSkipped:
			if s.skipped == nil {
				s.skipped = map[string]time.Time{}
			}
			s.skipped[path] = now
		}
		s.mu.Unlock()
	}
}

// sweepCache sweeps one cache. It reports false only when it skipped the
// cache because it was in use.
func (s *Store) sweepCache(ctx context.Context, path string, held map[string]struct{}, heldKnown, wait bool, opts SweepOptions, now time.Time, logger *slog.Logger) (swept bool) {
	locks := s.lock(path)
	if !s.lockForSweep(ctx, path, locks, wait) {
		logger.Info("skip sweeping a git cache in use; it is retried on the next tick", "cache", path)
		return false
	}
	swept = true
	defer locks.use.Unlock()

	// Before anything deletes or packs: a lock a killed git left fails
	// both.
	removeStaleLocks(path)
	removeScratch(ctx, path, logger)
	namespaces := 0
	markers, err := os.ReadDir(filepath.Join(path, namespacesDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warn("list git cache namespaces", "cache", path, "error", err)
		return
	}
	for _, marker := range markers {
		namespace := marker.Name()
		if strings.HasPrefix(namespace, ".") {
			// A marker's staged write (fsdurable.WriteFile) a hard stop left
			// behind: no namespace's name starts with a dot, and none is being
			// written while the sweep holds the cache.
			_ = os.Remove(filepath.Join(path, namespacesDir, namespace))
			continue
		}
		if strings.HasSuffix(namespace, unheldSuffix) {
			continue
		}
		namespaces++
		if !heldKnown {
			continue
		}
		file := filepath.Join(path, namespacesDir, namespace)
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		owner := strings.TrimSpace(string(data))
		if owner == "" {
			// A marker a hard stop left empty, before markers were synced:
			// its owner is unknown, not nobody, so its refs are kept.
			logger.Warn("keep a git cache namespace whose owner marker is empty", "cache", path, "namespace", namespace)
			continue
		}
		unheld := file + unheldSuffix
		if _, ok := held[owner]; ok {
			_ = os.Remove(unheld)
			continue
		}
		since, ok := readStamp(unheld)
		if !ok {
			_ = os.WriteFile(unheld, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600)
			continue
		}
		if now.Sub(since) < opts.NamespaceRetention {
			continue
		}
		if err := removeNamespace(ctx, path, namespace); err != nil {
			logger.Warn("remove git cache namespace", "cache", path, "namespace", namespace, "error", err)
			continue
		}
		namespaces--
		logger.Info("removed the git cache namespace of a sandbox the control plane no longer holds", "cache", path, "namespace", namespace)
	}

	if namespaces == 0 && s.expired(path, opts, now) {
		if err := os.RemoveAll(path); err != nil {
			logger.Warn("remove unused git cache", "cache", path, "error", err)
			return
		}
		s.mu.Lock()
		locks.packs = packHealth{}
		s.mu.Unlock()
		logger.Info("removed a git cache no sandbox uses", "cache", path)
		return
	}
	// Everything a ref does not reach goes now rather than after git's grace
	// period: nothing else can be writing this cache, so there is no
	// half-arrived push for the grace to protect. The gc packs the
	// cache's refs too (gc.packRefs), so it counts as a pack (packed): a
	// cache the sweep repaired is no longer reported failing to pack, though
	// no delivery has come since.
	_, err = git(ctx, path, nil, nil, "gc", "--quiet", "--prune=now")
	if err != nil {
		logger.Warn("collect git cache", "cache", path, "error", err)
	}
	s.packed(path, err, now)
	return swept
}

// expired reports whether a cache with no namespace has outlived its use. A
// cache made for one sandbox's source has no later user to keep it for.
func (s *Store) expired(path string, opts SweepOptions, now time.Time) bool {
	if key, err := os.ReadFile(filepath.Join(path, keyFile)); err == nil && sourcecache.ForOneSandbox(string(key)) {
		return true
	}
	used := filepath.Join(path, usedFile)
	info, err := os.Stat(used)
	if err != nil {
		if info, err = os.Stat(filepath.Join(path, keyFile)); err != nil {
			return false
		}
	}
	return now.Sub(info.ModTime()) >= opts.CacheRetention
}

func readStamp(path string) (time.Time, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	return at, err == nil
}

// removeNamespace deletes every ref of namespace and its record. The caller
// holds the cache exclusively.
func removeNamespace(ctx context.Context, path, namespace string) error {
	if !validNamespace(namespace) {
		return fmt.Errorf("%w: namespace %q", ErrInvalid, namespace)
	}
	prefix := "refs/namespaces/" + namespace + "/"
	// The symbolic ref first: deleting the branch it names would otherwise
	// leave it dangling, and it is not a ref for-each-ref lists once it is.
	_, _ = git(ctx, path, nil, nil, "symbolic-ref", "--delete", "--quiet", prefix+"HEAD")
	out, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return err
	}
	var deletes bytes.Buffer
	for _, ref := range strings.Fields(out) {
		fmt.Fprintf(&deletes, "delete %s\n", ref)
	}
	if deletes.Len() > 0 {
		if _, err := git(ctx, path, deletes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	marker := filepath.Join(path, namespacesDir, namespace)
	_ = os.Remove(marker + unheldSuffix)
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeScratch removes the pull scratch (pullScratch) a process that is gone
// left in the cache at path: its refs, and its directories. None is this
// process's while the sweep holds the cache, since every fetch running is
// held by a pull (fetchFlight); and a ref left there keeps what it reaches
// through every gc.
func removeScratch(ctx context.Context, path string, logger *slog.Logger) {
	refs, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname)", pullRefPrefix)
	if err != nil {
		logger.Warn("list git cache pull scratch", "cache", path, "error", err)
		return
	}
	var deletes bytes.Buffer
	for _, ref := range strings.Fields(refs) {
		fmt.Fprintf(&deletes, "delete %s\n", ref)
	}
	if deletes.Len() > 0 {
		if _, err := git(ctx, path, deletes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
			logger.Warn("remove git cache pull scratch refs", "cache", path, "error", err)
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(path, "pull-*"))
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
	if deletes.Len() > 0 || len(dirs) > 0 {
		logger.Info("removed git cache pull scratch an earlier process left", "cache", path, "refs", strings.Count(deletes.String(), "\n"), "dirs", len(dirs))
	}
}

// lockForSweep takes the cache's exclusive hold without queueing for it. A
// writer queued on a sync.RWMutex holds back every reader that comes after
// it, so a sweep waiting behind a long hold (a fetch a pull gave up on holds
// the cache until it ends, up to sharedFetchTimeout; fetchFlight) would stall
// every pull, clone and push of the cache behind it, the retry the fetch
// exists for among them. It gives up at once while a fetch runs in the cache,
// and the cache is retried on the caller's next tick (SweepIfDue).
//
// Otherwise it tries for the hold for sweepLockWait, or, with wait (a cache
// skipped for sweepSkipLimit), queues for it: a cache never idle is still
// swept. Queued, it marks the cache (sweepQueued) in the same step that found
// no fetch running, so a fetch that starts behind it ends with its pull: the
// sweep waits on request-bound holds only, as it did before fetches outlived
// their requests.
func (s *Store) lockForSweep(ctx context.Context, path string, locks *cacheLocks, wait bool) bool {
	deadline := time.Now().Add(sweepLockWait)
	for {
		s.mu.Lock()
		fetching := s.fetchingLocked(path)
		if !fetching && wait {
			locks.sweepQueued = true
		}
		s.mu.Unlock()
		switch {
		case fetching:
			return false
		case wait:
			locks.use.Lock()
			s.mu.Lock()
			locks.sweepQueued = false
			s.mu.Unlock()
			return true
		case locks.use.TryLock():
			return true
		case time.Now().After(deadline):
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(sweepLockPoll):
		}
	}
}

// fetchingLocked reports whether a fetch is running in the cache at path.
// The caller holds s.mu.
func (s *Store) fetchingLocked(path string) bool {
	for flight := range s.fetches {
		if flight.path == path {
			return true
		}
	}
	return false
}

// sweepLockWait is how long a sweep tries for a busy cache before leaving it
// to be retried, and sweepLockPoll how often it tries: short, as the tree
// reaper's pass waits on it. sweepSkipLimit is how long a cache is left so
// before a sweep waits for it.
const (
	sweepLockWait  = 30 * time.Second
	sweepLockPoll  = 200 * time.Millisecond
	sweepSkipLimit = 6 * time.Hour
)
