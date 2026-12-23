# 26-12-21-349 — gormdb reclaims SQLite free pages, and a file's owner says when

- **Status**: Accepted. It supersedes these parts of
  [26-12-02-624](26-12-02-624-a-sandboxs-skills-live-in-their-own-table-and-sqlite-reclaims-freed-pages.md):
  the rejected alternative "Change the pragma in `discobox-ai/x` `gormdb`",
  and in §3, that the conversion and the vacuum are the server's own code,
  that `PRAGMA incremental_vacuum` is read to its end in one statement, and
  that a new database needs a `VACUUM`. The rest of §3 stands, as do §§1, 2, 4
  and 5. It settles the open item of
  [26-11-14-896](26-11-14-896-pool-storage-accounts-for-the-whole-disk-and-a-purge-takes-a-boxs-recordings.md)
  on whether `audit.db` is vacuumed.
- **Date**: 2026-12-21
- Accepted by merging #2679, 2026-12-21
- **Issue**: [#2678](https://github.com/discobox-ai/discobox/issues/2678)

## Context

SQLite keeps a page it frees in the file unless `auto_vacuum` says otherwise.
624 §3 fixed that for the server's database alone, in
`server/internal/database/vacuum.go`. Two other stores open through `gormdb`
with `auto_vacuum` off, so their files never shrink: the sandbox agent's store
(`sandbox-agent/store`) and the proxy's audit database
(`proxy/internal/audit`). The sponsor asked for the fix to move into `gormdb`.

624 rejected that because an existing file changes mode only through a
`VACUUM`, which "belongs to the upgrade that runs it". The reason still holds
for when a `VACUUM` runs. It does not require each store to have its own copy
of the code.

`gormdb.Open` cannot tell what its caller is to the file:

- Each exec's shim opens the agent's store beside the running agent
  (`runExecShim`), and so does each rex launcher (`RunRexLauncher`). The shim
  writes transcripts there. A transcript flush that cannot get the write lock
  is logged and its chunk is lost.
- `discobox-secret-dump` opens the server's database only to read it.
- During a handover, two proxies write one audit database (ADR 26-11-26-536
  §3). `SweepGate` holds the new proxy's sweeps until the old one has exited.
- The server opens its database before `Migrate`, whose steps free pages.

These were measured with the repository's SQLite driver on a development
box's disk, over several runs. Slower storage takes longer.

| Case | Result |
| --- | --- |
| New file, `auto_vacuum` set after `journal_mode(WAL)` | mode stays 0 |
| New file, `auto_vacuum` set before `journal_mode(WAL)` | mode 2, with no `VACUUM` |
| Existing file, `auto_vacuum` set and no `VACUUM` | mode stays 0 |
| File already in mode 2, `auto_vacuum` set at open while another connection holds the write lock | `SQLITE_BUSY` after the busy timeout |
| The same open without the pragma | no wait |
| `VACUUM` of 400 MiB of live rows | 1.0 s, and another writer waited 0.9 s |
| `VACUUM` while another connection holds the write lock | `SQLITE_BUSY` after the busy timeout |
| `incremental_vacuum` of 400 MiB of free pages, in one statement | another writer waited 733 ms |
| The same, in §3's passes: a 100 ms target, at most 1,000 pages, 100 ms pauses | another writer waited at most 26 ms, and 106 passes took 11.6 s |
| `VACUUM` of 400 MiB canceled at 10% of its run | stopped, mode stays 0 |
| The same, canceled at 25%, 40%, 60% and 80% | ran to its end, mode 2 |

## Decision

### 1. `Open` creates new files in `INCREMENTAL` mode and never converts one

On a SQLite file that is missing or empty, `gormdb` sets
`auto_vacuum = INCREMENTAL` on the write pool's connection, before
`journal_mode`. The file then has the mode from its first page, with no
`VACUUM`.

On any other file, no connection sets the pragma, a write pool's reconnection
included. On a file already in the mode, setting it takes the write lock. An
exec's shim opens the agent's store before it binds its socket, so a shim that
waits there for the lock fails the exec
([#2672](https://github.com/discobox-ai/discobox/issues/2672)).

`Open` runs no `VACUUM` and no `incremental_vacuum`. Opening an existing file
therefore costs what it does today, for every caller.

### 2. `Pools.Reclaim` converts and vacuums, and only the file's owner calls it

`gormdb` gains one method, `Pools.Reclaim(ctx)`:

- On a file in any other mode, it runs the one `VACUUM` that converts it, then
  truncates the WAL.
- On a file in `INCREMENTAL` mode, it gives back the free pages (§3).
- On Postgres, Turso and an in-memory database, it does nothing.

It reads the database before it asks for the mode. A connection opened before
another one's conversion reports the old mode until its next read, and would
convert the file twice.

Each file has one owner, the long-lived process that migrates it:

| File | Owner | Never calls `Reclaim` |
| --- | --- | --- |
| Server database | the server | `discobox-secret-dump` |
| Sandbox agent's store | the sandbox agent | exec shims, rex launchers |
| Audit database | the proxy whose sweeps may run | a proxy waiting on `SweepGate`, or draining |

The move to PostgreSQL opens only a private snapshot of the server's database
through `gormdb`. It runs `Migrate` on that copy, so `Reclaim` runs there too
and never on the server's file.

This is the split `RewriteTimesUTC` already has: `gormdb` holds the code, and
the caller that owns the schema decides when it runs.

### 3. Free pages go back in bounded passes

`Reclaim` runs `PRAGMA incremental_vacuum(N)` until the free list is empty.
Each pass is its own transaction, and frees at most 1,000 pages, which is
4 MiB. On slow storage a pass is smaller: it is sized by how long the pass
before it held the write lock, toward a target of 100 ms.

The target is a tenth of the proxy's `deleteBatchTarget`, because a pass also
holds the server's only write connection. The cap is there because time alone
does not bound a pass. With a one-second target and no cap, passes doubled
until one freed 51,200 pages, half of the 400 MiB there was to free.

Between passes, `Reclaim` releases the lock and the write connection for at
least 100 ms. SQLite's busy handler polls at intervals of up to that, so a
shorter pause could be missed by another process's writer.

It stops when its context ends, between passes or by interrupting one. What it
has given back stays given back.

The bound applies to every store, the server's included. Today the server's
event prune holds its only write connection for the whole free list.

A `VACUUM` cannot be split, and a cancel stops it only early in its run. Once
SQLite copies the result back into the file, it ignores the cancel and
finishes. §4 says when each store runs one.

### 4. When each store calls it

**The server** calls it where it does today: at the end of `Migrate`, after
the steps that free pages, and after an event prune that removed rows.
Nothing is served during `Migrate`, so the conversion delays only the start.

**The sandbox agent** calls it once as it starts, after it has opened and
migrated the store and before it serves, and again after it deletes an exec's
transcript. The call is the agent's, not `store.Open`'s, which the shims share.
The call after a delete does not hold up the delete. The agent does not call it
after the trims that run with each resource sample or transcript chunk. Later
inserts reuse those pages, and what a burst leaves over goes back at the next
exec delete or agent start.

Shims from before an agent restart may be writing during the conversion. Their
flushes wait for up to the busy timeout, 5 seconds, and one that waits longer
loses its chunk, as under any contention today. At the measured rate that
takes a store of about 2 GB.

**The proxy** calls it on the retention sweeper's goroutine, after each age
sweep, and once when no sweep is configured. The first call comes after the
gate opens, the retired columns are dropped, the handover's purges are run
again, and the first sweep has ended, so the `VACUUM` copies the fewest rows
and no other proxy is writing.

A drain or a close cancels it. Early in the `VACUUM`, that stops it, and the
next proxy converts the file. Later, the draining proxy holds the write lock
until the copy ends, while the new proxy already writes. The new proxy's
writer tries a batch three times, for up to 5 seconds each, and then drops and
counts it.

A purge runs on the recorder's writer and does not call `Reclaim`. The next
sweep pass gives back what it freed.

The proxy serves while it converts. Its writer waits for the write connection,
and events past the queue are dropped and counted, as they are when a retired
column is dropped after a handover. Requests do not wait, since the request
path never waits on SQLite.

The conversion has no size limit. A large file loses more rows, once. But a
large file is the one with the most to give back, and one skipped for its size
would never convert.

### 5. A failure to reclaim never fails a start

Every store treats an error from `Reclaim` as the server treats a failed
`VACUUM` today: it logs the error and goes on. The file works as it did,
without its pages given back, and the next start tries again. This covers a
disk too full for the copy, a lock not obtained within the busy timeout, and a
failed `incremental_vacuum`, which fails the server's start today.

A conversion of a file that holds tables is logged before it starts and after
it ends, with the size and the free pages each time.

## Alternatives rejected

- **`Open` converts and vacuums by default, with an option to turn it off.**
  This is the issue's wording. Three of today's openers would need the option:
  the shim, the rex launcher and `discobox-secret-dump`. The server and the
  proxy would need it too, since both must wait for a later moment. Only the
  agent would use the default. An opener that forgot the option would run a
  `VACUUM` on a file another process is writing, while an owner that forgets
  `Reclaim` keeps its free pages, as today.
- **Set the pragma in every write connection's DSN, as `journal_size_limit`
  is.** It is one line, and it needs no check for a new file. But on a
  converted file every open would wait for the write lock (§1).
- **`Open` converts when nothing else has the file open.** SQLite has no
  question that answers this. A `VACUUM` succeeds beside idle connections and
  open readers, and `discobox-secret-dump` could still be the one to run it.
- **Leave the code in the server and copy it into the two other stores.** That
  is 624's position. It makes three copies of the mode check, the conversion
  and the bounded passes.
- **The proxy converts before it serves.** Every sandbox's egress would wait
  for the copy, and after a handover the old proxy may still be writing. Some
  dropped audit rows, counted, cost less than a pool without egress.
- **The proxy converts only on a start with no other proxy.** No rows would be
  dropped after a handover. But a pool that is only ever upgraded by handover
  would never convert.
- **One unbounded `incremental_vacuum`.** It holds the write lock for the whole
  free list. §3's passes took 11.6 s in place of 0.7 s for the same pages, and
  another writer waited 26 ms in place of 733 ms.
- **Passes sized by time alone, toward a second, as `deleteBatches` targets.**
  `deleteBatches` also caps a batch at 256 rows. Without a cap, one pass
  freed 200 MiB (§3), and larger free lists allow larger passes.

## Open for implementation

- The first pass's size, and how the next is sized from the one before.
- How a reconnection of the write pool, which reuses its DSN, leaves the
  pragma out.
- Whether calls to `Reclaim` that overlap, after several exec deletes, are
  combined.
- How the store package, which holds `*gorm.DB` handles and not `Pools`,
  reaches `Reclaim` for the event prune.
- Whether `Reclaim` writes §5's log lines or returns the sizes for the caller
  to log.
- Whether `Reclaim` checks the free disk before a `VACUUM`, to spare a full
  disk a copy that will fail. SQLite writes part of the copy in the temporary
  directory, so a check covers that too.

## Consequences

- The first start of each store on a release with this change runs one
  `VACUUM`, which needs free disk of up to twice the file's size. In a pool,
  that is the pool's disk for the audit database and the sandbox's for the
  agent's store.
- §3's pauses make a start that has much to free slower: about 30 seconds for
  each GiB of free pages at the measured rate. A start frees only what was
  freed since the last `Reclaim`, and a conversion leaves nothing to free.
- The audit trail can miss rows during the proxy's one conversion. The drop
  counts show how many.
- A pool upgrade can fail if it starts while the pool's proxy is converting.
  When the new proxy's schema adds something, its open waits at most 5 seconds
  for the lock and then fails. The handover then stops the new proxy and agent
  (`stopNext` in `pool-agent/poolunits`), and the pool stays on the old
  release, which keeps serving. The upgrade has to be applied again.
- A proxy told to drain during its conversion may hold the write lock until
  the copy ends, and the new proxy's audit rows are dropped and counted
  meanwhile (§4).
- Purges and audit reads wait for the conversion, because the recorder reads
  through the write pool's one connection. `discobox audit`, a sandbox's read
  of its own audit and the pool's model-usage read all wait. The last gives up
  after 10 seconds, and that report goes without it. During §3's passes, a
  read waits for one pass at most.
- Giving back a page can move a live page from the end of the file, so sweeps
  write more than they do today. The audit database also grows again after
  each sweep.
- An older release can open a converted file. It leaves what it frees on the
  free list until a newer one runs.
- A new store opened through `gormdb` gets the mode without asking, and gives
  nothing back until its owner calls `Reclaim`.
- This does not bound the audit database's size
  ([#2571](https://github.com/discobox-ai/discobox/issues/2571)).

## Deferred

- **A floor under which free pages stay in the file.** Revisit if the proxy's
  passes after a sweep take longer than the sweep's own deletes on a real
  pool.
