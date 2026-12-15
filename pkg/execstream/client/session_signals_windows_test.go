//go:build windows

package client

import "os"

// Windows has no job-control, hangup or user signals, so the fake console
// recognizes none of them and the tests that need one do not build here.
var (
	testSuspendSignal os.Signal
	testHangupSignal  os.Signal
	testUnnamedSignal os.Signal
)
