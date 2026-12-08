package cliinstall

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// setUserACL gives the account uid rwx on path with a POSIX access ACL,
// written as the system.posix_acl_access attribute setfacl would write.
func setUserACL(t *testing.T, path string, uid uint32) {
	t.Helper()
	const undefined = 0xffffffff
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 7, undefined}, {0x02, 7, uid}, {0x04, 5, undefined}, {0x10, 7, undefined}, {0x20, 5, undefined}} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	if err := unix.Lsetxattr(path, "system.posix_acl_access", acl, 0); err != nil {
		t.Skipf("cannot set an ACL here: %v", err)
	}
}

// An ACL naming another account shows as group write in the mode. Even with
// the user's private group as the owning group, that is not the user's own.
func TestTrustedPathRefusesACL(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := trustedPath(dir, true); err != nil {
		t.Skipf("the temporary directory is not trusted: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !privateGroup(uint32(os.Geteuid()), info.Sys().(*syscall.Stat_t).Gid) {
		t.Skip("the user's group is not a private group here")
	}
	if !noAccessACL(dir) {
		t.Fatal("a new directory reports an ACL")
	}
	setUserACL(t, dir, 65534)
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o775 {
		t.Fatalf("mode with the ACL = %v, %v; want the mask's group write", info.Mode(), err)
	}
	if noAccessACL(dir) {
		t.Fatal("the ACL was not seen")
	}
	if err := trustedPath(dir, true); err == nil {
		t.Fatal("trusted a directory another account can write to through an ACL")
	}
}
