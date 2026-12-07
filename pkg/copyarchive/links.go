package copyarchive

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"syscall"
)

func replaceable(info fs.FileInfo, link bool) bool {
	return info.Mode().IsRegular() || (link && info.Mode()&fs.ModeSymlink != 0)
}

func publish(ctx context.Context, root *os.Root, temporary, name string, link bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err == nil && !replaceable(info, link) {
		return fmt.Errorf("destination %q is a directory or special file", name)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return root.Rename(temporary, name)
}

func writeSymlink(ctx context.Context, root *os.Root, name, target, kind string) (bool, error) {
	if err := linkTarget(target); err != nil {
		return false, err
	}
	temporary := ".discobox-copy-" + rand.Text()
	if err := makeSymlink(root, target, temporary, kind); err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) || platformLinkUnsupported(err) {
			return true, nil
		}
		return false, err
	}
	defer func() { _ = root.Remove(temporary) }()
	return false, publish(ctx, root, temporary, name, true)
}

func writeHardlink(ctx context.Context, root, dest *os.Root, name, target string, expected fs.FileInfo, preserve bool) error {
	parent, err := openRelativeDirectory(root, path.Dir(target))
	if err != nil {
		return err
	}
	defer parent.Close()
	base := path.Base(target)
	temporary := ".discobox-copy-" + rand.Text()
	if err := makeHardlink(parent, base, dest, temporary); err == nil {
		defer func() { _ = dest.Remove(temporary) }()
		linked, err := dest.Lstat(temporary)
		if err != nil || !linked.Mode().IsRegular() || !os.SameFile(linked, expected) {
			return fmt.Errorf("hard link target %q changed during copy", target)
		}
		return publish(ctx, dest, temporary, name, true)
	} else if !hardlinkUnsupported(err) {
		return err
	}
	f, err := parent.OpenFile(base, metadataFlags(), 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		return fmt.Errorf("hard link target %q changed during copy", target)
	}
	_, err = WriteFile(ctx, dest, name, f, Info(info), preserve, true)
	return err
}

func hardlinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) || platformLinkUnsupported(err)
}
