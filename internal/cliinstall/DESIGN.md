# CLI install manager

The stamped shell script passes the verified release to the downloaded CLI's
private installer entry point. The CLI and `admin uninstall` share the on-disk
contract (ADR 26-11-19-774).

- Install roots are `~/.local/share/discobox` and `/usr/local/lib/discobox`.
  `bin/discobox` links to the active binary under `versions/<tag>`. The
  optional command in an external bin directory points to that stable link.
- The manifest records version digests and activation order, external
  command paths, and the exact shell profile additions. A per-root OS-backed
  lock serializes updates. Keep the lock file so another process always locks
  the same inode. Record intent before publishing an owned file or link. The
  pending release stays separate from activation history until the inner
  link points to it. On retry, the inner link shows whether it activated.
  Recover staged writes beside their recorded targets.
- The bootstrap runs from a private directory on the installation
  filesystem. The script checks its ancestry and verifies the copied
  executable against the stamp. Activation uses durable same-filesystem
  rename. Keep up to three releases in total, pruned in activation order.
  Verify installed bytes before reusing or pruning a version. Recognize a
  legacy binary by its Go command identity.
- One trust rule: owned by the user (or root, for an ancestor) and writable
  by no other account, a sticky ancestor aside. The script applies it to the
  install root and its ancestors; the CLI (`trustedPath`) to those and the
  manifest, release directories, bin directory and profiles. Group write is
  allowed when the group is the user's private group (umask 0002 systems),
  the exception Debian's OpenSSH `StrictModes` makes: named after the user,
  with no other member and no other account's primary group, and with no ACL
  (whose mask the group bits would show). That is Linux only, on local
  filesystems whose ACLs are all POSIX ACLs; macOS users share `staff`. Both
  read `/etc/passwd` and `/etc/group` directly, since NSS cannot list every
  member; NIS compat entries refuse. Change both checks together.
- User PATH edits require consent from the controlling terminal. Record
  resolved profile paths and any separator added at the end of the original
  file. Uninstall previews the manifest, then checks it again under the lock
  and removes only the links, binaries and blocks it still recognizes.
