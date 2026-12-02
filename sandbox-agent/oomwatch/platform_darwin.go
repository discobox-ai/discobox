package oomwatch

// New is darwin's: a macOS sandbox has no cgroups and no kernel log to read a
// kill from, so it records none.
func New(Config) *Watcher {
	return nil
}
