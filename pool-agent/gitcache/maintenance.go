package gitcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// packedRefsLock is the lock git holds while it rewrites a cache's
// packed-refs: every ref delete and every pack takes it.
const packedRefsLock = "packed-refs.lock"

// staleLockAge is how old a lock file in a cache is before it is taken for
// one a killed git left behind (#2359). Git writes the lock while it holds
// it, and no git of a pool agent's holds one longer than a pack, packTimeout
// and gitStopGrace, so a lock older than this has no living holder, in this
// process or in the agent it took over from.
const staleLockAge = 15 * time.Minute

// removeStaleLock removes the lock file name in the cache at path when it has
// sat there staleLockAge, and logs it. The caller holds whatever lock of this
// process's every git taking that file runs under (writeShared, or the
// sweep's exclusive hold), so no git of this process holds it now.
func removeStaleLock(path, name string) {
	file := filepath.Join(path, name)
	info, err := os.Lstat(file)
	if err != nil {
		return
	}
	age := time.Since(info.ModTime())
	if age < staleLockAge || !info.Mode().IsRegular() {
		return
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("remove a stale lock file from a git cache", "cache", path, "file", name, "age", age, "error", err)
		return
	}
	slog.Warn("removed a stale lock file from a git cache; a git was killed holding it", "cache", path, "file", name, "age", age)
}

// removeStaleLocks removes every lock file in the cache at path that has gone
// stale (removeStaleLock): packed-refs.lock, and a ref's own lock, which fails
// every later write of that ref. The sweep calls it, holding the cache
// exclusively, before it deletes or packs anything: it reads every loose ref's
// directory, which is too slow for every write.
func removeStaleLocks(path string) {
	names := []string{packedRefsLock, "HEAD.lock", "config.lock"}
	// A directory it cannot read is skipped: the walk goes on.
	_ = filepath.WalkDir(filepath.Join(path, "refs"), func(file string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			if rel, err := filepath.Rel(path, file); err == nil {
				names = append(names, rel)
			}
		}
		return nil
	})
	for _, name := range names {
		removeStaleLock(path, name)
	}
}

// removeFinishedScratch deletes the scratch refs (pullScratch) of pulls that
// have finished: those whose directory is gone. A pull removes its directory
// after it deletes its refs, whether or not the delete worked, and makes it
// before it creates any; so a ref whose directory is gone is nobody's, in this
// process or another. Each pack runs it first, under writeShared, so the
// scratch of a pull whose own delete failed (a stale packed-refs.lock, a
// cut-short cleanup) does not pile up until the sweep (#2359).
func removeFinishedScratch(ctx context.Context, path string) {
	refs, err := git(ctx, path, nil, nil, "for-each-ref", "--format=%(refname)", pullRefPrefix)
	if err != nil {
		slog.Warn("list git cache pull scratch", "cache", path, "error", err)
		return
	}
	var deletes bytes.Buffer
	finished := map[string]bool{}
	for _, ref := range strings.Fields(refs) {
		dir, _, _ := strings.Cut(strings.TrimPrefix(ref, pullRefPrefix), "/")
		if !strings.HasPrefix(dir, "pull-") {
			continue
		}
		gone, seen := finished[dir]
		if !seen {
			_, err := os.Lstat(filepath.Join(path, dir))
			gone = errors.Is(err, fs.ErrNotExist)
			finished[dir] = gone
		}
		if gone {
			fmt.Fprintf(&deletes, "delete %s\n", ref)
		}
	}
	if deletes.Len() == 0 {
		return
	}
	count := strings.Count(deletes.String(), "\n")
	if _, err := git(ctx, path, deletes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
		slog.Warn("remove the scratch refs of finished git cache pulls", "cache", path, "refs", count, "error", err)
		return
	}
	slog.Info("removed the scratch refs of finished git cache pulls", "cache", path, "refs", count)
}

// packHealth is how a cache's packs have gone (packRefs): how many have failed
// in a row, since when, and why the last did. Store.mu guards it.
type packHealth struct {
	failures int
	since    time.Time
	err      string
}

// PackFailure is a cache whose last PackFailureLimit packs have all failed:
// its loose refs pile up, and every git in it reads them all.
type PackFailure struct {
	// Key is the cache's key: the remote, or the path, it caches.
	Key string
	// Failures is how many packs have failed in a row, and Since when the
	// first of them did.
	Failures int
	Since    time.Time
	// Err is why the last one failed.
	Err string
}

// PackFailureLimit is how many packs of a cache fail in a row before
// PackFailures names it. One failure can be a pack cut by the agent's stop;
// three, each after a delivery, are a cache that is not being packed.
const PackFailureLimit = 3

// packed records how the pack of the cache at path that just ran went, and
// logs a failure, and a recovery after one.
func (s *Store) packed(path string, err error, now time.Time) {
	locks := s.lock(path)
	s.mu.Lock()
	previous := locks.packs
	if err == nil {
		locks.packs = packHealth{}
	} else {
		if previous.failures == 0 {
			locks.packs.since = now
		}
		locks.packs.failures++
		locks.packs.err = err.Error()
	}
	current := locks.packs
	s.mu.Unlock()
	switch {
	case err != nil:
		slog.Warn("pack a git cache's refs", "cache", path, "failuresInARow", current.failures, "error", err)
	case previous.failures > 0:
		slog.Info("packed a git cache's refs after failed packs", "cache", path, "failedBefore", previous.failures)
	}
}

// PackFailures is the caches whose last PackFailureLimit packs have failed,
// ordered by key.
func (s *Store) PackFailures() []PackFailure {
	s.mu.Lock()
	failing := map[string]packHealth{}
	for path, locks := range s.locks {
		if locks.packs.failures >= PackFailureLimit {
			failing[path] = locks.packs
		}
	}
	s.mu.Unlock()
	out := make([]PackFailure, 0, len(failing))
	for path, health := range failing {
		key := filepath.Base(path)
		if data, err := os.ReadFile(filepath.Join(path, keyFile)); err == nil {
			key = strings.TrimSpace(string(data))
		}
		out = append(out, PackFailure{Key: key, Failures: health.failures, Since: health.since, Err: health.err})
	}
	slices.SortFunc(out, func(a, b PackFailure) int { return strings.Compare(a.Key, b.Key) })
	return out
}
