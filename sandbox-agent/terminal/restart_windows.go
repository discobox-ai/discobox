package terminal

import "io/fs"

// rootOwned trusts the file: a Windows box has no rex to restore with it.
func rootOwned(fs.FileInfo) bool { return true }
