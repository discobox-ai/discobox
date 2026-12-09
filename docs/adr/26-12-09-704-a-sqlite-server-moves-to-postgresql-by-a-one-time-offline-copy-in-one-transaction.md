# 26-12-09-704 — A SQLite server moves to PostgreSQL by a one-time offline copy in one transaction

- **Status**: Accepted with the pull request that implements it
- **Date**: 2026-12-09

## Context

The server runs on a SQLite file under `dataDir` by default, or on
PostgreSQL through `databaseDsn` (`server/internal/config/config.go`). Both
go through gorm and the same schema code, `database.DB.Migrate`
(`server/internal/database`). Nothing moves an existing server's data from
one to the other, so an operator who started on SQLite, as every laptop
install does, and wants PostgreSQL (the container image, or HA) starts over
and loses boxes, pools, providers, secrets, harnesses, events and
transcripts.

What a move must keep:

- Sealed values: provider credentials (ADR 26-10-31-694), secrets under a
  project's data key wrapped by the encryption provider (ADR 26-11-02-902),
  and the server's iroh key (ADR 26-11-24-664), SSH host key
  (ADR 26-12-01-961) and pool-agent issuer key, in `server_state`.
- Events and their sequences (ADR 26-10-29-316), skills (ADR 26-12-02-624),
  and every ID and timestamp as stored. Transcripts (ADR 0028) are kept in
  each box's own database, not the server's, so a move leaves them where
  they are.
- The one-server-per-data-directory lock (ADR 0019).

The owner (2026-12-08): "a maintained migration path from sqlite to postgres.
This can be a one time command you run from the CLI."

## Decision

1. **A CLI command runs an offline server subcommand.**
   `discobox admin server migrate-database --to postgres://… [--replace]`
   resolves the server this CLI runs, asks it `--version --capabilities` for
   `migrate-database-v1`, and runs `discobox-server migrate-database
   [--replace]` with the target DSN in `DISCOBOX_MIGRATE_DATABASE_TO`. It is
   the shape offline uninstall teardown already has (ADR 26-12-02-918): the
   server owns the schema, the models and the encryption, so it does the
   work; the CLI only finds it. The capability is asked first because a
   server from before takes an unknown argument as a request to serve. The
   DSN travels in the environment, not the server's arguments, and its
   password can be left to `PGPASSWORD`. The subcommand reads the server's
   configuration as the server does, so it moves the database the server
   would open and seals with the provider the server would use. A container
   runs the subcommand directly.

2. **Offline, under the data directory's lock.** The subcommand takes the
   lock the server takes, without evicting an incumbent, and holds it to the
   end: it refuses while a server runs, and no server starts on the data
   directory while it copies. It refuses a server whose database is not the
   SQLite file.

3. **The SQLite file is only read; a snapshot is migrated.** `VACUUM INTO`,
   through a read-only connection, writes a consistent snapshot to a scratch
   directory in the data directory, removed afterwards. `Migrate` brings the
   snapshot to this release's schema, so a file any release wrote moves,
   whether or not this release's server has started on it, and the file
   itself is never written.

4. **One PostgreSQL transaction, committed only when it is checked.** On the
   target, in one transaction:
   - a schema holding any table is refused, or with `--replace` every table
     in it is dropped;
   - `Migrate` makes the schema, as a server's start on an empty database
     does, and `TRUNCATE` clears what its steps wrote (firing no row
     trigger, so `child_authority_versions` is not advanced);
   - every table is copied in foreign-key order, read from the snapshot's
     own tables and columns and converted only in type (an integer boolean to
     a boolean, a stored time to the same instant); text, JSON and sealed
     bytes are copied byte for byte, and IDs, sequences and watermarks as
     they are. A time keeps its instant to the microsecond, PostgreSQL's
     precision; a server on PostgreSQL never stores finer;
   - a sequence a column draws from is advanced past the copied values;
   - each table's row count is compared, source against target;
   - the configured encryption provider opens, through the target's own
     `encryption_keys`, every value the store keeps sealed
     (`store.CheckSealed`) and the three server keys, each checked by the
     package that owns it, writing nothing. A value stored in the clear, as
     a server with no provider keeps it, is counted and reported apart.

   PostgreSQL's DDL is transactional, so anything failing rolls back all of
   it, `Migrate` included: the target is as it was, empty or with what
   `--replace` would have dropped. The counts and the check run before the
   commit, so success is reported only for a copy the server can open.

