# 26-12-01-848 — A pool repair that did not hold recreates the machine

- **Status**: Proposed (would settle two Deferred items of
  [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md):
  recreating the machine after a repair that didn't hold, and errors that
  name a read-only root; its third, a typed "guest not running" error,
  stays deferred)
- **Date**: 2026-12-01
- **Issue**: [#1878](https://github.com/discobox-ai/discobox/issues/1878)
- **Relates to**: [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  (the repair this escalates), [26-10-23-551](26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md)
  §§1, 4 (the pool machine, made again when lost, and its keys),
  [26-10-24-953](26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
  §4 (repair provisions and enrolls again).

## Context

ADR 26-12-01-798 repairs a pool whose host is broken by restarting its
machine on the same disk (`repairPoolHost`,
`server/providers/discovm/poolmachine.go`). Some failures survive that:

- **archil.** The root's dm-snapshot was invalidated by a read error on
  `vda`. The invalid flag is stored with the snapshot, so every boot from
  that disk comes back with an unreadable `/`.
- A Start that stays in Archil's `pending`.

Such a pool is restarted once per bound (4.5 min) and kept out of
placement, but never mended. At `cb96c124d`:

- Nothing records that a repair happened. `repairPoolHost` always stops
  the machine and calls `converge`, which finds it and starts it again.
- `converge` already makes a machine again from the driver's base when
  none is found under the pool's name (ADR 26-10-23-551 §1), revoking the
  pool's keys first (§4).
- disco-vm (`f18308dad1ec`) can't attach an existing data disk to a new
  machine. `engine.Upgrade(name, UpgradeOptions{})` gives a stopped
  machine a fresh root from the driver's base and keeps its name, data
  volume and cache clone. It refuses (`machine.ErrUnsupported`) a machine
  with no data volume: boxd's always, and archil's without `dataDisk`.
- A guest operation on a read-only root reports the tool's own error. The
  bundle copy's `tar -x` (boxd's `CopyTo`) says `File exists` or `Cannot
  open: Read-only file system`, and `poolruntime.ProvisionBox` and
  `PlaceBoxFiles` pass it on unchanged.

## Decision

### 1. The pool's runtime record counts repairs that have not held

discovm's record of the pool's machine (`poolRuntimeState`, on the pool's
row) gains `repair: {at, count}`. Each `repairPoolHost` writes it before
it stops anything, and saves it at once (`RecordHost`), so a pass that dies
part way still counts.

A repair **held** once the pool reports, after `at`, a fresh report of a
ready pool whose host isn't failed (`Pool.Health` ready, no
`Pool.HostFailure`, `StatusReportedAt` after `at`). The next ordinary
reconcile pass that sees that (`ensurePoolHost`; the drift scan runs every
minute) clears the record. A repair finding no record, or one that held,
starts a new count at 1.

### 2. A repair after one that didn't hold recreates the machine

A repair that finds a record of a previous repair that hasn't held
recreates the machine instead of restarting it. That covers both cases in
the issue: the restarted machine reports the same failed host, or it never
reports a healthy one. It applies to every `RepairPool` of a disco-vm
pool, a registration repair's included: a machine whose agent didn't
register after a restart is no better a disk to boot again.

The reconciler is unchanged. It already paces repairs at least one bound
apart (ADR 26-12-01-798 §1), so a recreate comes no sooner than 4.5 min
after the restart that didn't hold. A pool that a recreate doesn't mend
either is recreated again on each later repair.

### 3. A recreate gives the machine a fresh root, keeping its data volume

After stopping the machine, a recreate:

1. Revokes the pool's keys, forgets the URLs the server held for the old
   machine, and drops what the record says was placed on it (its box, its
   key, its sandbox edge credential). It keeps its scope, size, machine
   limit and repair count.
2. Gives the machine a fresh root from the driver's base with
   `engine.Upgrade`. That keeps its name, its data volume (archil's data
   disk, which the driver finds by the machine's name) and its cache clone.
3. Where the driver refuses that because the machine has no data volume
   (`machine.ErrUnsupported`: boxd, archil without `dataDisk`), removes the
   machine. Nothing on it outlives its root anyway. `converge` then makes
   it again from the base under the pool's name, as it does for a machine
   lost outside discobox.

Then, as any repair, `converge` starts it, issues a new key, and provisions
and enrolls it again.

### 4. Errors from a read-only root say so

`poolruntime` names the cause when a guest operation on the pool's box
fails and its error or output carries the kernel's text for EROFS
(`Read-only file system`) or EIO (`Input/output error`). That covers the
provisioning steps (`provisionError`) and file placement (`PlaceBoxFiles`).
The error then starts with "the pool machine's root filesystem is
read-only" or "the pool machine's root filesystem fails with I/O errors",
and keeps the tool's own text after it. It is matched by text because
that is all a guest operation's exit carries.

## Alternatives rejected

- **The reconciler counts repairs on the pool's row and tells
  `RepairPool` to escalate.** That needs a migration and a new parameter
  on `sandbox.PoolRuntime`, `poolruntime.RuntimeProvider` and every
  implementation, for a decision only one of them acts on. A Docker pool's
  repair already replaces its container. What a stronger repair means
  belongs to the provider, and the evidence (the pool's last report) is
  on the pool it is handed.
- **Recreate on every repair.** That would throw away a root a restart
  mends: an ext4 journal abort (`emergency_ro`) is cleared by the fsck of
  the next boot. A restart costs the least, so it comes first.
- **Always remove and create, never `Upgrade`.** On archil, removing the
  machine deletes its data disk, and everything the pool kept on it with
  it. A fresh root that keeps the disk loses only the root.
- **Count a repair as held on any report after it (`LastSeenAt`).** A
  restarted agent that reports its host failed would then reset the
  count, and the second repair would restart the same bad disk again.
- **Escalate only after several restarts.** One restart that didn't hold
  is the evidence: a second on the same disk has met the same disk.
  Repairs are already 4.5 min apart.
- **Match the errno, not the text.** A guest operation's failure arrives
  as an exit status and the tool's stderr. No errno crosses the guest
  boundary.

## Deferred

- **A typed "guest not running" error from disco-vm** (archil's exit 125
  as `machine.ErrGuestNotRunning`), so the reconciler repairs at once
  instead of after the bound. That still waits on disco-vm (ADR
  26-12-01-798, Deferred). Revisit once disco-vm types it.

## Consequences

- A pool that a restart doesn't mend is recreated on its next repair, one
  bound later: about 9 min after it went offline instead of never.
- A recreated pool registers under a new key. On a driver with a data
  volume it keeps that volume. On one without, it starts from an empty
  root, as a pool whose machine was lost does.
- An error from a read-only root names it. The tool's text follows.
