//go:build unix

package tarlinks

import (
	"os"
	"syscall"
)

func linkedInode(_ *os.File, info os.FileInfo) (inode, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink < 2 {
		return inode{}, false
	}
	return inode{device: uint64(stat.Dev), number: uint64(stat.Ino)}, true //nolint:unconvert,nolintlint // Field widths vary across Unix.
}