5. **Every table and column, strictly.** A table on one side only, or a
   column only the target has, fails the move: both schemas came from this
   release's `Migrate`, so a difference is a bug. A column only the snapshot
   has is one no model declares that an upgrade left in place — a retired
   column from before its release dropped what it retired, or one kept for
   its history (`sandboxes.applied_commits`). It is added to the target in
   the type SQLite's affinity names, text where that is numeric, and moves
   with its rows, since the move cannot tell which of them anyone still
   wants.

6. **Switching over is the operator's.** The command prints each table's
   counts and the `databaseDsn`/`databaseDriver` settings, with any password
   in the DSN hidden and said to be, and that a password given as
   `PGPASSWORD` is the server's to have too; it writes no configuration. The encryption settings stay as they are. The SQLite file
   stays where it is as the rollback: removing the two settings runs the
   server on it again, without what was written to PostgreSQL since.

7. **Maintained by a test on a real PostgreSQL.** A test migrates a SQLite
   database, writes a row into every table with every column set, moves it,
   and compares every value on the target, rendered without the move's own
   conversion; it also moves a release's schema
   (`testdata/releases`), and checks a failed or refused move leaves the
   target as it was. CI runs it against a real PostgreSQL that
   `task test:postgres` starts, as it does in a terminal. A new table or column the move cannot carry, or a
   value it rewrites, fails it, so every schema change keeps the command
   working.

## Alternatives rejected

- **Copy through the models** (`Find` into each model, `Create` on the
  target). gorm's create skips a zero value whose column has a default and
  writes the default instead, runs hooks, and upserts associations, so rows
  would be rewritten; a column no model declares would be lost; and the copy
  would need an entry per model kept in step by hand. A copy by the tables'
  own columns has none of this, and the test pins it.
- **Migrate the SQLite file in place first, or require this release to have
  started on it.** It writes the file that is the rollback, and makes the
  operator start a server they are about to move off. The snapshot costs a
  second copy of the file on the data directory's disk for the length of the
  command.
- **Drop the target's tables on failure** instead of one transaction. A crash
  mid-copy would leave a half-made target, and `--replace` would lose what it
  replaced even when the copy failed.
- **`pg_dump`/`pgloader` or a SQL dump.** A tool to install, and one that
  knows neither the schema `Migrate` makes nor the encryption check; a dump
  of SQLite's own SQL does not load into PostgreSQL's types.
- **The server migrates itself at start when `databaseDsn` changes.** Start
  is when a running server may be serving; a copy of a large database there
  makes start slow and its failure a failed start, and the server cannot tell
  a new empty database it should fill from one it should start fresh on.
- **Disabling triggers or deferring constraints** for the copy. Disabling
  every trigger needs a superuser, and gorm's foreign keys are not
  deferrable; foreign-key order and `TRUNCATE` need neither, and no row
  trigger fires on insert.
- **Write the configuration file.** The setting may live in the
  environment, a container's, or a configuration management tool's; printing
  it leaves the switch, and its timing, to the operator.

## Consequences

- An operator moves a SQLite server to PostgreSQL in one command, and runs
  either again by setting or removing two settings.
- The command needs free disk in the data directory for the snapshot, and
  the encryption provider reachable, as the server's start does.
- A table with a foreign key to itself, or a cycle of them, fails the move;
  no model declares one. Declaring one means ordering its rows too.
- Only SQLite to PostgreSQL: nothing moves PostgreSQL back to SQLite, or
  between PostgreSQL databases.
