//go:build windows

package filelock

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/windows"
)

// openLockFile opens path. %TEMP% and the other directories a lock lives in
// on Windows are the user's own, so a symlink there is the user's own too.
func openLockFile(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag, 0o600)
}

// lockFileNB takes an exclusive lock on the first byte without blocking.
// Windows releases file locks when the handle closes, which the kernel does on
// process exit, so this matches the unix flock lifetime.
func lockFileNB(file *os.File) error {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped,
	)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrBusy
	}
	return err
}

// lockFileWait takes the same lock, waiting for it.
func lockFileWait(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped)
}

func unlockFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}

// ownedRegularFile reports whether file is a regular file, the only kind whose
// record this process writes or believes. Its directory is the user's own (see
// openLockFile), so so is the file.
func ownedRegularFile(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode().IsRegular()
}

// stillActive is the exit code GetExitCodeProcess reports for a process that
// has not exited.
const stillActive = 259

// processStart reports whether pid is running and, when it can tell, its
// creation time, which a reused pid does not share. A process this user may
// not query is someone else's, and running.
func processStart(pid int) (string, bool) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err == nil && code != stillActive {
		return "", false
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return "", true
	}
	return strconv.FormatInt(creation.Nanoseconds(), 10), true
}
