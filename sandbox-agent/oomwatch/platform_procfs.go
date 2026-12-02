//go:build !darwin

package oomwatch

// New is Linux's: cgroup v2 and the kernel log. Every non-darwin build takes
// it, as with the rest of the agent's observation; where no sandbox runs it
// finds nothing to read.
func New(cfg Config) *Watcher {
	return newWatcher(cfg)
}
