//go:build linux || darwin

package cliinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The manifest can name external files. Only trust a manifest tree that
// cannot be replaced by another account, including when uninstall runs as root.
func trustedPath(path string, private bool) error {
	uid := uint32(os.Geteuid())
	for first := true; ; first = false {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("cannot determine owner of %s", path)
		}
		owner := stat.Uid
		stickyParent := !first && info.IsDir() && info.Mode()&os.ModeSticky != 0
		if (owner != uid && (owner != 0 || (first && private))) ||
			info.Mode()&os.ModeSymlink != 0 ||
			(info.Mode().Perm()&0o022 != 0 && !stickyParent) {
			return fmt.Errorf("%s is writable or replaceable by another account", path)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// A killed installer can leave its private executable bootstrap behind.
// While the shell PID exists it may still be preparing or running the helper.
func clearBootstraps(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), ".cli-bootstrap.")
		pidText, random, sep := strings.Cut(suffix, ".")
		if !ok || !sep || len(random) != 8 || !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 1 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if err := os.Remove(filepath.Join(dir, "discobox")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	return nil
}
