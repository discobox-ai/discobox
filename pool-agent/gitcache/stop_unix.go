//go:build !windows

package gitcache

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// stopGently has cmd, a git in a cache, stopped with SIGTERM when its context
// ends, and killed only if it is still there gitStopGrace later. Git removes
// its lock files on SIGTERM; one killed outright leaves them, and a
// packed-refs.lock left behind fails every later delete and pack in the
// cache until someone removes it by hand.
//
// The SIGTERM goes to the command's process group, which the fork makes, so
// it reaches what git started as well as git. A fetch runs its transport
// helper (`git remote-https`, and its `git-remote-https`) as children that
// git does not stop when it is itself stopped: they are orphaned with the
// fetch's stderr and curl-trace pipes open, and the fetch's Wait, which reads
// both to their end, returns only when the helper gives up on the remote
// (#2364).
func stopGently(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = gitStopGrace
}
