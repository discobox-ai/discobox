# Database lifecycle

[New](database.go) opens GORM handles through `gormdb`. Read-only tools use
this entry point against a live server. Schema changes, page reclamation and
background maintenance belong to the server lifecycle. `Close` must stop
maintenance before releasing connections.

SQLite normally has one writer and separate readers. PostgreSQL may use a
replica for ordinary reads. `CurrentRead` sees committed writes without
queueing behind SQLite's writer. For read-modify-write use the transaction
handle throughout. See [store rules](../store/DESIGN.md).

## Schema upgrades

[Migrate](database.go) coordinates model schema, data conversions and
framework tables. Explicit steps handle dependencies that model migration
cannot infer, including backfills before constraints and removal of obsolete
indexes. Rolling upgrades can leave old code active against the new schema.
The [startup lock](../cluster/DESIGN.md) serializes starts, not all database use.

Normalize legacy SQLite timestamps before comparisons. Run raw state changes
before event backfill. Upgrades requiring decryption belong after the
keyring is available. Keep the SQLite writer free for steps that start their
own transaction.

## Moving to PostgreSQL

[MoveToPostgres](move.go) migrates a snapshot under the caller's offline
lock, leaving the source unchanged. The target must be empty unless replacement
was explicitly requested. One target transaction prepares the schema, copies
rows in dependency order, advances sequences, compares counts and runs the
caller's sealed-value checks. A failure rolls back the target changes.

Copy physical columns to preserve zero values and retained history that model
hooks or defaults could change. Schema edits need coverage in
`TestMoveCarriesEveryTableAndColumn` on real PostgreSQL.
