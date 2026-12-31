# Source reference review

- Exercise [round trips](sourceref_test.go) with an existing directory
  containing `@`, a shorthand that shadows a local checkout and different
  transports for one repository. Preserve the transport the user chose.
- Check repository-supplied text for invalid UTF-8, C1 controls and
  bidirectional overrides, including scp-like references. Tightening
  stored paths or normalized cache keys also needs an upgrade strategy.
