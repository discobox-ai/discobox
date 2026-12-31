# Copy archives

The CLI and files helper merge a tree into an existing destination.
[Import](archive.go) publishes completed entries individually. A failed
batch can leave earlier entries in place. Use [sandboxtree](../sandboxtree)
for durable sandbox restore.

## Compatibility

The link-capable profile starts with a zero-length `DISCOBOX-COPY-LINKS`
tar member of type `D` before `files/`. Older readers reject it before
publishing anything. Import also accepts legacy regular files and directories.
A legacy export encounters an error if a link is required. The link profile
can report skipped special files and source errors inside the stream.

## Filesystem semantics

The caller can select a source through a symlink. Descendant symlinks
travel as text, including broken and external targets. Windows needs a
file or directory kind and reports untyped symlinks as skipped.

A hard link names an earlier regular member. Check its published identity
before renaming the temporary link. When linking is unsupported the receiver
can copy from a checked descriptor instead. See [link publication](links.go).

Without preservation, writing a regular file over another regular file
keeps its permission bits. Creation is subject to the receiver's umask.
A real hard link shares the target inode and mode, even when it replaces
a file with different permissions. Preservation applies ordinary modes
and timestamps to files and finalizes directories after their children.
