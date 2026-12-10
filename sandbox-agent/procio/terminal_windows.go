package procio

import (
	"errors"
	"os"
	"os/exec"
)

// startOnTerminal has no Windows counterpart: a console is not a terminal a
// process can be given as its controlling one.
func startOnTerminal(*exec.Cmd, *os.File) (*Process, error) {
	return nil, errors.New("starting a process on a held terminal is not supported on Windows")
}
