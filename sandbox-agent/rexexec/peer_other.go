//go:build !linux

package rexexec

import (
	"errors"
	"net"
)

// errNotLinux is rex's runtime asked of a platform it does not run on: rex
// runs as a box's headless server on Linux alone (ADR 26-12-08-817 §8).
var errNotLinux = errors.New("rex runs execs on Linux only")

func peerPID(net.Conn) (int, error) { return 0, errNotLinux }

func inUnitGroup(string) func(int) bool { return func(int) bool { return false } }
