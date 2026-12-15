# installer review notes

- When `install.sh` or `install.ps1` starts reading another environment
  variable to decide how its output looks (color, symbols, width), add it to
  `terminalVars` in `installer_test.go`. Otherwise the caller's value leaks
  into every test case that leaves it unset, and a case stops being the
  terminal it describes (#2464: `COLORTERM`, `LC_ALL`, `COLUMNS`).
