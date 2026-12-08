# CLI install manager review notes

- A rule that allows group write (the private-group allowance) must first
  prove the path has no ACL: on Linux the group bits of an entry with an ACL
  are its mask, which covers every account the ACL names. Refusing on group
  or other write needs no such check; allowing it does.
- Proof of no ACL is a filesystem that keeps only POSIX ACLs (the statfs
  allowlist) answering `ENODATA` for `system.posix_acl_access`, or `ENOTSUP`
  when the mount has ACLs off. Off the allowlist `ENOTSUP` is not proof:
  NFSv4 and CIFS answer it while holding ACLs of their own, which `ls` may not
  mark with `+` either.
- `trustedPath` and `install.sh`'s `prepare_bootstrap` are one rule in two
  languages, filesystem allowlist and platform included. A change to what one
  accepts changes the other in the same commit, with a test in
  `pkg/installer` that runs the real script and CLI.
