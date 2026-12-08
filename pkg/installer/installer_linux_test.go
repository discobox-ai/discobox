package installer

import (
	"encoding/binary"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// An ACL naming another account shows as group write in ls, followed by a
// +. The script must refuse it even when the owning group is the user's
// private group.
func TestShellRefusesACLOnPrivateGroupDataDir(t *testing.T) {
	requireShell(t)
	if os.Geteuid() == 0 {
		t.Skip("the default user install requires a non-root user")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !ownGroupWrite(t, home) {
		t.Skip("group write is not the user's own here")
	}
	share := filepath.Join(home, ".local", "share")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	// user:65534:rwx, as setfacl would write it.
	const undefined = 0xffffffff
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][3]uint32{{0x01, 7, undefined}, {0x02, 7, 65534}, {0x04, 5, undefined}, {0x10, 7, undefined}, {0x20, 5, undefined}} {
		acl = binary.LittleEndian.AppendUint16(acl, uint16(e[0]))
		acl = binary.LittleEndian.AppendUint16(acl, uint16(e[1]))
		acl = binary.LittleEndian.AppendUint32(acl, e[2])
	}
	if err := unix.Lsetxattr(share, "system.posix_acl_access", acl, 0); err != nil {
		t.Skipf("cannot set an ACL here: %v", err)
	}
	s := newServer(t, ladder)
	cmd := exec.CommandContext(t.Context(), "sh", s.script(t, "v1.2.1-main.42.gbbbbbbb", ShellName)) //nolint:gosec // Runs the test-stamped script.
	cmd.Env = append(append(clean(), s.env()...), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), share+" is writable by another account") {
		t.Fatalf("install under a ~/.local/share with an ACL: %v\n%s", err, out)
	}
}

// ownGroupWrite reports whether the installer takes group write under dir as
// the user's own: dir is on a filesystem whose ACLs ls shows, and the user's
// primary group is their private group, named after them in /etc/group, with
// no other member there, and no other /etc/passwd account's primary group.
func ownGroupWrite(t *testing.T, dir string) bool {
	t.Helper()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return false
	}
	switch fs.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC,
		unix.F2FS_SUPER_MAGIC, 0x2fc12fc1, unix.OVERLAYFS_SUPER_MAGIC:
	default:
		return false
	}
	me, err := user.Current()
	if err != nil {
		return false
	}
	passwd, err1 := os.ReadFile("/etc/passwd")
	group, err2 := os.ReadFile("/etc/group")
	if err1 != nil || err2 != nil {
		return false
	}
	for line := range strings.Lines(string(passwd)) {
		f := strings.Split(strings.TrimSpace(line), ":")
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") ||
			len(f) >= 4 && f[3] == me.Gid && f[2] != me.Uid {
			return false
		}
	}
	found := false
	for line := range strings.Lines(string(group)) {
		f := strings.Split(strings.TrimSpace(line), ":")
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			return false
		}
		if len(f) < 4 || f[2] != me.Gid {
			continue
		}
		if f[0] != me.Username || (f[3] != "" && f[3] != me.Username) {
			return false
		}
		found = true
	}
	return found
}
