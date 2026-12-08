//go:build linux || darwin

package cliinstall

import (
	"errors"
	"fmt"
	"iter"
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
		perm := info.Mode().Perm()
		// Under umask 0002 a user's own directories and files are
		// group-writable; that group is no other account when it is the
		// user's private group and no ACL widens the group bits.
		if perm&0o022 == 0o020 && owner == uid && privateGroup(uid, stat.Gid) && noAccessACL(path) {
			perm &^= 0o020
		}
		if (owner != uid && (owner != 0 || (first && private))) ||
			info.Mode()&os.ModeSymlink != 0 ||
			(perm&0o022 != 0 && !stickyParent) {
			return fmt.Errorf("%s is writable or replaceable by another account", path)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// privateGroup reports whether gid is uid's user private group, the group
// Debian, Ubuntu and Fedora create with each user and pair with umask 0002:
// it has the user's name, lists no other member, and is no other account's
// primary group. Like install.sh's private_group, it reads the local account
// files rather than NSS, which cannot list every member of a group; a group
// it cannot see there, or files that defer to NIS, are not private.
func privateGroup(uid, gid uint32) bool {
	passwd, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return false
	}
	group, err := os.ReadFile("/etc/group")
	if err != nil {
		return false
	}
	return isPrivateGroup(string(passwd), string(group), uid, gid)
}

func isPrivateGroup(passwd, group string, uid, gid uint32) bool {
	names := map[string]bool{}
	for fields := range accountLines(passwd) {
		if fields == nil {
			return false
		}
		if len(fields) < 4 {
			continue
		}
		if fields[2] == strconv.FormatUint(uint64(uid), 10) {
			names[fields[0]] = true
		} else if fields[3] == strconv.FormatUint(uint64(gid), 10) {
			return false
		}
	}
	found := false
	for fields := range accountLines(group) {
		if fields == nil {
			return false
		}
		if len(fields) < 4 || fields[2] != strconv.FormatUint(uint64(gid), 10) {
			continue
		}
		if !names[fields[0]] {
			return false
		}
		for _, member := range strings.Split(fields[3], ",") {
			if member != "" && !names[member] {
				return false
			}
		}
		found = true
	}
	return found
}

// accountLines yields each entry of an account file split into its fields,
// skipping blank and comment lines. It yields nil for an NIS compat entry
// ("+" or "-"), which means the file does not list every account.
func accountLines(text string) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		for line := range strings.Lines(text) {
			line = strings.TrimRight(line, "\r\n")
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			var fields []string
			if !strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "-") {
				fields = strings.Split(line, ":")
			}
			if !yield(fields) {
				return
			}
		}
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
