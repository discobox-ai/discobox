package terminal

import (
	"os"
	"sync"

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

// credentialMu serializes the agent's own holders: flock excludes another
// open of the lock file, so a second holder in this process would fail its
// try rather than wait.
var credentialMu sync.Mutex

// lockCredentials takes the credential lock for the run user's home, and
// returns its release. It does not wait on a launcher that holds it: a
// restore tries again at its next tick, and an install fails to say so.
func lockCredentials(home string, user *execs.User) (func(), error) {
	credentialMu.Lock()
	release, err := acquireCredentialLock(home, user)
	if err != nil {
		credentialMu.Unlock()
		return nil, err
	}
	return func() { release(); credentialMu.Unlock() }, nil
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
