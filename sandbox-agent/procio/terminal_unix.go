//go:build !windows

package procio

import (
	"log/slog"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// startTerminal starts cmd on a new PTY and returns its master. The terminal
// belongs to the user cmd runs as, as login and sshd make a session's
// terminal its user's: a process of that user with no controlling terminal
// (a hook Claude Code starts in a session of its own) can still open it by
// name and write to it. Its group stays the devpts default, tty, and its mode
// the default, which lets the owner read and write it and the group write.
// A cmd that keeps this process's identity keeps the terminal this process
// opened, which is already its own. A terminal that cannot be given away (a
// runtime without CAP_CHOWN, or a uid its user namespace does not map) is
// kept and the process started on it all the same: the program runs as it
// did, and only what opens the terminal by name, the Claude Code restart
// hook, finds it cannot, and the terminal restarts with `--resume`.
func startTerminal(cmd *exec.Cmd, winsize *pty.Winsize) (*os.File, error) {
	master, terminal, err := pty.Open()
	if err != nil {
		return nil, err
	}
	// The child holds its own copies once started; this one only lends them.
	defer func() { _ = terminal.Close() }()
	if winsize != nil {
		if err := pty.Setsize(master, winsize); err != nil {
			_ = master.Close()
			return nil, err
		}
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if credential := cmd.SysProcAttr.Credential; credential != nil {
		if err := ownTerminal(terminal, int(credential.Uid)); err != nil {
			slog.Warn("terminal kept by the agent: cannot give it to the user the process runs as", "uid", credential.Uid, "error", err)
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, terminal
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	if err := cmd.Start(); err != nil {
		_ = master.Close()
		return nil, err
	}
	return master, nil
}

// ownTerminal gives terminal to uid, keeping its group. It goes through
// SyscallConn rather than Fd, which would put the file into blocking mode.
func ownTerminal(terminal *os.File, uid int) error {
	conn, err := terminal.SyscallConn()
	if err != nil {
		return err
	}
	var chownErr error
	if err := conn.Control(func(fd uintptr) {
		chownErr = unix.Fchown(int(fd), uid, -1)
	}); err != nil {
		return err
	}
	return chownErr
}
