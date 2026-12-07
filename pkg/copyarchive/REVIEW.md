# Copy review notes

- Pin the selected root after resolving its caller-selected ancestors; reject
  descendant destination symlinks with rooted operations. Rejecting every
  symlink from the volume root breaks macOS /tmp and /var and symlinked homes.
- A copy-mode content write must enforce or explicitly refuse ordinary write
  preconditions before any mutation. Never silently ignore ifExists, ifMissing
  or ifVersion when switching publication implementations.
- Check decoded parent member types before opening a destination. Hard links
  must refer to an earlier regular member and match its published identity.
  Inspect the temporary link before renaming it over the destination.
- Keep the link profile marker ahead of the root. An older importer must
  reject it before publishing entries, even when the first link comes late.
