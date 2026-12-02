//go:build !windows

package sourceconverge

import (
	"io/fs"
	"os"
	"syscall"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// fileOwner is the uid and gid that own a file.
func fileOwner(info fs.FileInfo) (uid, gid int64, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int64(stat.Uid), int64(stat.Gid), true
}

// chownTo gives one file the checkout owner's ids.
func chownTo(path string, owner *execs.User) error {
	if owner.UID == nil || owner.GID == nil {
		return nil
	}
	return os.Lchown(path, int(*owner.UID), int(*owner.GID))
}

// chownInRoot gives one file inside root the checkout owner's ids, without
// following a link out of it.
func chownInRoot(root *os.Root, name string, owner *execs.User) error {
	if owner.UID == nil || owner.GID == nil {
		return nil
	}
	return root.Lchown(name, int(*owner.UID), int(*owner.GID))
}

// openReport opens a file the box can replace without waiting on it or
// following it: a FIFO opens at once and fails the caller's regular-file
// check, and a link is refused, whatever is swapped in between looks.
func openReport(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
}
