package gitcache

import "os/exec"

// asFetchGroup on Windows, where the pool agent never runs a cache, does
// nothing.
func asFetchGroup(*exec.Cmd) {}

// stopGently on Windows, where the pool agent never runs a cache, leaves the
// context's kill as it is; it exists so the tree type-checks there.
func stopGently(cmd *exec.Cmd) {
	cmd.WaitDelay = gitStopGrace
}
