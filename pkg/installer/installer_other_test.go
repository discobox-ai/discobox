//go:build !linux

package installer

import "testing"

// ownGroupWrite is false off Linux: the installer allows a private group's
// write on Linux only.
func ownGroupWrite(*testing.T, string) bool { return false }
