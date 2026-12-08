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
  directory carries its id: delete `server-id` in the copy.
- **Lease.** A named row: `name`, `member`, `holder` (a token per hold),
  `expires_at`. `TryAcquire` takes it if free or expired (insert-if-absent,
  then one guarded `UPDATE`, the engine's claim pattern); `Acquire` waits for
  it, polling every 500ms. Its context bounds the attempt, not the hold: a
  hold is renewed every third of the TTL (15s) until `Release` or `Leave`.
  Each renewal is bounded by the lease's expiry, so a database that hangs is
  a renewal that failed. `Lost` closes when renewal finds another holder, or
  can't reach the database before expiry, and the duty must stop. `Release`
  deletes its own hold only, so another server takes it at once and a late
  release never drops a newer hold.
- **SingleNode.** On SQLite, `Join` clears every lease: no other process can
  hold one, so they are an earlier run's.
- **Startup lock.** `LockStartup` holds a PostgreSQL session advisory lock on
  a connection kept for it, from before the upgrade until the services have
  started. A server dying mid-start releases it with its connection. It is
  the one advisory lock: duty leases are rows, which can be listed and do not
  pin pooled connections.
- **Clocks.** Expiry uses each server's own clock, as the engine's claims do.
