# Installer review

- Check script parity for platform checks before handoff, option and
  environment precedence, channel selection and delegated version mismatch.
  Keep channel semantics aligned with the site and Homebrew releases.
- Exercise both scripts against the [fake sources](installer_test.go).
  Include a malformed release list, interrupted transfer, ignored range,
  wrong digest and a failed optional stage.
- Keep the entry call last so a truncated script cannot begin installation.
  Avoid exiting the caller's PowerShell session. Preserve ASCII encoding,
  Windows PowerShell 5.1 compatibility and POSIX sh with BSD tools.
- Add new display-related environment variables to `terminalVars` so
  tests cannot inherit terminal settings. Regenerate the logo from the
  console data. Check any new leftover files against uninstall cleanup.
