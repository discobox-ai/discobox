//go:build !windows

package gitcache

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/discobox-ai/discobox/pool-agent/destfence"
)

// asFetchGroup runs cmd, a git that reaches a remote, in the group the pool's
// destination rules know it by (destfence.GitGID). Only root may set a group,
// and a pool's agent is root.
func asFetchGroup(cmd *exec.Cmd) {
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Gid: destfence.GitGID}
	}
}

// stopGently has cmd, a git in a cache, started in a process group of its
// own, and stopped as a group when its context ends: SIGTERM to every process
// in it, and SIGKILL to the git itself if it is still there gitStopGrace
// later (exec.Cmd's WaitDelay).
//
// Git removes its lock files on SIGTERM; one killed outright leaves them, and
// a packed-refs.lock left behind fails every later delete and pack in the
// cache until it goes stale (removeStaleLock). The group is what reaches a
// git's own children: a fetch's connectivity walk (rev-list) and index-pack
// outlive a fetch signaled alone, reparented, still reading every ref of
// the cache from its disk (#2359). Git's children are its own tools, which
// end on SIGTERM; none is killed outright, since one killed before it
// removes its lock (a gc's pack-refs) would leave the lock behind. The
// group is not signaled once the git is known reaped, when its id may be
// another's.
func stopGently(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// os/exec may call this just after Wait has reaped the git, so ask
		// the process first: once reaped, Signal answers ErrProcessDone.
		// That narrows the window in which the group's id (the git's pid,
		// reserved while any process is in it) could be reused, to between
		// this check and the kill. A group already gone is a git done.
		if err := cmd.Process.Signal(syscall.Signal(0)); errors.Is(err, os.ErrProcessDone) {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = gitStopGrace
}
