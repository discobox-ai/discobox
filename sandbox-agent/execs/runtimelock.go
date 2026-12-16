package execs

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/internal/filelock"
)

// runtimeLockSuffix names the lock file beside a runtime record. It ends in
// neither ".json", which the watcher and the listings read as an exec, nor
// ".lock", which the supervisor reads as a unit.
const runtimeLockSuffix = ".writelock"

// lockRuntime takes the lock over the runtime record at path that every
// process writing it takes: the agent, a run's shim, and a run's rex
// launcher. A writer holds it across what it read and what it writes back, so
// no other write lands between the two. The record is replaced by rename, so
// the lock is on a file of its own. That file is never removed: a writer that
// holds a removed one excludes nobody.
//
// A lock that cannot be taken is logged and the write goes on without it: a
// run's end that is not recorded at all is worse than one that can be raced.
func lockRuntime(path string) (unlock func()) {
	lock, err := acquireRuntimeLock(path + runtimeLockSuffix)
	if err != nil {
		slog.Warn("lock an exec's runtime record", "path", path, "error", err)
		return func() {}
	}
	return func() { _ = lock.Release() }
}

func acquireRuntimeLock(path string) (*filelock.Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return filelock.Acquire(path)
}
