package endpoint

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/health"
)

// lockDownloadMargin is what the default lock timeout allows a holder to spend
// resolving its command — downloading the server and staging its images, on a
// first run of a new version — on top of the waits it has deadlines for.
const lockDownloadMargin = 10 * time.Minute

// lockTimeout bounds the wait for another process's launch lock when the
// caller's context does not end it first.
//
// A holder doing its job keeps the lock for the whole of a launch, and the
// longest is a replacement on a first run of a new version: waiting out the
// older server (ReadyTimeout), resolving the command (lockDownloadMargin),
// stopping the older server (ReadyTimeout), waiting for the new one to start
// (ReadyTimeout, after a replacement) and for its pools to upgrade
// (UpgradeTimeout). The default is the sum, so a ceiling never fails the
// second of two concurrent first runs; past it the holder is taken to be
// stuck, and the waiter names it.
func (o LaunchOptions) lockTimeout() time.Duration {
	if o.LockTimeout > 0 {
		return o.LockTimeout
	}
	return 3*o.readyTimeout() + o.upgradeTimeout() + lockDownloadMargin
}

// acquireLaunchLock takes the exclusive launch lock at opts.lockPath(), waiting
// for whoever holds it until ctx ends or opts.lockTimeout() passes. While it
// waits, OnProgress names the holder; the error it gives up with names the
// lock, the holder and what to do about it. A lock directory this user cannot
// write, or a lock file it cannot open, fails at once, naming which, its owner
// and how to give it back (unwritableLockError); it is never repaired here.
//
// The wait polls a non-blocking lock rather than sitting in a blocking one: a
// blocking flock or LockFileEx cannot be canceled, so a holder stuck partway
// through a launch froze every later command on the machine with no word of
// why (#1790). It is still an OS lock, released when its holder dies however
// it dies, so a dead holder never blocks anyone.
func acquireLaunchLock(ctx context.Context, opts LaunchOptions) (*filelock.Lock, error) {
	path := opts.lockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	timeout := opts.lockTimeout()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var reported string
	for {
		lock, err := filelock.TryAcquire(path)
		if err == nil {
			return lock, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			return nil, unwritableLockError(path, err)
		}
		if !errors.Is(err, filelock.ErrBusy) {
			return nil, err
		}
		holder := describeLockHolder(path)
		if phase := "waiting for the startup lock, held by " + holder.who; phase != reported {
			reported = phase
			opts.progress(health.Status{Status: health.StatusStarting, Phase: phase})
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped waiting for the server startup lock %s, held by %s: %w; %s", path, holder.who, ctx.Err(), holder.wayOut)
		case <-deadline.C:
			return nil, fmt.Errorf("gave up after %s waiting for the server startup lock %s, held by %s; %s", timeout, path, holder.who, holder.wayOut)
		case <-time.After(opts.probeInterval()):
		}
	}
}

// lockHolder is a waiter's account of whoever holds the launch lock: who it
// is, and what someone stuck behind it can do about it.
type lockHolder struct {
	who, wayOut string
}

// describeLockHolder names the launch lock's holder from its record, when the
// record can be believed (filelock.ReadHolder). An older discobox writes none,
// and neither does another program that opened the file.
func describeLockHolder(path string) lockHolder {
	holder, ok := filelock.ReadHolder(path)
	if !ok {
		return lockHolder{
			who:    "another process that does not say which",
			wayOut: unknownLockHolderHint(path),
		}
	}
	name := holder.Program
	if name == "" {
		name = "a process"
	}
	who := fmt.Sprintf("%s (pid %d)", name, holder.PID)
	if !holder.Since.IsZero() {
		who += " since " + holder.Since.Local().Format(time.DateTime)
	}
	return lockHolder{
		who:    who,
		wayOut: fmt.Sprintf("if it is stuck, end it (%s) and try again", endProcessHint(holder.PID)),
	}
}
