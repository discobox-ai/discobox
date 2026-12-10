//go:build !windows

package procio

import (
	"os"
	"os/exec"
	"syscall"
)

func startOnTerminal(cmd *exec.Cmd, terminal *os.File) (*Process, error) {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	attr := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	// Its own session, with the terminal (the child's stdin) as that
	// session's controlling terminal, which also puts its group in front.
	attr.Setsid, attr.Setctty, attr.Ctty = true, true, 0
	cmd.SysProcAttr = &attr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Process{cmd: cmd, tty: terminal, borrowed: true}, nil
}
