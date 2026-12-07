//go:build !unix && !windows

package tarlinks

import "os"

func linkedInode(*os.File, os.FileInfo) (inode, bool) { return inode{}, false }
