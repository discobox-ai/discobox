# Copy review

- Keep the profile marker first. Exercise both old and new readers with
  a link late in the stream and a truncated final member.
- Resolve selected ancestors such as macOS `/tmp`, then pin directories.
  Reject traversal through descendant symlinks. Replacing a leaf link
  by rooted rename is distinct from following it. See [archive tests](archive_test.go).
- Validate decoded names, collisions and parent types before publishing.
  Verify the temporary hard link or fallback descriptor against the
  earlier file. Include existing destinations with different modes.
- Before switching the files API to copy publication, enforce or explicitly
  refuse `ifExists`, `ifMissing` and `ifVersion` before mutation.
