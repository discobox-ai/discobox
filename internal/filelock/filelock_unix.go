//go:build !windows

package filelock

import (
	"errors"
	"os"
	"syscall"
)

// openLockFile opens path without following a symlink at it: a lock file in a
// directory another user can write is otherwise a way to have this process
// write through to a file of the planter's choosing.
func openLockFile(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
}

// lockFileNB takes an exclusive advisory lock without blocking. flock is tied
// to the open file description, so the kernel drops it when the process exits
// however it exits.
func lockFileNB(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return ErrBusy
		default:
			return err
		}
	}
}

// lockFileWait takes the same lock, waiting for it.
func lockFileWait(file *os.File) error {
	for {
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func unlockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}

// ownedRegularFile reports whether file is a regular file owned by this user
// with no other name, the only kind whose record this process writes or
// believes. One link, because a hard link another user planted at the lock path
// to a file of this user's is a regular file this user owns, and writing the
// record into it would cut that file down.
func ownedRegularFile(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && st.Nlink == 1
}

// processRunning reports whether pid names a running process. EPERM is one that
// is running as someone else.
func processRunning(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
