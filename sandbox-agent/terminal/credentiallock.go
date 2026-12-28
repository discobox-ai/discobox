package terminal

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// credentialLockPath is the lock, under the home directory, that serializes
// the agent's install and restore of credential documents with the
// launchers' credential writers: Claude Code's init, omp's and opencode's
// native imports, and every sign-in writer (ADR 26-12-18-506 §5). It keeps
// its capture-era name because every bundle's launcher, an older one too,
// takes it there.
const credentialLockPath = ".config/discobox/harness-capture.lock" //nolint:gosec // a lock file's path, not a credential

// credentialHeld serializes the agent's own holders: flock excludes another
// open of the lock file, so a second holder in this process would fail its
// try rather than wait.
var credentialHeld = make(chan struct{}, 1)

const (
	// installLockWait is how long an install at terminal create or revive
	// waits for another writer to finish (ADR 26-12-23-117 §3): a restore
	// command holds the lock while a CLI rewrites its store, and is stopped
	// at restoreCommandLimit.
	installLockWait = restoreCommandLimit
	lockRetry       = 200 * time.Millisecond
)

// lockCredentials takes the credential lock for the run user's home, waiting
// up to wait for whoever holds it, and returns its release. A restore waits
// for none: it tries again at its next tick.
func lockCredentials(ctx context.Context, home string, user *execs.User, wait time.Duration) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case credentialHeld <- struct{}{}:
	default:
		select {
		case credentialHeld <- struct{}{}:
		case <-ctx.Done():
			return nil, errors.New("another writer holds the credential lock")
		}
	}
	for {
		release, err := acquireCredentialLock(home, user)
		if err == nil {
			return func() { release(); <-credentialHeld }, nil
		}
		// Only a holder is waited for: any other failure would fail again.
		if !errors.Is(err, filelock.ErrBusy) {
			<-credentialHeld
			return nil, err
		}
		select {
		case <-ctx.Done():
			<-credentialHeld
			return nil, err
		case <-time.After(lockRetry):
		}
	}
}

func acquireCredentialLock(home string, user *execs.User) (func(), error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := userConfigDir(root, user); err != nil {
		return nil, err
	}
	file, err := root.OpenFile(credentialLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	l, err := filelock.TryAcquireFile(file)
	if err != nil {
		return nil, err
	}
	if err := chownToRunUser(file, user); err != nil {
		_ = l.Release()
		return nil, err
	}
	return func() { _ = l.Release() }, nil
}

// userConfigDir makes .config/discobox under root, the run user's home, the
// run user's own. It opens and chowns through descriptors confined to the
// home, never a path the user could swap for a symlink between the check and
// root's write.
func userConfigDir(root *os.Root, user *execs.User) error {
	if err := root.MkdirAll(".config/discobox", 0o700); err != nil {
		return err
	}
	for _, name := range []string{".config", ".config/discobox"} {
		dir, err := root.Open(name)
		if err != nil {
			return err
		}
		err = chownToRunUser(dir, user)
		_ = dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// chownToRunUser gives file to the run user, or leaves it alone when the
// harness inherits this process's identity.
func chownToRunUser(file *os.File, user *execs.User) error {
	i := FileInstaller{User: user}
	uid, gid := -1, -1
	if i.uid() != nil {
		uid = int(*i.uid())
	}
	if i.gid() != nil {
		gid = int(*i.gid())
	}
	if uid == -1 && gid == -1 {
		return nil
	}
	return file.Chown(uid, gid)
}
