package gitcache

import "os/exec"

// stopGently on Windows, where the pool agent never runs a cache, leaves the
// context's kill as it is; it exists so the tree type-checks there.
func stopGently(cmd *exec.Cmd) {
	cmd.WaitDelay = gitStopGrace
}
