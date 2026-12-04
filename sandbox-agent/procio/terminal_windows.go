package procio

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

// startTerminal starts cmd on a new PTY. A Windows sandbox has one account,
// so there is no other user to give the terminal to.
func startTerminal(cmd *exec.Cmd, winsize *pty.Winsize) (*os.File, error) {
	return pty.StartWithSize(cmd, winsize)
}
