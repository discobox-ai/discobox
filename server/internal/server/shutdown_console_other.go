//go:build !windows

package server

// watchConsoleEvents has nothing to watch off Windows: a signal is the whole
// story there.
func watchConsoleEvents() func() string {
	return func() string { return "" }
}
