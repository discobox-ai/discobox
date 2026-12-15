# Copy archive

The CLI and default-user files helper use this overwrite-copy format. The
durable restore format lives in `sandboxtree`. See ADRs 26-11-04-684 and
26-11-24-116.

- The `DISCOBOX-COPY-LINKS` marker is a zero-byte tar member of type `D`.
  It comes before the `files/` directory and makes a legacy importer fail
  before publishing an entry. Imports also read legacy regular-file and
  directory archives. Exports to clients that omit `links=true` use the
  legacy profile for regular directories and fail with an upgrade message
  when a link would be required. New clients require the link profile on
  downloads and relays before they open a destination.
- Only the explicitly selected source link is resolved. The exporter pins
  each directory and reads descendant symbolic links as text. Repeated file
  identities become hard links to the first regular archive member.
- Symbolic link targets are nonempty UTF-8 text up to 4096 bytes with no
  NULs. The importer never resolves them. Hard links name earlier regular
  members in the archive and are published only when their inode matches
  the file the importer wrote. Receivers without hard link support copy the
  earlier member's content through a checked file descriptor. Hard links
  bind pinned source and destination directories.
- Windows links include their file or directory kind in a PAX record. Windows
  reports untyped links as skipped because it needs the kind to create them. Its importer
  creates the reparse point relative to a directory handle, using the target
  text directly instead of probing its destination.
- The importer validates decoded names, rejects collisions and requires
  each parent to be an earlier directory member. Windows rejects colons in
  path components. Other platforms allow names such as `x:y.txt`. Destination
  directories are pinned and checked for replacement. Files and links publish
  through rooted rename. Archive files and links can replace earlier links
  at the same name. A destination directory link is a type conflict.
- Special source files produce zero-byte `skipped/<path>` members covered
  by `SHA256SUMS`. A receiver without symlink support reports the skipped
  name the same way. The CLI reads skipped paths from local import or the
  destination agent's import result and prints them on stderr.
- Entry count, depth, name length and aggregate metadata are bounded.
  `tarsums` verifies the closing manifest and the importer consumes the
  complete body. Completed entries remain after a failed batch. Temporary
  entries are removed. An exporter that fails between entries can send a
  bounded error member so streaming readers receive the source diagnostic.
- Without preservation, existing regular-file modes remain and new modes
  are masked by the receiver's umask. With preservation, the importer
  applies ordinary modes and access and modification times, finalizing
  directories after children. It applies no metadata to links.
