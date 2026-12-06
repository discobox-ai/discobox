# 26-12-01-848 — A pool repair that did not hold recreates the machine

- **Status**: Proposed (would settle two Deferred items of
  [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md):
  recreating the machine after a repair that didn't hold, and errors that
  name a read-only or failing filesystem; its third, a typed "guest not running" error,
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
- The pool agent's durable state, the records of its sandboxes included,
  is on the machine's root (`/var/lib/discobox`; pool-agent `DESIGN.md`,
  State Root). The machine is made with no data volume (`create` asks for
  none), so `engine.Upgrade`, disco-vm's fresh root that keeps a data
  volume, refuses it on every driver (boxd: none attached; archil: no data
  disk under its name).
- A guest operation on a read-only root reports the tool's own error. The
  bundle copy's `tar -x` (boxd's `CopyTo`) says `File exists` or `Cannot
  open: Read-only file system`, and `poolruntime.ProvisionBox` and
  `PlaceBoxFiles` pass it on unchanged. Both pool providers, Docker's
  included, provision their box through them.

## Decision

### 1. The pool's runtime record counts repairs that have not held

discovm's record of the pool's machine (`poolRuntimeState`, on the pool's
row) gains `repair: {at, count}`. A repair writes it once it is sure to act:
after it has found the machine, read its state and closed placement
(`begin`), and before it stops or removes anything. It saves it at once
(`RecordHost`), so a pass that dies part way still counts. A repair that
failed before then did nothing to the machine, and isn't counted. A repair
of a pool with no machine makes one, as before, and counts nothing.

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
pool, whatever asked for it: the reconciler asks for a repair only on
evidence against the pool's host (a broken host, ADR 26-12-01-798; an agent
that didn't register; a failed pass while sandboxes are assigned), and
that evidence after a restart is evidence against the restart.

The reconciler is unchanged, and so is how soon it asks again. A
broken-host repair comes at least one bound (4.5 min) after the last
(26-12-01-798 §1). A registration repair comes with the next bootstrap
attempt, under the engine's backoff. A pool with assigned sandboxes is
repaired on its next failed pass, which may come seconds after a restart
whose machine then fails to start. Each of those, after a restart, now
recreates. A pool that a recreate doesn't mend either is recreated again
on each later repair.

### 3. A recreate removes the machine, and `converge` makes it again

A recreate removes the pool's machine with disco-vm's forced remove
(`engine.Remove(…, force)`), which stops a machine that isn't stopped and
then deletes it, so a machine stuck starting (Archil's `pending`) goes as a
running one does. On archil the delete is refused (`sandbox_not_deletable`,
409) if the sandbox runs again between the stop and the delete. A request
to its port 7302 with a token starts a stopped sandbox, and the server's own
calls to the pool's agent carry one: the control-plane channel's redial, and
the pool-sync. The end-to-end run of this decision hit exactly that. The
repair then fails, is recorded, and is tried again on the next repair. Closing
the window is disco-vm's: its archil delete revokes the sandbox's port tokens
only after the stop, and should revoke them first (Deferred).
`converge` then finds no machine under the pool's name and does what it
does for one lost outside discobox (ADR 26-10-23-551 §§1, 4): it revokes
the pool's keys, forgets the URLs the server held for the old machine,
resets the record (keeping the repair count), makes a machine from the
driver's base, and provisions and enrolls it anew.

Nothing of the old machine is kept, the pool agent's state included: that
state is on the root, which is what failed. The pool's sandboxes' machines,
in the pool's own scope, are not touched. The new agent's reaper leaves a
sandbox machine that a held sandbox names, as it does after any lost pool
machine.

### 4. Errors from a failed filesystem say so

`poolruntime` names the cause when a step on a pool's box fails and the
error it returns shows the kernel's text for EROFS (`Read-only file
system`) or EIO (`Input/output error`). That covers the provisioning steps
(`provisionError`, over the error and the tail of the output it shows) and
file placement (`PlaceBoxFiles`). The error then starts with "a filesystem
in the pool's box is read-only" or "a filesystem in the pool's box fails
with I/O errors", and keeps the tool's own text after it. It names a
filesystem and not the root, because it is shared by both pool providers:
a Docker pool's box is a container whose state trees are bind mounts. It is
matched by text because that is all a guest operation's exit carries.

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
- **Give the machine a fresh root that keeps its data volume
  (`engine.Upgrade`).** The pool's machine has no data volume, and the
  pool agent keeps nothing on one, so `Upgrade` refuses it on every driver
  and would keep nothing of the pool's if it didn't. Making the pool machine
  with a data volume, and moving the agent's state onto it, is a separate
  decision. A forced remove also takes a machine stuck starting, which
  `Upgrade` (stopped machines only) refuses.
- **Count a repair as held on any report after it (`LastSeenAt`).** A
  restarted agent that reports its host failed would then reset the
  count, and the second repair would restart the same bad disk again.
- **Escalate only after several restarts, or only once a bound has passed
  since the restart.** One restart that didn't hold is the evidence: a
  second on the same disk meets the same disk. The reconciler already
  decides when a repair is due (§2), and a second clock in the provider
  would have to be kept in step with it.
- **Name the root in the error.** The kernel's words don't say which
  filesystem failed, and on a Docker pool it is seldom the root.
- **Match the errno, not the text.** A guest operation's failure arrives
  as an exit status and the tool's stderr. No errno crosses the guest
  boundary.

## Deferred

- **A typed "guest not running" error from disco-vm** (archil's exit 125
  as `machine.ErrGuestNotRunning`), so the reconciler repairs at once
  instead of after the bound. That still waits on disco-vm (ADR
  26-12-01-798, Deferred). Revisit once disco-vm types it.
- **An archil delete that its own caller's traffic can't undo.** disco-vm's
  archil `Destroy` stops the sandbox, then revokes its port tokens, then
  deletes it. A token request between the stop and the revoke starts the
  sandbox again, and the delete is refused (§3). Revoking the tokens before
  the stop closes it, for a recreate and for a pool's delete alike. The same
  wake can restart a machine that a repair's stop just stopped, so that stop
  reports a failure for a machine that was stopped. Revisit once disco-vm
  revokes first, and take its pin.

## Consequences

- A pool that a restart doesn't mend is recreated on its next repair: for
  a broken host, about 9 min after it went offline, instead of never.
- A recreate loses the pool agent's state on every driver, as a lost
  machine does. It is the one pool repair that doesn't keep it. The pool
  registers anew under a new key.
- An error from a read-only or failing filesystem names it. The tool's text
  follows.
