package filelock

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// processStart reports whether pid is running and, when it can tell, when it
// started, which a reused pid does not share.
func processStart(pid int) (string, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return "", processRunning(pid)
	}
	start := info.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", start.Sec, start.Usec), true
}
