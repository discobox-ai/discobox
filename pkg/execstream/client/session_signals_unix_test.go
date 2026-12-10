//go:build !windows

package client

import (
	"os"
	"syscall"
)

// testSuspendSignal, testHangupSignal and testUnnamedSignal are the signals the
// fake console recognizes and ignores. They are platform-specific: Windows has
// none of them.
var (
	testSuspendSignal os.Signal = syscall.SIGTSTP
	testHangupSignal  os.Signal = syscall.SIGHUP
	testUnnamedSignal os.Signal = syscall.SIGUSR1
)
