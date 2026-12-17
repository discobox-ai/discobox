//go:build !windows

package terminal

import (
	"io/fs"
	"syscall"
)

// rootOwned reports whether only root can write the file info describes.
func rootOwned(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && info.Mode().Perm()&0o022 == 0
}
