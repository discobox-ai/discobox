# Database Design

`internal/database` owns physical database connections and migrations. It should
not contain resource persistence logic; keep CRUD and resource transactions in
`internal/store`.

## Boundaries

```mermaid
flowchart LR
    server[internal/server] --> config[internal/config]
    server -- driver, DSN, read DSN, stall dump dir --> database[internal/database]
    server -. passes GORM handles .-> store[internal/store]
    secretdump[cmd/discobox-secret-dump] --> database
    database --> gormdb[discobox-ai/x gormdb]
    database --> model[internal/model]
    database -- "event backfill" --> store
```

- Use `gormdb` for opening write/read GORM pools.
- Use `model.AllModels()` from `internal/model` as the migration model list.
- Keep one application database/schema per server process.

## Database Connections

`New(Config)` passes the configured driver, DSN, and read DSN through to
`gormdb.Open` unchanged, with the one SQL logger both pools use, and returns a `DB` whose exported `Write`/`Read` GORM
handles are backed by pools it owns; `Close` releases them and is nil-safe.
Driver-specific connection setup belongs to `gormdb`, not here: for SQLite that means
WAL/foreign-key pragmas, a single-connection write pool, and a read-only read
pool (in-memory databases share the write pool); Postgres gets a separate read
pool only when a read DSN is set. Two things about an existing SQLite file wait
for its owner's upgrade, `Migrate` (below), though `gormdb` holds their code.
One is the file's `auto_vacuum` mode, which only a `VACUUM` changes. The other
is its stored times: `gormdb` binds every
SQLite time as UTC text, and SQLite compares times as text, so a time a
server stored in its own zone before that would compare by wall clock.
`Migrate` rewrites them with `gormdb`'s `Pools.RewriteTimesUTC` (below). The server passes the opened handles to
`internal/store`. `cmd/discobox-secret-dump` opens the same database the same
way, for reading.

The SQL logger is this package's, never a caller's: it logs a statement that
is slow (200ms) or fails, with its placeholders and never its bound values.
Rows hold key material and secrets, and with no encryption provider a sealed
value is only base64 of the plaintext, so a value in a log line is a leaked
key. GORM renders a `Scan` through its process-wide `RecorderParamsFilter`
instead of the logger's setting, so this package's `init` makes that drop the
values too. `gormdb`'s default logger and its own `init` do the same, but
the server still owns both: its rows are why the property matters, so it does
not rest on a library default.

A statement whose context ended before it finished is not logged as failed.
Its caller canceled it, or let its deadline pass, so nothing went wrong in the
database. A client hanging up on a sandbox listing is the common case. SQLite
reports a statement interrupted while it runs as `interrupted (9)`, an error
that does not wrap the context's, so the logger checks the context instead of
the error. A canceled statement that had already run past the slow threshold
is still logged as slow. GORM names the source line of a logged statement as
the first stack frame outside `gorm.io`. The logger wraps GORM's, so its
writer replaces that line with the first frame outside both GORM and the
wrapper, which is the code that ran the statement. The wrapper is this
package's because the logger is. `gormdb`'s default logger still logs
canceled statements as errors, and a change there would be a change to the
`x` module.

On SQLite, `DB` keeps the planner's statistics (`sqlite_stat1`), as SQLite
recommends: without them the planner treats every equality index as equally
selective, and on a single-project server picks the project index, which
matches every row. This is upkeep over the server's lifetime, not connection
setup, so it is here rather than in `gormdb`. The server calls `Maintain`
once, after `Migrate`: it runs `ANALYZE` then and hourly until `Close`, on
the write connection under `analysis_limit`, so it stays cheap, and logs how
long each hourly run took. A failure is logged, never fatal. `New` itself
writes nothing: a tool that only reads the database opens it the same way. A
connection reads statistics only when it loads the schema, so each analysis
closes the read pool's idle connections (not an in-memory database's, whose
one connection is the database); `gormdb` opens SQLite read connections
read-only from their DSN, so a replacement is read-only too. Postgres
analyzes itself. Turso is left out: its read pool is made query-only on its
one connection after opening, so a replacement connection would not be.

