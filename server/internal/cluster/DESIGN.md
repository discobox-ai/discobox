# Cluster

What lets several servers share one PostgreSQL database (ADR 26-12-08-417).
On SQLite there is one server, and everything here is uncontended.

```mermaid
flowchart LR
    start["server start"] -->|LockStartup| upgrade["schema upgrade, defaults, sweeps"]
    upgrade --> join["Join: member/&lt;id&gt;"]
    join --> duties
    subgraph duties["duty leases (server_leases)"]
        channel["pool-channel/&lt;pool&gt;"]
        renewal["secret-renewal/&lt;secret&gt;"]
    end
```

- **Member.** Each server joins as `member/<id>` and holds that lease until it
  stops. The id is kept in its data directory (`DataDirID`), so a server that
  crashed and comes back is the same member: ADR 0019's lock means an earlier
  holder of the id is its own dead run, whose leases `Join` clears at once.
  `OthersLiveAtJoin` says whether it started alone: only then does startup
  reset what the running servers observe (pool health, the upgrade watch).
  `RunID` (the id and a per-run suffix) is the reconcile engine's worker id, so
  a run never renews an earlier run's claims as its own. A copied data
  directory carries its id: `Join` refuses an id whose member lease another
  server is still renewing, and says to delete `server-id` in the copy. A
  member whose own lease lapses (a database out longer than a hold) takes it
  again, so it never runs unlisted.
- **Lease.** A named row: `name`, `member`, `holder` (a token per hold),
  `level`, and `expires_at` (not indexed, so a renewal is a heap-only update).
  `TryAcquire` reads the row first and writes nothing for a lease held, so
  servers waiting on a lease only read; one free or expired it takes in one
  statement (an insert whose conflict updates only an expired row).
  `Acquire` waits for it, polling every 500ms, each try bounded by a third of
  the TTL. Its context bounds the attempt, not the hold: a hold is renewed
  every third of the TTL (15s) until `Release` or `Leave`. Each renewal is
  bounded by a sixth of the TTL (2.5s), so one hung on a connection that died
  without a word fails and is tried again on another, and a renewal that
  fails is tried again every fifteenth of it (1s): a database out for a few
  seconds costs no lease. A hold counts for two thirds of the TTL from the
  start of its last renewal that succeeded, and no renewal outlasts that.
  `Lost` closes when renewal finds another holder, or the hold lapses, a
  third of a TTL before another server may take it, and the duty must stop. `Release`
  deletes its own hold only, so another server takes it at once and a late
  release never drops a newer hold.
- **Level.** A member records on its lease what its build can be relied on
  for (`model.ServerLevel`). `MembersBelow` lists the live members under a
  level, which is how a rule that every running server must apply asks
  whether it may start: people sign in only once no older server is live. A
  harness sign-in is stored only once every live server is at
  `model.ServerLevelSignInsWin`. The server job that moves what harness
  save-back saved into each config's own columns runs again while any live
  member is below `model.ServerLevelNoSaveBack`. A server below that level
  still saves into the old columns. A sandbox's reports move to their own
  tables only once every live server is at `model.ServerLevelSandboxReports`.
  `OlderServersLive` answers whether one is below a level, and answers no on
  SQLite without a query. The store writes a sandbox's latest event where an
  older server reads it while any live member is below
  `model.ServerLevelLockOrder` ([store](../store/DESIGN.md#while-an-older-server-shares-the-database)).
- **SingleNode.** On SQLite, `Join` clears every lease: no other process can
  hold one, so they are an earlier run's. For the same reason a hold there
  never lapses: renewals that fail (SQLite's one writer busy) are tried
  again, and only another holder would end it, so a busy writer closes no
  duty. `Member.SingleNode` says so, for what only another server's writes
  would need (the provider instance watch).
- **Drain.** A server that has stopped serving drains before its services
  stop: `TryAcquire` refuses (`ErrDraining`), an `Acquire` waiting returns,
  and a duty that needs the server serving (a pool's channel) watches
  `Draining` and lets its lease go at once. Holds kept are renewed until
  released or `Leave`.
- **Startup lock.** `LockStartup` holds a PostgreSQL session advisory lock on
  a connection kept for it, from before the upgrade until the services have
  started. A server dying mid-start releases it with its connection; a
  server waiting for it says so every 10s. It covers every startup write
  (keyring, defaults, sweeps), on purpose. A session lock needs a session:
  PgBouncer in transaction mode is not supported. It is
  the one advisory lock: duty leases are rows, which can be listed and do not
  pin pooled connections.
- **Clocks.** Expiry uses each server's own clock, as the engine's claims do.
  A holder gives up a lease a third of a TTL (5s) before it expires, so the
  servers' clocks must agree to within that, and no server may be frozen (a
  suspended VM, a stopped process) past a hold: it would act on leases it no
  longer holds before it notices.
