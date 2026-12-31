# CLI installation

The [release script](../../pkg/installer/install.sh) verifies and launches
a private copy of the CLI on the installation filesystem. The CLI owns
durable installation and removal. External commands point to the stable
`bin/discobox` link, which selects a release under `versions/`.

## Interrupted activation

Install and uninstall share a per-root lock and manifest. Keep the lock
file in place so competing processes lock the same inode. Record intent
before publishing owned files or links. Stage beside the destination and
rename on the same filesystem.

A pending release enters activation history only after the inner link
points to it. On retry that link resolves an interruption between link
publication and manifest update. Verify installed bytes before reuse or
pruning. Prune by activation order so a rollback remains meaningful.

## Removal

The manifest can name files outside the install root, including commands
and shell profiles. Validate ownership and ancestry before trusting it.
A user PATH edit needs terminal consent. Record the resolved path, inserted
block and any separator so removal preserves unrelated text. Revalidate
the uninstall preview under the lock and remove only recognized content.