`Maintain` also checkpoints a SQLite file's WAL every 10 seconds
(`walCheckpoints`). Left to SQLite, the checkpoint runs inside whichever
commit takes the WAL past 1000 pages, on the one write connection, and the
log never shows it. Each timed checkpoint runs `wal_checkpoint(PASSIVE)` on
the write connection, so under ordinary load the WAL is copied before it
reaches 1000 pages and no request's commit does it. A checkpoint that takes
200ms or more is logged, with the frames it copied and how long it waited for
the connection. The read pool cannot checkpoint: it opens read-only. Writers
still wait behind a checkpoint.

SQLite's automatic checkpoint stays on, as the bound on a burst that writes
more than 1000 pages between two ticks. With it off, 240 project creations
from six clients grew the WAL file to 75 MB, against under 5 MB with it on,
and a WAL file keeps its largest size. A commit that runs the automatic
checkpoint that takes 200ms or more shows in the write transaction log below
as a slow commit.

### Operation metrics

`New` records the duration of every statement that runs through GORM, and every
write `BEGIN` and `COMMIT`, in `discobox.db.operation.duration` (`metrics.go`).
GORM callbacks time the statements, and `aroundStatements` registers those
callbacks for the metrics and for the stall dumps below. A statement that GORM
only builds, such as a subquery, is not recorded. The metric is described in
[server/DESIGN.md](../../DESIGN.md#server-metrics).

### Stall diagnostics

When every query slows together, the slow-statement log shows only that they
were slow (#2640). Three things say more:

- The write pool's transactions are timed (`writePool`). `New` puts a
  `gorm.ConnPool` over the write handle's `*sql.DB` whose `BeginTx` returns a
  transaction that notes when it began and the stack that began it. One that
  held its connection for 500ms or more, from `BEGIN` to `COMMIT` or
  `ROLLBACK`, or whose `COMMIT` alone took 200ms or more, is logged with how
  it ended, how long its `COMMIT` took, and the first three frames of this
  repository's code that began it. A transaction whose time went to its
  `COMMIT` points at the disk or an automatic checkpoint, which run there,
  rather than at its own statements. The clock starts after the connection is
  taken, so a transaction's wait for the connection does not count. This
  covers every write transaction, whether the store, a migration or a sweep
  began it.
- With `Config.StallDumpDir` set, a statement on either pool that has run for
  a second writes a goroutine dump there (`stallDumps`, through
  [`pkg/goroutinedump`](../../../pkg/goroutinedump)), while it is still
  running, at most once a minute. The directory keeps the newest 20 dumps.
  GORM callbacks time each statement from before its first callback to after
  its last, so the time includes a wait for a connection. The server sets the
  directory to `database-stalls` under its state directory;
  `discobox-secret-dump` sets none.
- The checkpoint and `ANALYZE` lines above put the server's own upkeep on the
  same timeline, and so does the event prune's log line
  ([`resources/sandboxes`](../resources/sandboxes/DESIGN.md)).

`CurrentRead` is the read handle for a read that must see every committed write
but must not queue on SQLite's one write connection. The store's encryption
keys use it because the read decides a write. The harness sign-in states, the
event log and the child authority notifications use it because they are polled.
It is the read pool, unless that is a Postgres replica, which may lag, and then
it is the write pool.

Offline uninstall resolves the configured SQLite file and opens a
read-only connection without migrations or write-pool initialization. Its
inventory reads the primary file in one transaction, even when the server is
running and writing to the WAL.

## Migration Scope

`DB.Migrate(ctx)` is the only migration entry point and migrates every
application model in one schema; there are no split global/resource or
database-routing migrations. It runs on every startup, so each step is guarded
by what it is looking for and is idempotent.

A database is never too old to migrate: whichever release last wrote it,
`Migrate` brings it to the current schema. So a step reads only columns it
knows are there. One added after the oldest release is checked for, or, when no
model declares it any more and `AutoMigrate` therefore will not add it, added by
the step that needs it (`moveSecretHostsToLists`,
`prepareSecretRequestParts`). `TestMigrateFromReleaseSchemas` migrates the
schemas releases themselves made (`testdata/releases`), with rows in them. One
refusal stands, and it is about what a row holds rather than its age: a harness
file template this server does not recognize fails the start
(`migrateHarnessFileBindings`, below).

1. Pre-`AutoMigrate` repairs, for changes `AutoMigrate` would fail on or get
   wrong: deduplicate sandbox names within a project, clear `NULL`
   `sandboxes.runtime_state`, drop an index whose column set changed, rename
   a column rather than let `AutoMigrate` add a new one beside it, and add
   `pools.disable_agent_endpoint_tls` set on every pool that exists, in one
   transaction (`addPoolAgentEndpointTLSSetting`, ADR 26-10-29-481 §3): a pool
   made before agent TLS was the default keeps the plain HTTP its sandboxes
   were made with, and nothing tells it from a pool made since once the
   column exists. `sandboxes.agent_status_earlier_run` is added the same way, set on every
   sandbox not running (`addSandboxAgentStatusEarlierRun`, ADR 26-12-09-943
   §3): such a sandbox's stored agent status is from a run that has ended.
   `sandboxes.provisioning_ended` is added the same way
   (`addSandboxProvisioningEnded`). It is set on every sandbox whose first
   create has ended, so an upgraded server does not measure a later create as
   the first. A sandbox that is waiting for its source again, after
   an unarchive or a sandbox upgrade, cannot be told from one waiting for the
   first time. Its next create is measured as its first.
2. `AutoMigrate(model.AllModels()...)`.
3. Once the engine's and the cluster's tables exist, and before any step that
   compares a time, `Pools.RewriteTimesUTC` rewrites every stored time that
   names a zone other than UTC (#2440). A rewritten database costs one scan of
   each time column; Postgres needs nothing. The rewrite is one way: an older
   server started on the database afterwards stores local times beside UTC
   ones again, so a release with it is not rolled back past. `MoveToPostgres`
   migrates its target inside a transaction through a `DB` it builds itself,
   and gives that `DB` the target's pools for this step.
4. Post-`AutoMigrate` data migrations, which need the new columns/constraints:
   index widening, value rewrites (secret types and hosts, provider types, the trust stanza in
   a codex harness's captured `config.toml`),
   moving a secret request's and grant's one `host` into its `hosts` list and
   dropping the column (`moveSecretHostsToLists`, ADR 26-10-02-393 §6),
   retiring grants for bindings (`retireSecretGrants`, ADR 26-10-27-880 §8 with
   ADR 26-10-27-939 §3). It widens nothing past how v0.1.0 and later read the
   same rows, where a stored host covers the hosts beneath it. The v0.1.0 alphas
   matched a host exactly; their databases are read as every later release read
   them. In the conversion, a secret's host becomes its
   route — a route above it is narrowed to it, which unblocks nothing since a
   blocked route refuses whatever an open one beside it matches; one beside it
   is dropped — and one with neither host nor routes gets `*`; a harness config's
   binding live grants covered becomes a use binding on it, and its
   sandboxes' sentinels point at it; one no grant covered is dropped, as ADR
   26-10-27-939 §3 records, its sentinels kept only where the sandbox's own
   grant covered them; a sandbox's own sentinel live grants covered becomes a
   use binding on it, one no grant covered a pending request from it. A
   binding made from grants takes every covering grant's hosts as routes (`*`
   when one had none) and the earliest expiry, logged when there were several.
   Delegation grants for the same sandbox and secret share one delegate binding,
   taking all their hosts and the earliest expiry; a partially migrated binding
   keeps its ID and receives an audited update. What was handed on under
   it becomes its child; refresh requests move to `secret_refresh_requests`, the
   proxy's own requests are deleted, an agent's keep their hosts as routes, in a
   request table of any release (every old one has `grant_id`);
   each binding is recorded as created by the system for the `upgrade`, takes
   the ID of the row it replaces so a re-run finds it, and arms the expiry
   sweep when it has an expiry; every sandbox holding a sentinel is marked
   `sandboxSentinels` so its pool is sent route lists; then the grant and
   harness binding tables and the retired columns go. Duplicate secret
   names in a project get a numbered suffix first (`deduplicateSecretNames`),
   and the limit column is renamed (`renameSecretBindingTTLColumn`),
   retiring the credential judge (`retireCredentialJudge`,
   [ADR 26-10-27-880](../../../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
   §8), which widens nothing: a secret's or a harness config's route whose use
   a judge read becomes blocked — a blocked carve-out of the route model, ADR
   26-10-27-880 §4 — in the same transaction that marks every holder's
   `sandboxSentinels` dirty, so running sandboxes take the narrower routes;
   every grant that carried uses or a policy, delegations included, is taken
   back in one transaction per grant — one held by a sandbox that still exists
   becomes a pending request from it, naming the secret, variable, hosts and
   purpose it had, and any other is deleted — with its agent binding; a live
   host trust that carried uses is deleted, since only the judge read them; a
   judge discobox is marked for deletion and its `sandbox` reconcile marked
   dirty, whether or not its pool is online (it is found by
   `sandboxes.harness_mode`, so this runs before `retireConfigureFlow` drops
   that column); the discobox API's gate secret goes
   with its grants and bindings, and no sandbox is given the `discobox_api`
   flag that replaces it; the remaining agent bindings go, and the
   `agent_requested` column with the variable's uniqueness index, which is made
   again over the sandbox and variable alone; then the `judge` and
   `ruleRequest` reconcile marks, the `credential_verdicts` and
   `approval_rules` tables, and the columns only the judge read are dropped.
   Then retiring configure (`retireConfigureFlow`, ADR 26-11-02-152): each
   unfinished configure sandbox (`harness_mode = 'config'`) is marked for
   deletion with its `sandbox` dirty mark in one transaction, the
   `sandboxes.harness_mode` column is dropped, and so are the
   `harness_configs` columns only configure used (`configured`,
   `configure_error`, `configure_sandbox_id`, `configure_revision`,
   `configure_secret_revisions`, `config_command`, `config_reminder`,
   `config_ports`); the saved overlay (`configured_files`,
   `configured_secret_ids`) stays.
   Both retirements read and write routes in the shape they were stored in
   (`legacyRoute`: a host covering the hosts beneath it, a path prefix), and
   write a binding's or a request's in the shape routes have now; then
   `upgradeRouteShapes` converts persisted routes before publication
   (ADR 26-12-08-015), including constraints, bindings, request parts,
   consent records, and stored harness policies. An active block or judge
   reference converts its entire list to `[{"hosts":[]}]`. This preserves
   required refusal when an empty binding list would inherit. False
   markers are stripped and legacy host-and-prefix allow routes converted.
   Each converted row commits with affected sentinel delivery marked.
   Affected pending requests are refused and can be submitted again. History
   columns convert too (receipts, binding-event snapshots, a rebound's
   `replaced` binding), since the strict route decoder refuses a retired
   field. Each column in `routeTables` is scanned until a row in
   `server_state` stamps it with the places and retired members it was
   scanned for and the version of the converter. A start on an upgraded
   database therefore reads none of the binding history. A column listed
   later, a new place or pattern, or a converter that converts more, still
   gets one scan. A scan reads each table once, for its unstamped columns
   only, and reads only rows holding a retired member, in batches. It logs
   each converted value as it was stored. It logs and leaves a row it cannot
   read, and stamps that row's column anyway. Then, once
   (`sentinel-strict-methods` in `server_state`), it marks the sentinel
   delivery of every holder on a pool whose agent has not declared strict
   methods, so an older agent is sent its grants again without POST.

   Then `splitSecretRequestParts` gives every request from before parts the
   one part it asked for (ADR 26-11-02-022 §6): `purpose = 'delegate'` a
   delegate part, any other a use part, each carrying the request's routes,
   binding and answer as its outcome, and drops `purpose`, `routes` and
   `binding_id`. Those three are the shape the retirements above still write,
   so `prepareSecretRequestParts`, before `AutoMigrate`, gives a table not yet
   split any of them it lacks; bindings are not touched. After it
   `recordReplacingApprovals` records every approved use part as granted to
   replace, which every approval then was (ADR 26-11-03-329 §4). Before
   `AutoMigrate`, `dropRetiredPlainUseIndex` drops `idx_secret_binding_use`,
   whose partial condition cannot change in place, so `AutoMigrate` makes
   `idx_secret_binding_plain_use` over the use bindings that are not
   additions; no row is rewritten, since every binding from before is plain.
   `dropRetiredVariableIndexes` then drops that index and
   `idx_sandbox_secret_env`, so `AutoMigrate` makes their successors
   `idx_secret_binding_variable` and `idx_sandbox_secret_variable`, which
   leave SSH identities out, beside `idx_secret_binding_ssh_identity` and
   `idx_sandbox_secret_ssh_identity`, which key one by its secret (ADR
   26-12-12-398 §4); no row is rewritten, since every row from before is a
   variable's. A database still flagging the judge's agent bindings has its
   index renamed to the successor's instead, which `retireAgentBindings`
   makes again once the flagged rows are gone. After that,
   `keepRetiredVariableIndexNames` makes both old names again over their
   successors' columns and condition, so a server of the release before
   (a rollback, or a rolling upgrade) finds them and leaves them, rather
   than making the old indexes again over two SSH identities; the drop
   leaves an index of the old name that already names `ssh_identity`.
   Each step is logged per row and finds nothing once done,
   dropping retired tables and columns (including the pool prepull condition and
   its `poolImages` dirty rows, and the pool bootstrap token table,
   `dropPoolBootstrapTokens`, ADR 26-10-24-953 §4, and the sandbox access
   issuer key table, `dropSandboxAccessIssuerKeys`, whose keys signed tokens
   nothing verified), moving pending `sandboxEgress` reconcile
   marks to `sandboxProxyPolicy`, the reconcile that now pushes egress and
   gateways together (`renameSandboxEgressReconcile`, ADR 26-10-16-470 §5), the
   sandbox state split (ADR 0034), denying the open secret, host trust, API access
   and adoption requests of a sandbox that is archived, being deleted or gone
   (`denyOrphanedSandboxRequests`), re-keying every sandbox
   origin to where its source came from (`rekeySandboxOrigins`, ADR 0111 §4),
   marking the sentinel delivery of every present sandbox still holding a row
   in a variable it runs on, so the binding that no longer applies stops
   being delivered without a restart (`markRuntimeEnvHolders`, #1545),
   then the merge of any report that an older server wrote to the columns of
   a sandbox whose reports had moved (`store.MergeSandboxReports`,
   [ADR 26-12-31-025](../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
   §5),
   then the facts of every sandbox whose recorded name is spelled as an ID
   computed again from its agent report, so one stored without its window
   title by a server that counted that name as shown gets it back while
   stopped (`store.RefreshHiddenNameFacts`),
   then a `sandbox.updated` event for every sandbox that has none or
   whose latest event differs from the store's projection
   (`store.BackfillSandboxEvents`, ADR 26-10-29-316, 26-11-01-560 §2), so the
   event stream's current state covers sandboxes from before it, and fields
   added to the event since. The projection is the
   store's, so the step calls it rather than writing rows of its own.
5. Last, a SQLite file gets back the pages the steps above freed
   (`DB.ReclaimFreePages`, which is `gormdb`'s `Pools.Reclaim`, ADR
   26-12-21-349). `gormdb` creates a new file in `auto_vacuum = INCREMENTAL`
   mode. The first start on a file from before runs one `VACUUM` to convert
   it, which `gormdb` logs and which needs free disk of up to twice the file's
   size. Every later start frees pages in short passes. A failure is logged and
   the start goes on, and the next start tries again: `gormdb` tries a conversion
   once for each open, so no event prune runs one while the server serves. The event prune's
   reconciler calls `ReclaimFreePages` too, after a prune that removed events,
   through the store (`store.WithReclaim`). Nothing else calls it: the server
   owns the file, and `discobox-secret-dump` only reads it. The move to
   PostgreSQL runs `Migrate` on its snapshot, so the reclaim runs there and
   never on the server's file. Turso and Postgres are left alone.

A sandbox's create-time skills were a column of `sandboxes` until ADR
26-12-02-624 moved them into `sandbox_skills`, one row a sandbox with skills:
SQLite rewrites a whole record that changes size, so every write to the
sandbox rewrote them. `moveSandboxSkillsToTable` runs before `AutoMigrate`,
while the column exists: one statement copies the stored skills as they are,
keeping a row already there, and `skill_names` is filled in where it was never
recorded, since a read loads skills only for a sandbox that names some. Skills
that do not decode are logged and left without names, never failing the
start. Then the column is dropped.

The platform columns (ADR 0145 §1) are added by `AutoMigrate` and deliberately
not backfilled: a guess is wrong for a pool of another architecture, and a
sandbox's platform is never corrected once written. A pool's are declared by
its agent's next report, and a sandbox takes its pool's when it is next
placed. Until then an empty value rules nothing out.

`pools.sandbox_os` (ADR 26-11-11-963 §1) is added by `AutoMigrate` empty and
not backfilled: empty is linux, which every pool from before it is, and leaves
its platform its agent's to declare as before. Writing `linux` into it would
hold an existing pool's agent to a check it was never made under.

The pools' image kind column (ADR 26-10-09-106 §4) is backfilled where there
is nothing to guess: every pool from before kinds is OCI. Its default is empty
— a pool created since is not known to run OCI images until its agent says —
so `backfillPoolImageKinds` writes OCI into the pools that existed, only on
the start that adds the column, which `addsColumn` reads before
`AutoMigrate`.

The value generation a pool caches each value by names its secret since ADR
26-11-19-927 §5, so every generation a pool holds from before reads as
replaced. `redeliverSentinelGenerations` marks every discobox holding a
sentinel for delivery once, through `reconcile.MarkTx`, and records that in
`server_state` in the same transaction, so a start that fails first marks
them again and none after does.

The `secrets.saved_env_name` column held the environment variable that a
saved harness login was saved for. The server no longer reads or writes its
values. ADR 26-12-18-506 §7 stops the reads and writes in this release and
drops the column a release later.
`liftSavedSecretGrantLimitsBeforeSavedEnvName` still runs on an upgrade from
a release that predates the column. It runs one transaction. The transaction
removes the old default one-hour grant limit from the secrets that harness
configs saved (`liftConfiguredSecretGrantLimits`), and adds the column, as that
older release did. The column's presence is what keeps the lift to a single
run. If the lift ran on every start, it would erase a one-hour limit that a
person set.

A VM kind was spelled `discovm/<driver>` until ADR 26-10-15-629 respelled it
`vm/<driver>`, and only the new spelling is read, so a stored old one would
fail every scan of its row. `respellDiscoVMImageKinds` rewrites them on pools
on every start, before anything reads a kind; after the first it matches
nothing.

A harness is its bundle and nothing else (ADR 26-11-01-122), so
`dropHarnessImageColumns` drops the `image`, `image_digest`, `image_kind` and
`platforms` columns of `harness_configs`, logging every config that still
recorded an image first — a runnable image from before bundles, or a `file://`
manifest file — since that is the only record left of what was registered.
Every row is kept: one with no bundle was registered before bundles, which
create and repair refuse with 409 until a bundle is registered for it. A
sandbox's own `image`/`image_digest` stay: a container from before bundles is
fingerprinted by them until the sandbox is pinned to its bundles.

`dropRetiredIndexes`, after `AutoMigrate`, drops every index a model no
longer declares (`retiredIndexes`) with `DROP INDEX IF EXISTS`, the same
statement on both drivers and a no-op once each is gone: single-column
indexes that lead a composite on the same table, and those on a boolean or
lifecycle enum. A retired name is never declared again, or every start would
make and drop it; `TestNoModelDeclaresARetiredIndex` holds that.

`AutoMigrate` creates tables, adds and widens columns, and creates missing
indexes, but never drops any of them, never alters an index that already exists
under the same name, and cannot tell a rename from an addition. Retiring a column from a model needs an explicit
migration or existing databases keep it — and a retired `NOT NULL` column fails
every write to its table from the moment the model stops populating it. Drop
retired columns with `dropRetiredColumn`, which issues
`ALTER TABLE ... DROP COLUMN` rather than `Migrator().DropColumn`: on SQLite the
latter rebuilds the table from its stored DDL text and quietly drops nothing
unless the identifier is quoted the way GORM writes it. On SQLite it first drops
any index covering the column and runs with `foreign_keys` off on one pinned
connection, because SQLite refuses to drop an indexed column and implements the
drop as a table rebuild.

`model.Sandbox` no longer has the columns that held a sandbox's reports, but a
server of the release before still reads and writes them. `keepSandboxReportColumns`
adds them to a database without them, from `model.SandboxReportColumns`, until the
release that drops them (`store/DESIGN.md`, Reports from before the tables).

The retired apply workflow's nullable, unindexed `sandboxes.applied_commits`
column is intentionally retained in existing databases to preserve recorded
history. It has no current model or API reader or writer; new databases omit
it. Existing sandbox rows and new writes work without a destructive migration.
`TestMigratePreservesRetiredApplyHistory` covers repeated upgrades and writes.

Tenant-era databases are not migrated in place. The supported replacement path
for an installation that still has `tenant_id` columns, tenant-scoped primary
keys, or tenant indexes is:

1. Back up or export the data with a build that still understands the tenant-era
   schema.
2. Start the current server against a fresh database and let `DB.Migrate` create
   the current single-database schema.
3. Recreate or import the needed resources through current APIs or purpose-built
   one-off tooling that writes the current schema.

Do not add broad compatibility cleanup to `DB.Migrate` for obsolete tenant
schemas. GORM `AutoMigrate` is responsible only for creating/updating the
current schema; it is not a data-preserving tenant-schema converter.

## Moving to PostgreSQL

`MoveToPostgres` copies a stopped server's SQLite file into an empty
PostgreSQL database, once, for the server's `migrate-database` subcommand
([ADR 26-12-09-704](../../../docs/adr/26-12-09-704-a-sqlite-server-moves-to-postgresql-by-a-one-time-offline-copy-in-one-transaction.md)).
The caller holds the data-directory lock.

```mermaid
flowchart LR
    file[(SQLite file)] -- "VACUUM INTO, read-only" --> snap[(snapshot)]
    snap -- Migrate --> snap
    subgraph tx[one PostgreSQL transaction]
        prep[refuse or drop tables] --> mig[Migrate] --> trunc[TRUNCATE] --> copy[copy tables in FK order] --> counts[compare counts] --> check[caller's Check]
    end
    snap --> copy
```

- The file is only read. Its snapshot, in a scratch directory in the data
  directory, is what `Migrate` brings to this release's schema, so a file
  any release wrote moves.
- Tables and columns are the databases' own (`sqlite_master`,
  `pragma_table_info`, `information_schema`), never the models: a model
  copy writes a default for a zero value, runs hooks, and loses a column no
  model declares. Values change type only (`toPostgres`); times keep their
  instant to the microsecond.
- A table on one side only, or a column only the target has, fails the move.
  A column only the snapshot has (one an upgrade left: retired, or kept for
  its history) is added to the target and carried.
- A table that `Migrate` leaves in place for an older server beside this one
  is dropped from the snapshot, which no server uses (`sandbox_inventories`,
  ADR 26-12-31-025 §5).
- A sequence a column draws from is advanced past the copied values.
- Anything failing rolls back the transaction, `Migrate` included, so the
  target is left as it was.

`TestMoveCarriesEveryTableAndColumn` writes a row with every column set into
every table, moves it into the PostgreSQL `DISCOBOX_TEST_POSTGRES_DSN` names
(CI's `task test:postgres`), and compares every value; it is what keeps the
move working as the schema changes.

## ID Generation

Generated database row IDs are `<prefix>_<random>`: a short per-resource-type
prefix, an underscore, and 16 random lowercase Crockford base32 characters. The
prefix makes an ID's type recognizable on sight; ordering comes from `CreatedAt`
columns, not the ID. Mint IDs with `id.New(id.Prefix<Type>)` from
`github.com/discobox-ai/x/id` (models do this in their `BeforeCreate` hooks) and
register new prefixes in that package's `id.go`, in the `discobox-ai/x`
repository. Composite keys and fixed well-known rows (e.g. `user_default`) may
use non-generated IDs when that is part of the table design.

Harness switching adds nullable proposal JSON, empty-default fence/refusal
columns and an indexed pending-target foreign key to existing sandboxes.
`SourceHarnessConfigID` defaults to empty on existing secret assignments. Their
original ownership cannot be recovered reliably: even a matching harness binding
may have been overridden explicitly. Migration preserves them as sandbox-owned
instead of inferring provenance and later deleting an explicit binding. Only
newly materialized harness bindings carry provenance and are replaced on a switch.
Legacy assignments therefore keep sandbox-override precedence until explicitly
changed, including when their env name matches the newly selected harness.

Harness file upgrades convert only known shipped trust suffixes and exact legacy
credential references, without executing templates (`migrateHarnessFileBindings`).
The migration updates a config's `files`, `configured_files`, and `save_back`
columns in one transaction, and keeps modification times and credential
bindings. The `configured_files` column holds the files that save-back saved.
The `save_back` column holds save-back's stored credential declaration. A
server job moves both into the config's own columns, as ADR 26-12-18-506 §3
decides. A file holding a template it cannot convert keeps its text verbatim
as literal settings, which is how the model already reads it, and is logged once
with where to rewrite it (`admin harness edit` for a saved file, its bundle and
`admin harness refresh` for a bundle's); the migration and the server go
on ([ADR 26-12-08-708](../../../docs/adr/26-12-08-708-a-harness-template-the-upgrade-cannot-convert-is-kept-and-logged-and-the-server-starts.md)).

Literal settings and explicit credential references follow [ADR 26-10-30-457](../../../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md).

`addSandboxParents` adds `sandboxes.parent_sandbox_id` and backfills it from
`created_by_sandbox_id` in one pre-AutoMigrate transaction (a table from before
that column has nothing to backfill, and `AutoMigrate` adds both), clearing parents
whose creator has already been purged or is outside the project; creation
history stays intact. Column presence is
the marker; later starts preserve a release or adoption. AutoMigrate adds its
index and the adoption-request table, then the event backfill projects parents.

A harness config's `presentation_*` columns (ADR 26-11-19-641) are added by
AutoMigrate with no backfill: the bundle that declares them is not in the
database. An existing row reads with none. A built-in is re-snapshotted at
its next seeding, which compares them with its bundle's; a config
registered by hand gains them at its next refresh or bundle change, and a
child with its parent.

`moveSandboxModelUsageToTotals` moves each sandbox's model usage from the
retired `sandboxes.model_usage` column to `sandbox_model_usage_totals`, and
sets the column to `NULL`. The column first shipped in v0.21.0-rc.2. It is kept
because, while servers are upgraded one at a time, a server of a release that
has it still names it when it creates a sandbox or records a usage. The step
runs on every start and keeps whichever usage was reported later, so a start
picks up what an older server recorded since the last one. It also deletes the
totals of sandboxes that no longer exist, because an older server that deletes
a sandbox does not delete its total. An older server shows no usage for a
sandbox whose column was emptied, until that sandbox's pool reports to it.

`SandboxSuspendReceipt` is an additive table migration. Existing sandboxes
start with no receipts and retain their wake epochs; no backfill is needed.

## Child authority notifications

`migrateChildAuthority` installs an additive `child_authority_versions` table
and SQLite/Postgres triggers. Parent/API/lifecycle/egress/placement changes to
sandboxes, egress changes to project/pool/config, and resource deletion advance
separate per-resource access and egress versions in the same transaction.
Reads observe access/deletion versions; writes also observe egress versions. Versions survive deletion and
recreation. Status/heartbeat updates do not invalidate streams. This is a
durable notification channel for child access; readers poll `CurrentRead`, and
failure to read it invalidates ongoing access. No database is recreated.

## Credential approval scope

Credential approval scope adds per-part scope and JSON grant columns in place.
After splitting legacy requests into parts, approved parts with no recorded
scope become `legacy-unknown`; no historic consent is inferred from mutable
bindings. The backfill is idempotent and preserves pending requests and grants.

`VerifiedBundle` is an additive table in `model.AllModels()`. Existing databases start with an empty verification cache; no harness config or other existing data is rewritten.
