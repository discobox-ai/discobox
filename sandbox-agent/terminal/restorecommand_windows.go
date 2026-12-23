package terminal

import "os"

// killCommandTree stops the command. A Windows sandbox has no harness whose
// bundle declares one yet.
func killCommandTree(process *os.Process) error {
	return process.Kill()
}
