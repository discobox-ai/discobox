//go:build !linux && !windows

package procio

// foregroundGroupOf reports no group: a program is started on a borrowed
// terminal only by a rex launcher, which is Linux's.
func foregroundGroupOf(int) int { return 0 }
