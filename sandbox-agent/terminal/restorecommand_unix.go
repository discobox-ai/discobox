//go:build !windows

package terminal

import (
	"os"
	"syscall"
)

// killCommandTree stops a command started in a session of its own
// (execs.AgentSysProcAttr), and everything still in it.
func killCommandTree(process *os.Process) error {
	return syscall.Kill(-process.Pid, syscall.SIGKILL)
}
