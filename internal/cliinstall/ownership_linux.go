package cliinstall

import (
	"errors"

	"golang.org/x/sys/unix"
)

// posixACLFilesystems are the local filesystems whose only ACLs are POSIX
// ACLs, which system.posix_acl_access reports. On others, such as NFS and
// CIFS, an ACL can grant write without that attribute. install.sh's
// posix_acl_fs allows the same types.
var posixACLFilesystems = map[int64]bool{
	unix.EXT4_SUPER_MAGIC:      true, // ext2/3/4
	unix.XFS_SUPER_MAGIC:       true,
	unix.BTRFS_SUPER_MAGIC:     true,
	unix.TMPFS_MAGIC:           true,
	unix.F2FS_SUPER_MAGIC:      true,
	0x2fc12fc1:                 true, // zfs
	unix.OVERLAYFS_SUPER_MAGIC: true,
}

// noAccessACL reports whether path is known to have no ACL. With one, the
// group bits of its mode are the ACL mask, which covers other accounts named
// in the ACL, not the permissions of the owning group alone. On a filesystem
// whose only ACLs are POSIX ACLs, path has none when it has no access ACL
// (ENODATA) or the mount has them turned off (ENOTSUP). Elsewhere ENOTSUP
// proves nothing.
func noAccessACL(path string) bool {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil || !posixACLFilesystems[fs.Type] {
		return false
	}
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	return errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP)
}
