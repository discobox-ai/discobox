//go:build linux || darwin

package copyarchive

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func readFlags() int     { return os.O_RDONLY | unix.O_NONBLOCK }
func metadataFlags() int { return os.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK }

func specialSource(info fs.FileInfo) bool {
	return !info.IsDir() && !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0
}

func platformLinkUnsupported(error) bool { return false }

func sourceLinkKind(fs.FileInfo) string { return "" }

func makeSymlink(root *os.Root, target, name, _ string) error {
	return root.Symlink(target, name)
}

func makeHardlink(source *os.Root, oldName string, destination *os.Root, newName string) error {
	from, err := source.Open(".")
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := destination.Open(".")
	if err != nil {
		return err
	}
	defer to.Close()
	return unix.Linkat(int(from.Fd()), oldName, int(to.Fd()), newName, 0)
}
