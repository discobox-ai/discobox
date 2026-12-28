//go:build !linux && !windows

package procio

// foregroundGroupOf reports no group: only a rex run's program is signaled by
// its PID, and rex is Linux's.
func foregroundGroupOf(int) int { return 0 }
