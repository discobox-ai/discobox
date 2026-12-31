# CLI installation review

- Keep [trustedPath](ownership_unix.go) and the shell bootstrap's
  [prepare_bootstrap](../../pkg/installer/install.sh) in agreement. Exercise
  both through [installer tests](../../pkg/installer/installer_test.go).
- Allow group write only after proving a private local group and the
  absence of an access ACL. Group mode bits can represent an ACL mask
  covering other accounts. Check [Linux filesystem support](ownership_linux.go)
  first. An unsupported POSIX ACL query on a network filesystem says
  nothing about other ACL mechanisms.
- Check retry after interrupted activation and uninstall after a user edits
  the shell profile. Both must preserve unowned files and text.
