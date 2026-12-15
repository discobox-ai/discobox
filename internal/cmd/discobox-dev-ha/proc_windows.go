package main

import (
	"os/exec"
	"syscall"
)

// dev:ha does not run on Windows (main says so before starting anything);
// these keep the package building there.

func ownProcessGroup(*exec.Cmd) {}

func signalGroup(cmd *exec.Cmd, _ syscall.Signal) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
