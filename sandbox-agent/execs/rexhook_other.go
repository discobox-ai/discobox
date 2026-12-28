//go:build !linux

package execs

// RestorableShell is false off Linux, where no rex restores.
func RestorableShell(string) bool { return false }
