//go:build !windows

package separateaccount

// current is an identity the check never refuses: only Windows runs an
// elevated process as another account with a profile of its own.
func current() identity { return identity{} }
