package gitcache

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// looseRefs is the cache's refs written as files of their own, but for a
// namespace's HEAD, which git never packs.
func looseRefs(t *testing.T, path string) []string {
	t.Helper()
	var loose []string
	_ = filepath.WalkDir(filepath.Join(path, "refs"), func(file string, entry fs.DirEntry, _ error) error {
		if entry != nil && !entry.IsDir() && entry.Name() != "HEAD" {
			loose = append(loose, strings.TrimPrefix(file, path+"/"))
		}
		return nil
	})
	return loose
}

// leaveLock leaves packed-refs.lock in the cache, as a git killed holding it
// does, written age ago.
func leaveLock(t *testing.T, path string, age time.Duration) string {
	t.Helper()
	lock := filepath.Join(path, packedRefsLock)
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(lock, at, at); err != nil {
		t.Fatal(err)
	}
	return lock
}

// A packed-refs.lock a killed git left behind fails every pack and delete
// in the cache. Once stale it is removed, and the next delivery packs again
// (#2359).
func TestAStalePackedRefsLockIsRemovedAndTheCachePacks(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "caches"))
	path := use(t, s, "github.com/acme/widget")
	w := newWork(t)
	commit := w.commit("a")
	lock := leaveLock(t, path, staleLockAge+time.Minute)

	if out, err := w.push(s, path, "sbx-one", "widget", "", commit+":refs/heads/main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	if _, err := os.Stat(lock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stale lock is still there: %v", err)
	}
	if loose := looseRefs(t, path); len(loose) != 0 {
		t.Errorf("refs left loose after the delivery packed: %v", loose)
	}
	if failing := s.PackFailures(); len(failing) != 0 {
		t.Errorf("pack failures = %+v, want none", failing)
	}
}

// A lock that is not yet stale may be another git's: it is left, the pack
// fails, and a cache that fails to pack PackFailureLimit times in a row is
// named, until a pack works again.
func TestACacheThatFailsToPackIsNamedUntilAPackWorks(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "caches"))
	key := "github.com/acme/widget"
	path := use(t, s, key)
	w := newWork(t)
	lock := leaveLock(t, path, time.Minute)

	for i := range PackFailureLimit {
		commit := w.commit("c" + strconv.Itoa(i))
		if out, err := w.push(s, path, "sbx-"+strconv.Itoa(i), "widget", "", commit+":refs/heads/main"); err != nil {
			t.Fatalf("push %d: %v\n%s", i, err, out)
		}
		failing := s.PackFailures()
		if i < PackFailureLimit-1 {
			if len(failing) != 0 {
				t.Fatalf("after %d failed packs: named %+v", i+1, failing)
			}
			continue
		}
		if len(failing) != 1 || failing[0].Key != key || failing[0].Failures != PackFailureLimit || failing[0].Since.IsZero() || !strings.Contains(failing[0].Err, "packed-refs.lock") {
			t.Fatalf("after %d failed packs: %+v", i+1, failing)
		}
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("a lock that is not stale was removed: %v", err)
	}

	// Gone stale, it is removed by the next pack, which clears the cache.
	at := time.Now().Add(-staleLockAge - time.Minute)
	if err := os.Chtimes(lock, at, at); err != nil {
		t.Fatal(err)
	}
	commit := w.commit("after")
	if out, err := w.push(s, path, "sbx-after", "widget", "", commit+":refs/heads/main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	if failing := s.PackFailures(); len(failing) != 0 {
		t.Errorf("pack failures after a pack worked = %+v", failing)
	}
	if loose := looseRefs(t, path); len(loose) != 0 {
		t.Errorf("refs left loose: %v", loose)
	}
}

// A pack first deletes the scratch refs of pulls that have finished, whose
// own delete failed: those whose directory is gone. A pull still running
// keeps its own.
func TestAPackRemovesTheScratchOfFinishedPulls(t *testing.T) {
	ctx := context.Background()
	s := New(filepath.Join(t.TempDir(), "caches"))
	path := use(t, s, "github.com/acme/widget")
	w := newWork(t)
	commit := w.commit("a")
	if out, err := w.push(s, path, "sbx-one", "widget", "", commit+":refs/heads/main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	for _, ref := range []string{"pull-done/heads/main", "pull-done/tags/v1", "pull-running/heads/main"} {
		if _, err := git(ctx, path, nil, nil, "update-ref", pullRefPrefix+ref, commit); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(path, "pull-running"), 0o700); err != nil {
		t.Fatal(err)
	}
	next := w.commit("b")
	if out, err := w.push(s, path, "sbx-two", "widget", "", next+":refs/heads/main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	if got := strings.Join(refs(t, path, pullRefPrefix), " "); got != pullRefPrefix+"pull-running/heads/main" {
		t.Errorf("scratch refs after the pack = %q, want only the running pull's", got)
	}
}

// The sweep removes every lock file a killed git left, a ref's own included,
// and leaves one that is not stale.
func TestSweepRemovesStaleLockFiles(t *testing.T) {
	ctx := context.Background()
	s := New(filepath.Join(t.TempDir(), "caches"))
	path := use(t, s, "github.com/acme/widget")
	w := newWork(t)
	commit := w.commit("a")
	if out, err := w.push(s, path, "sbx-one", "widget", "", commit+":refs/heads/main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	stale := []string{packedRefsLock, "refs/cache/heads/main.lock"}
	fresh := filepath.Join(path, "refs", "cache", "heads", "next.lock")
	if err := os.MkdirAll(filepath.Dir(fresh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range stale {
		file := filepath.Join(path, name)
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-staleLockAge - time.Minute)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(fresh, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	held := func(context.Context) ([]string, error) { return []string{"sbx-one"}, nil }
	s.Sweep(ctx, held, SweepOptions{NamespaceRetention: time.Hour, CacheRetention: time.Hour}, time.Now(), slog.New(slog.DiscardHandler))
	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(path, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the sweep left the stale %s: %v", name, err)
		}
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the sweep removed a lock that is not stale: %v", err)
	}
}

// The sweep's gc packs the cache's refs, so a cache it repaired is no longer
// named as failing to pack, though no delivery has come since.
func TestSweepClearsACachesPackFailures(t *testing.T) {
	ctx := context.Background()
	s := New(filepath.Join(t.TempDir(), "caches"))
	path := use(t, s, "github.com/acme/widget")
	w := newWork(t)
	lock := leaveLock(t, path, time.Minute)
	for i := range PackFailureLimit {
		commit := w.commit("c" + strconv.Itoa(i))
		if out, err := w.push(s, path, "sbx-one", "widget", "", "+"+commit+":refs/heads/main"); err != nil {
			t.Fatalf("push %d: %v\n%s", i, err, out)
		}
	}
	if failing := s.PackFailures(); len(failing) != 1 {
		t.Fatalf("pack failures = %+v, want the cache named", failing)
	}
	at := time.Now().Add(-staleLockAge - time.Minute)
	if err := os.Chtimes(lock, at, at); err != nil {
		t.Fatal(err)
	}
	held := func(context.Context) ([]string, error) { return []string{"sbx-one"}, nil }
	s.Sweep(ctx, held, SweepOptions{NamespaceRetention: time.Hour, CacheRetention: time.Hour}, time.Now(), slog.New(slog.DiscardHandler))
	if failing := s.PackFailures(); len(failing) != 0 {
		t.Fatalf("pack failures after the sweep = %+v, want none", failing)
	}
}
