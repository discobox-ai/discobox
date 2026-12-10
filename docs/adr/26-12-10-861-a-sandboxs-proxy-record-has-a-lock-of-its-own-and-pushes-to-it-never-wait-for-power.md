# 26-12-10-861 — A sandbox's proxy record has a lock of its own, and pushes to it never wait for power

- **Status**: Accepted with #2343
- **Date**: 2026-12-10
- **Issue**: [#2330](https://github.com/discobox-ai/discobox/issues/2330)
- **Preserves**: the rule that a push writes nothing for a sandbox with no
  container, or an archived one, and answers `ErrNotFound` for the proxy's
  parts (the control plane's create carries them and checks them again
  afterwards); the reaper's look, under the power lock, that still finds no
  container before it removes a record; the power lock across the two agents
  of a handover ([26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md) §4).
- **Relates to**: [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md),
  whose 5-minute call deadline is the timeout in the Context below, and
  which deferred a shorter deadline for `Update` because an update waited on
  the power lock (Consequences).

## Context

Every push to a sandbox's proxy record goes through
`updateSandboxProxyPolicy` (`pool-agent/sandboxruntime/runtime.go`). The
record is the sandbox's entries in the proxy's secrets file: sentinels, raw
sentinels, routes, generations, egress, passthrough, gateways and the
credential environment. That function takes the sandbox's **power lock**
first. The secret-environment half of the same request
(`updateSandboxSecretEnv`) and the runtime-config redelivery after a sentinel
push (`redeliverRuntimeConfig`) take the power lock too. The control plane
sends the secret environment with every sentinel push
(`server/internal/resources/sandboxes/secrets.go`, `pushSandboxSentinels`),
so the whole request waits for whatever power operation holds the lock.

On 2026-12-09 a wedged start held one box's power lock for about 20 minutes
(#2319). The server's sentinel updates for that box timed out every 5
minutes, so credential and policy changes could not reach the box's proxy
until the start let go. #2319 bounds a start, but any long power operation
still delays them.

The power lock does two jobs for these pushes (`pool-agent/REVIEW.md`, "A
sandbox's proxy record"):

1. **It orders a push against a removal of the record.** Delete, archive and
   the material reaper remove the record under the power lock. A push
   writes only while the sandbox has a container, and the reaper finds
   sandboxes only through their material records. So an entry written after
   a removal would never be reaped.
2. **It holds across processes.** It is a file in the pool's lock tree, so it
   also excludes the other agent of a handover. `proxyagent`'s
   `secretsFileMu` holds only within one process.

The runtime-config document needs the power lock for a different reason.
Deciding it reads and writes `runtime-config.json`, and only the power lock
orders that write against the other agent of a handover. A push that wrote
the new secret environment into the record directly, without the power lock,
could be overwritten by that agent's boot deciding from the old record. The
change would then be lost for good.

## Decision

1. **The proxy record has a lock of its own.** Each sandbox gets a
   proxy-record lock: a file of the pool's lock tree (`<id>.proxy` beside
   `<id>.power` and `<id>.boot`), locked with `handover`, with this process's
   semaphore in front of it, as the power lock is. Every push takes it, and
   only it, to write the sandbox's parts of the proxy record: egress,
   gateways, sentinels and the credential environment. Under it, the push
   looks for the sandbox's container and its archive marker. It writes
   nothing if there is no container or the sandbox is archived, as before.
2. **Every removal of the record takes both locks, the power lock first.**
   Delete, archive, the material reaper and the machine runtime's removals
   already hold the power lock. They take the proxy-record lock around the
   record's removal (`RemoveSandboxPolicy`, `RemoveSandboxMaterial`). The
   reaper tries it, as it tries the power lock, and takes its look for a
   container under both. The order is always power then proxy record. A push
   never waits for the power lock while it holds the proxy-record lock, so
   the two cannot deadlock. A removal removes the container before it takes
   the proxy-record lock. A push that looked first finishes before the
   removal, and one that looks after finds no container. Nothing is written
   after a removal.
3. **The secret environment is a pool record, like secret metadata.** A
   push writes it to `secret-env.json` in the sandbox's tree root, beside
   `secret-metadata.json` and `file-secrets.json`, under the proxy-record
   lock. The credential environment and secret metadata are written in the
   same step. Deciding the runtime-config document reads the secret
   environment from that record, as it reads raw sentinels from the secrets
   file and metadata from its record. A create writes the record from its
   request. A sandbox from before this decision has no record, and its
   document keeps the secret environment it already holds. A push writes
   `runtime-config.json` only by deciding it under the power lock (§4),
   never without it, so nothing it sends can be lost to another agent
   deciding from an older record.
4. **The runtime-config redelivery steps aside for a held power lock.**
   After a push that changed what the document reads (sentinels or the
   secret environment), the push tries the power lock. If it gets it, it
   delivers the document now, or records it for a sandbox that is not
   running, as before. If anything else holds the lock, the push returns at
   once, without a bounded wait. The holder can be a power operation, the
   status poll's own convergence, a reaper, or another push's delivery. A
   create or start ends in its own delivery, and a delete or archive in no
   sandbox. Any delivery decides the document again and picks up the new
   records. If the holder delivered before the push landed, or delivers
   nothing, the status poll's convergence decides again within one poll (15
   seconds) of the lock being free. The new document differs from the one
   the sandbox applied, so convergence delivers it. A short wait for the
   lock would save at most one poll in the cases where a quick holder (the
   poll itself, a reaper) has it, and still return without delivering when a
   power operation has it, so it is not taken.

5. **A send checks its whole delivery after it lands.** A push now lands
   while a replacing create holds the power lock: on a Docker pool before the
   create removes the old container (its image pull included), on a machine
   pool for the whole create. The create's staging then writes its own
   request's sentinels, secret environment and metadata over the push's. The
   control plane already checked, after every send, the grants and value
   generations it sent against the bindings as they are by then
   (`markSentinelsIfStale`), and marks the sandbox's delivery again if they
   differ. That check now compares everything a send carries: the sentinels,
   the secret environment, the raw bindings and the metadata too. A create's
   check runs whether the create succeeded or failed: one that fails after
   its staging, with the old box still running, has written over the push
   just the same. So the last delivery always follows the last send that
   read the bindings, whichever part changed.

The proxy sees a change as soon as the push writes it. The sandbox's own
document follows within one poll of the power lock being free.

## Alternatives rejected

- **Gate the write on the material record, under a cross-process lock on
  the secrets file** (the triage's second shape). The gate would be "the
  material record exists" rather than "a container exists". A create stages
  its material before its container exists, so a push could then land
  between the create's registration and its container. A replacing create's
  stale request would then overwrite it. The container gate puts every push
  that lands after the create's own registration. The server already handles
  the `ErrNotFound` it gets before then. A lock on the whole secrets file
  would also serialize every sandbox's pushes behind one another.
- **Keep the redelivery on the request path.** The proxy would see the
  change at once. But the request would still wait for the power operation,
  and the server would keep timing out and retrying an update its pool had
  already taken.
- **Move the redelivery into a goroutine that waits for the power lock.**
  It is lost if the agent restarts or hands over while it waits, and it
  duplicates convergence, which already decides the document again on every
  poll.
- **Write the new secret environment into `runtime-config.json` under the
  in-process runtime-config lock alone.** Another agent of a handover,
  deciding under its power lock from the record it read before, could
  overwrite it. A separate record that every decision reads cannot be
  overwritten that way.
- **Take the proxy-record lock in a create's staging too.** A create already
  holds the power lock, which every removal needs, and the lock would not
  order the writes by age: a create's request older than a push still lands
  after it. The control plane orders them instead (§5; egress and gateways
  are pushed again after every create, `updateAfterCreate`).
- **Have a push wait for a create, but not for a start.** It would keep the
  old ordering for creates, but the pool would need a second mark to tell a
  create holding the power lock from a start, and a create's image pull is
  as slow as a start.

## Consequences

- A sentinel, policy or secret-environment push reaches the proxy while a
  start, archive or any other power operation holds the sandbox's power lock.
  It waits only for another push or removal of the same sandbox's record.
- While anything holds the sandbox's power lock when a push lands (a power
  operation, or the poll's own convergence, a reaper or another push's
  delivery), the sandbox's own copy of the secret environment and raw
  sentinels lags the proxy by up to one poll after the lock is let go. The proxy swaps by sentinel, so a value bound behind an
  existing sentinel is live at once. A variable newly added to the
  environment appears in the sandbox once the document is delivered.
- `forgetLocks` and the lock-file reaper also remove a sandbox's
  proxy-record lock file.
- `pool-agent/REVIEW.md`'s two proxy-record rules name the proxy-record lock
  rather than the power lock.
- 26-12-05-248 deferred a shorter deadline for `Update` because "an update
  waits on the power lock, which a healthy start holds through its boot".
  That premise no longer holds for a push of egress, gateways, sentinels or
  the secret environment; it still holds for a harness-change reservation,
  which takes the power lock. Shortening the deadline is left to a decision
  of its own. A cut push now waits on the proxy-record lock rather than the
  power lock, so `server/providers/REVIEW.md`'s rule about a cut call that
  stays queued still applies.
- A pool agent rolled back across this decision and then forward again
  can leave a stale `secret-env.json`. Such a rollback is done only by hand
  or by a repair, which makes the machine anew (`pool-agent/DESIGN.md`, "No
  downgrade across slots without a repair"). An older agent's pushes in that
  window write the document's record, not `secret-env.json`. Once rolled
  forward, deciding reads the file as it was before the rollback, so a
  running box's own document can return to the secret environment pushed
  before it. The proxy is unaffected, since every agent writes the secrets
  file. The box is whole again at its next start, or at the next push of its
  bindings: the control plane sends the whole sentinel set, environment
  included, each time a box comes up (`cameUp`). Stamping the file to tell
  it from a newer document was rejected: the stamp has to be the document's
  revision, read and written apart from the power lock, which brings back
  the cross-agent race §3 removes.
- During the one handover from an agent without the proxy-record lock to one
  with it, the old agent's removals take only the power lock and the new
  agent's pushes only the proxy-record lock. A push that lands after such a
  removal leaves an entry no material record names. It names a sandbox that
  is gone, whose client certificate went with it, so nothing can use it. It
  is accepted.
