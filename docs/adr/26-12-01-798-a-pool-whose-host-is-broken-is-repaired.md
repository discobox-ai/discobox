# 26-12-01-798 — A pool whose host is broken is repaired

- **Status**: Accepted (amends [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §4: `offline` stays a liveness observation, and a pool offline past a
  bound, with evidence against its host, is also repaired; §4–5's
  `conditions.host` amended by
  [26-11-26-003](26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)
  §3: the host failure is the typed `host` health condition; §5 amended by
  [26-12-08-241](26-12-08-241-a-pool-whose-in-place-apply-keeps-failing-is-recorded-and-one-failing-on-its-host-is-repaired.md)
  §4: a host failure is also one the server saw in an in-place apply)
- **Date**: 2026-12-01

  Accepted by the owner by merging #1882, 2026-12-01.

- **Issue**: [#1876](https://github.com/discobox-ai/discobox/issues/1876)
- **Relates to**: [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §4, [26-11-09-593](26-11-09-593-a-never-registered-pool-gets-a-new-bootstrap-attempt-after-one-ends.md)
  (registration repairs), [26-10-23-551](26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md)
  (the disco-vm pool machine).

## Context

Two pools failed with their machine's root filesystem, and neither was ever
repaired (#1876, and the owner's findings on it, 2026-12-01):

- **archil.** The root's dm-snapshot was invalidated by a read error on
  `vda`. Every read of `/` returned EIO, systemd and the pool agent died, and
  the heartbeat stopped. Archil kept reporting the machine `running`. Every
  guest operation answered "systemd is not running in the guest" (exit 125).
  The pool stayed `offline` for hours with no error recorded.
- **boxd.** ext4 aborted its journal and went `emergency_ro`. The agent and
  the processes already running kept working from memory, so the pool
  reported `ready` and `schedulable` for five days. Nothing on its root could
  be written: bundle updates, images, new boxes.

At `244e447df`:

- `PoolReconciler.reconcileActive` (`server/internal/resources/pools/reconciler.go`)
  reads any `ReconcilePool` error marked `sandbox.ErrPoolNotReachable` as
  "the host is coming up". It records nothing and asks again in 5 s, without
  limit. It repairs only an unregistered pool past its registration timeout
  (`registrationExpired`, the bootstrap attempt), or a pool whose reconcile
  failed with something else while sandboxes are assigned
  (`repairAssignedPool`). A pool whose provider reconcile succeeds while its
  agent stays silent settles `offline` (0017 §4), and nothing follows from
  that.
- discovm's `notReachable` (`server/providers/discovm/poolmachine.go`) gives
  the same mark to "the driver's service does not answer" and to "the
  machine's guest does not answer" (`h.engine.Guest`, and the sandbox edge's
  file placement).
- The pool agent always reports `Ready: true`, `Degraded: false` and
  `conditions.agent.status: "ready"` (`pool-agent/agent.go`,
  `startStatusReporter`). Nothing checks that its host can still write. A
  filesystem in `emergency_ro` still shows `rw` in its mount flags, and
  `statfs` doesn't report `ST_RDONLY`, so only a real write shows the
  failure.

## Decision

### 1. A pool offline past a bound, with evidence against its host, is repaired

A registered pool whose heartbeat is stale is repaired (`RepairPool`, with
the reason stated) once it has been silent for longer than
`poolHostRepairAfter`, three heartbeat timeouts (4.5 min). The bound is
measured from the latest of `LastSeenAt`, `HealthCheckStartedAt` and
`StateChangedAt`:

- **Persisted, not in memory.** A server restart doesn't reset a wait it
  can't see. Its own startup (`HealthCheckStartedAt`) still gives the pool a
  fresh bound, so a new server never repairs because of the last run's
  silence.
- **Paced.** A repair moves the pool to `registering` and back
  (`StateChangedAt`), so the next repair can come no sooner than one bound
  later. That holds for a repair that fails after it has closed placement,
  too. One that fails before that is recorded, and retried under the
  engine's backoff.

It applies only to a pass that has evidence against the host itself:

- the reconcile failed with an answer from the provider: an error that is not
  `ErrPoolNotReachable`, such as a guest that answered with a failure, or
- it failed with the new `sandbox.ErrPoolHostUnresponsive`: the provider
  answered, and the host it reports as up doesn't (§2).

A plain `ErrPoolNotReachable` (the provider's own service, a container still
passing its healthcheck, a machine the same pass started that is still
booting) is still waited on, without limit. Restarting every pool of a
provider that is down would make the outage worse.

A pass that succeeded repairs nothing, however long the pool has been
silent. Its provider reached the host, so the silence may be the server's
own: a server that slept (a laptop) wakes with every pool past the bound,
and a server its pools can't reach hears from none of them.

`StateChangedAt` must mean what its name says for this to work. A settle of
an offline pool no longer sets `active` and then `offline` again in the same
pass, which moved the time on every pass. The settle derives the final state
first and sets it once.

### 2. A host that the provider reports up but whose guest doesn't answer is marked

`ErrPoolHostUnresponsive` is marked alongside `ErrPoolNotReachable`, so
every existing wait reads it as before. Only the reconciler's bound (§1)
tells it apart. It is marked in two places:

- **discovm**, when the guest of a machine that its driver has just reported
  `Running` can't be reached, unless the same pass made or started the
  machine, whose guest is still booting.
- **poolruntime**, after the provider brought the host up (`EnsurePool`).
  When the server then dials the agent of an offline pool directly and gets
  no answer, the host is up and its agent is dead. The server asks the
  agent's health route, bounded at 10 s. It doesn't use the pool-sync,
  which answers only after the agent's orphan cleanup, which can take tens
  of seconds on a shared Docker daemon. Only the agent's own silence counts:
  a refused or dropped connection, a probe that times out, or an answer
  other than the 2xx its route gives. On a driver whose URLs are its
  provider's HTTPS edge (boxd, archil), it is the edge that answers a 502,
  503 or 504 for an agent that is gone. Getting a
  client onto the agent is the driver's own service (a lookup, a URL), so a
  failure there is never marked. The pool-sync itself is bounded per
  attempt (1 min), only so that an agent that never answers can't hold the
  pass. An agent the server
  reaches is alive, whatever stopped its reports. A pool reached over a
  channel that its agent dials can't tell its host from its path to the
  server, so it is never marked.

A guest that answered with an error (archil's exit 125) is already a
failure that isn't `ErrPoolNotReachable`, so §1 covers it too.

### 3. A waiting pass says what it waits on

A pass that waits on the host of a registered pool whose heartbeat is stale
records the pool `offline`, with the message `pool agent has not reported
since <t>; waiting on its host: <reason>`. It writes only when that changes.
It is the reconciler's own verdict, cleared by the next success, as every
other is. It sets no `ObservedGeneration`.

### 4. The pool agent checks that its host can write

On every status report, the agent writes a small file, fsyncs it and deletes
it, in its state root and in the project's data tree. Each step is bounded
(10 s), and a check that hasn't finished is not started again. A write that
fails (EROFS, EIO), or doesn't finish, makes the report:

- `Degraded: true`
- `Schedulable: false`
- `conditions.host: {status: "failed", reason, since}`, where `since` is the
  first failing check of this run

A host that writes reports `conditions.host: {status: "ready"}`. A full disk
(ENOSPC, EDQUOT) isn't a failed host. The agent's storage capacity already
reports it, and a restart frees nothing.

### 5. A host failure the agent reports is repaired

The server already keeps an unschedulable pool out of placement. The
reconciler repairs a pool whose fresh report says `host.status == "failed"`
once the failure has lasted longer than `poolHostRepairAfter`, measured from
the later of its `since` and the pool's own clock (§1). That gives the same
pacing, and a one-off slow write never restarts a pool. The evidence here is
the agent's own report, so unlike §1 it holds whatever the pass's reconcile
returned, a success included. Only a provider that didn't answer (a plain
`ErrPoolNotReachable`) is waited on, as in §1.

## Alternatives rejected

- **Repair a pool silent past the bound whose provider reconcile
  succeeded.** It would cover a dead agent on a machine whose every guest
  call still works. But a server that slept, or one its pools can't reach,
  would then restart healthy pools, and every box on them. The server
  dialing the agent itself (§2) covers the dead agent without that.

- **Escalate any long `ErrPoolNotReachable` wait.** Simpler, but it can't
  tell a provider outage from a dead guest. During an outage it would restart
  every pool on that provider once the outage ended, taking down every box
  that had survived it.
- **An in-memory wait clock (`hostWaits`).** It resets on every server
  restart, and a server that restarts more often than the bound would never
  repair.
- **A new repair timestamp column on the pool.** `StateChangedAt` already
  moves on every repair, once the settle stops moving it on every pass (§1).
  A second clock would have to be kept in step with it.
- **Read the mount flags or `statfs` for a read-only root.** ext4's
  `emergency_ro` shows neither. Only a write tells.
- **Repair on the first failed host check.** A single slow fsync under load
  would restart a pool and every box on it. The bound is the same one as §1.

## Deferred

- **A typed "guest not running" error from disco-vm** (archil's exit 125 as
  `machine.ErrGuestNotRunning`), so the reconciler repairs without waiting
  out the bound. That waits on a disco-vm change. Until then the exit is a
  failure that isn't `ErrPoolNotReachable`, which §1 repairs after the bound.
  Revisit once disco-vm types it.
- **Recreating the machine after a repair that didn't hold.** A restart on
  the same disk can't bring back archil's invalidated snapshot. A second
  repair in a row should make the machine again from its base. That needs a
  count of repairs on the pool's runtime record, and is left to #1878. Until then a pool that a restart doesn't mend is restarted once per
  bound, while it stays out of placement.
- **Error messages that name a read-only root** in place of the tool's own
  error (tar's `File exists`). §4 reports the failure directly (#1878).

## Consequences

- An offline pool with evidence against its host is restarted one bound
  after it went offline, plus up to one drift scan (60 s).
- A pool whose host can't write is out of placement within one report
  (30 s), and is restarted 4.5 min later.
- A pool's `offline` now leads to a repair, where 0017 §4 left it as an
  observation alone. A provider that doesn't answer is still only waited on.
