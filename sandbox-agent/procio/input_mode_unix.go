//go:build !windows

package procio

import (
	"os"

	"golang.org/x/sys/unix"
)

// ReadInputMode uses the PTY master to inspect the slave's line discipline.
func ReadInputMode(tty *os.File) *InputMode {
	if tty == nil {
		return nil
	}
	flags, err := unix.IoctlGetTermios(int(tty.Fd()), termiosGetRequest)
	if err != nil {
		return nil
	}
	return &InputMode{
		Echo: flags.Lflag&unix.ECHO != 0, Canonical: flags.Lflag&unix.ICANON != 0,
		Signals: flags.Lflag&unix.ISIG != 0,
	}
}
