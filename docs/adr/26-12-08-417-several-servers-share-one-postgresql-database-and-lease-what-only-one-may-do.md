# 26-12-08-417 — Several servers share one PostgreSQL database and lease what only one may do

- **Status**: Accepted (narrows [ADR 0019](0019-one-server-per-data-directory-enforced-by-a-file-lock.md)'s
  Consequences on a shared remote database, and
  [ADR 26-10-30-875](26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md)
  §1's "one server per data directory, so there is never a second server to
  share it with", and
  [ADR 26-11-14-624](26-11-14-624-after-an-upgrade-the-server-is-not-ready-until-its-pools-are.md)
  §§1–2 to a server that starts with no other server live: one joining
  running servers waits on no pool, and
  [ADR 26-12-10-585](26-12-10-585-revoking-a-peer-ends-the-requests-it-holds-open.md)
  §2's re-check at once to a revoke taken by the server that runs iroh; §7
  narrowed for one release by
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md):
  a rollback past it one server at a time works, but the older release shows
  no agent status or resources for a stopped sandbox until it runs again)
- **Date**: 2026-12-08
- Accepted with #2247
- **Issue**: [#2218](https://github.com/discobox-ai/discobox/issues/2218)

## Context

The owner asked for the server to run highly available: two or three servers
at once. They also asked for a `go tool task dev:ha` that develops against
such a setup and restarts the servers one at a time through an HA manager.

Much of the system already allows it:

- External PostgreSQL.
- The server's keys sealed in the database.
- A server that installs no host provider, as a container image.
- A reconcile engine whose nodes are competing consumers with leases on
  `reconcile_dirty`.

What prevents it is state and work that assume one server:

- **The engine runs single-node.** `router.go` sets `SingleNode: true`, which
  clears every claim at startup. A second server's start, or any restart,
  frees the claims the others are running.
- **Startup assumes it is the only writer.** Migrations, backfills, default
  data and the startup sweeps run with no lock. Two servers starting together
  race the DDL, and the loser of a default-data create exits on a unique
  index.
- **A pool's control-plane channel is held by "the server".** The pool's
  agent keeps only its newest channel (ADR 26-10-30-875 §1), so two servers
  that both reconcile the pool replace each other's channel on every redial.
- **An OAuth secret's refresh is single-flighted per process.** Two servers
  can present one rotating refresh token, which revokes the session (#2006).
- **A start resets what every server observes.** It stamps
  `health_check_started_at` on every pool, which marks them unknown until they
  report again. It also gates `/healthz` on pools that only its own reconciles
  can clear, which another server may be the one running.

ADR 0019's file lock keeps one server per data directory. Its Consequences
say a shared remote database is outside what the lock protects, and that if
servers ever run that way, "the boundary has to move into the database".

## Decision

### 1. A deployment of several servers is several data directories on one PostgreSQL database

Each server has a data directory of its own, so ADR 0019's lock, socket and
`/shutdown` handshake still apply per directory and change nothing on a
laptop. The servers share a PostgreSQL database. On SQLite there is one
server: the engine and the leases below clear what an earlier run left,
as `SingleNode` did.

The servers are **peers**: each serves the whole API, reconciles, and takes
any duty. There is no leader and no primary.

### 2. A start holds a database-wide startup lock

From before the schema upgrade until its services have started, a server
holds a PostgreSQL session advisory lock on a connection kept for it
(`cluster.LockStartup`). That covers the upgrade and its backfills, the
default data, and the sweeps that bring stored rows up to this release. A
second server starting waits, saying so on its startup status. A server that
dies while starting releases the lock with its connection.

### 3. A duty only one server may do is a lease in the database

`server_leases` holds named leases: `name`, `holder`, `expires_at`. A holder
renews its leases every third of their 15-second TTL. Each renewal is
bounded by a sixth of the TTL, and one that fails is tried again every
second, so a database out for a few seconds, or a connection that died
without a word, costs no lease. Another server takes a lease only once it
has expired, in one statement whose conflict updates only an expired row; a
server asking for a lease that is held reads it and writes nothing. A holder whose renewal finds another holder, or that hasn't
renewed within two thirds of the TTL, is told it lost the lease and stops the
duty (`server/internal/cluster`): it gives the lease up a third of a TTL
before another server may take it. A server alone on its database (SQLite)
never gives a hold up: no peer could take it.

- **Each server is a member** that holds `member/<id>` while it runs. The id
  is kept in its data directory, so a server that crashed and restarts is the
  same member: it is not taken for a peer, and the leases its dead run held
  are cleared when it joins. A join refuses an id whose member lease another
  server is still renewing (a copied data directory). A member whose own
  lease lapses takes it again. Its reconcile worker id is that id plus a suffix
  per run, so a run never renews an earlier run's claims. A server that stops
  releases its leases, so the others take its duties at once rather than at
  expiry.
- **Each hold is its own.** A lease row names its holder by a token per
  hold. A release deletes only that hold, and the same member asking twice
  gets the lease once. A renewal that hasn't answered by the time the hold
  lapses has failed, so a database that hangs rather than errors also ends
  the hold.
- **A pool's control-plane channel** is dialed only by the holder of
  `pool-channel/<pool>`. Every server lists its pools every third of the
  lease's TTL and asks for the lease of each, also every third of its TTL, so when the holder goes, the next takes the channel within a TTL
  and a poll. A server that finds the pool's row gone or being removed
  stops asking: only the server whose reconcile removes the pool is told.
- **An OAuth secret's renewal** runs under `secret-renewal/<secret>`. The
  per-process singleflight stays in front of it. A server that waited re-reads
  the secret from the primary, finds the value the holder stored, and spends
  nothing. Its wait outlasts the holder's worst case. The holder presents the
  refresh token only while it holds the lease; a refresh already sent can't be
  recalled, so it carries on.
- **The reconcile engine runs multi-node** on PostgreSQL, with its existing
  claim leases.

### 4. A server joining running ones leaves the pools' health as it is

A server that finds another member live when it joins doesn't stamp
`health_check_started_at`, and starts its upgrade watch with no pools in it.
The pools have a control plane: the running servers. Which server reconciles a
pool is the engine's choice, so one server's `/healthz` can't wait on its own
reconciles. A server that starts alone is the control plane coming back, and
does both as before.

### 5. No pool is given one server's address

A pool with no `controlPlaneUrl`, a remote VM pool or a Docker pool
([ADR 26-12-02-625](26-12-02-625-a-docker-pool-reaches-its-control-plane-over-the-channel-and-binds-only-state-from-the-host.md)),
is reached over the channel its lease holder dials (§3). Its configuration
names no server's address, so every server computes the same pool, and none
sees another's as changed. No setting names a shared address for pools. The
default libkrun provider is seeded once per database, from the listeners of
the server that seeds it; libkrun is outside what several servers support
(§7).

### 6. `go tool task dev:ha` is a manager in front of the servers

`internal/cmd/discobox-dev-ha` does the following:

- Runs PostgreSQL in a container kept between runs.
- Runs two or three servers, each with its own directories, listening only
  on its own socket.
- Serves the local socket `task dev`'s server listens on, handing each
  connection to a server whose `/healthz` says ready.
- Watches the binary a build-only watchnbuild (`.wnb.ha.yaml`) writes. On a
  new build it restarts the servers one at a time: it takes each out of
  rotation, stops it, starts the new build, and waits for it to answer ready
  before the next.

Clients reach the servers through the front socket. The loop takes `task
dev`'s lock, because the two serve the same socket. It runs on Linux, where
the servers share a Docker default pool; on a host with KVM the first server
may install a libkrun one instead, whose VMs stop with that server (§7).

### 7. Which deployments, and what rolling restarts need

- **Which deployments**: HA applies to servers on PostgreSQL that drive
  providers every server reaches the same way: remote VM drivers, and Docker
  on a daemon they share (as in `dev:ha`). It doesn't apply to local-VM
  providers (libkrun, vz, wslc, a local disco-vm driver), whose machines
  belong to one server process (#2237).
- **Clients** reach the deployment at the shared address. A request goes to
  any ready server. A long-lived stream ends with its server, as it does on a
  single server's restart, and the client reconnects (#2236).
- **Schema changes** run under the startup lock, one server at a time. During
  a rolling upgrade an older server runs against the newer schema until it is
  restarted, so a migration stays additive for one release. Removing or
  repurposing a column takes two releases.
- **The first release that leases** can't be rolled onto, or back from: a
  server from before it takes no lease and keeps no member row, so a new
  server beside one would believe it started alone and reset pool health,
  and both would dial every pool's channel and refresh OAuth secrets. Every
  older server is stopped before the first one on this release starts, and
  a rollback stops every server first. Rolling upgrades and rollbacks hold
  between releases that both lease.
- **Draining**: a server stops as it does today (SIGTERM, HTTP shutdown,
  services stopped). Once it stops serving, it drains (`Member.Drain`): it
  takes no lease from then on, a wait for one ends, and the pools' channels,
  whose streams it no longer takes, close and release their leases as it
  drains, alongside its services stopping rather than after them. It releases its other leases as each duty
  stops, then its member lease.

## Alternatives rejected

- **Leader election: one server does every singleton duty.** It would make
  one server the failure domain for every pool's channel at once. The others
  would idle on exactly the work that scales (channels are per pool), and
  failover would move everything together. The engine already shows the
  shape that works here: competing consumers with a lease per unit of work.
  A lease per duty is that shape again.
- **A PostgreSQL advisory lock per duty.** Session locks live on a pooled
  connection, so each held duty would pin a connection out of GORM's pool for
  its lifetime: one per pool's channel. Transaction locks don't outlive a
  transaction. Neither can be listed, so a server couldn't tell which other
  servers are live, which §4 needs. A row lease is visible, portable to SQLite
  (where it is uncontended), and is what the engine already does. The one
  advisory lock kept, §2, is held for a start only.
- **Routing each pool to a home server** (consistent hashing over the
  members). Every request touching a pool (exec, console, logs, the asset
  API) would need a router that knows the ring and forwards. Today any server
  reaches any pool agent over the provider's own transport, so only the
  channel, which has one end on the pool, needs one holder.
- **HA servers sharing one data directory.** The directory holds the local
  socket, `authorized_ids` and `authorized_keys`, the server log and the
  singleton lock. Sharing it means unwinding ADR 0019 for no gain. A data
  directory per server costs only that `authorized_ids` and `authorized_keys`
  are per server, which a deployment manages as it does its configuration.
- **An `advertise` setting naming the deployment's shared address for
  pools.** Once Docker pools reach the control plane over the channel (ADR
  26-12-02-625), its only reader would be the default libkrun provider's
  seed, which is made once per database, for a provider several servers
  don't support.
- **`dev:ha` as watchnbuild supervising the manager.** On a rebuild
  watchnbuild stops its run step, which would stop every server at once: the
  opposite of a rolling restart. The manager watches the binary instead, and
  watchnbuild only builds.

## Consequences

- A crashed server's duties wait out its leases: up to 20 seconds for a pool's
  channel (its lease's TTL and a waiter's poll), and the engine's 30-second
  claim lease for a reconcile it was running. A server stopped on purpose
  releases its pools' channels as it drains, once it stops serving, and its
  other leases as its services stop.
- Revoking a peer ends what it holds open at once only on the server that
  runs iroh ([ADR 26-12-10-585](26-12-10-585-revoking-a-peer-ends-the-requests-it-holds-open.md)
  §2): the revoke signal stays in the process that took it, so one taken
  through another server reaches the iroh server's gate at its 15-second
  re-check. A new request from the peer is refused at once on every server,
  as admission reads the database. Signalling the iroh server is for #2232,
  which shares iroh across servers.
- Lease expiry uses each server's own clock, as the engine's claims do. A
  holder gives a lease up a third of a TTL (5 seconds) before it expires, so
  the servers' clocks must agree to within that.
- A mark made on one server is claimed by another at that server's next poll
  (`dispatcherPollInterval`, 1s), not at once (#2233).
- Per-process work that is merely duplicated stays duplicated: drift scans,
  the Docker image reaper and daemon watcher on a shared daemon, and the
  10-minute pinning sweep. Their marks coalesce, and their writes are
  idempotent.
- A rolling upgrade of several servers doesn't wait for the pools to move
  onto the new release, as a lone server's upgrade does (ADR 26-11-14-624):
  only the first server to start does, and in a rolling upgrade it is never
  alone. A pool still upgrades on its next reconcile by any server.
- A copied data directory carries its server's id. While the original runs,
  the copy's join is refused and says to delete `server-id`; a copy started
  while the original is down takes the original's place.
- Each server keeps its own asset store. A pool fetching a blob from a server
  that hasn't fetched it yet waits for that server to fetch it.

## Follow-up issues

- #2232: reach several servers sharing one database over iroh. They share
  one identity, so for now an HA deployment listens on iroh from one server
  at most.
- #2233: a reconcile mark wakes every server's engine.
- #2234: servers on different releases don't move configuration- and
  release-derived state back and forth during a rolling upgrade.
- #2235: order a sandbox's power operations across servers (today: the
  database's `wake_epoch` guard and the pool agent's own lock).
- #2236: client streams reconnect when their server goes away, and
  `/shutdown` is not reachable through a shared address.
- #2237: local-VM pools under several servers.
- #2288: fence a reconcile whose claim is lost, or not renewed for two
  thirds of its lease, as this ADR's leases are.
