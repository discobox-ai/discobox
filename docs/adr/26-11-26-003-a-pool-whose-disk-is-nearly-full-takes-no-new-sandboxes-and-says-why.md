# 26-11-26-003 — A pool whose disk is nearly full takes no new sandboxes, and says why

- **Status**: Accepted (supersedes [0029](0029-sandboxes-have-no-per-sandbox-resource-requests.md)
  §2's "a pool that is genuinely out of disk fails the way any full disk
  fails a write" for new sandboxes; the rest of 0029 §2, no capacity gating
  on a sandbox's request or on the pool's reported `available*`, stands.
  Amends [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  §4–5: the host failure is reported as the typed `host` health condition,
  not `conditions.host`. §3's "every condition is `ok` or `unknown`" amended
  by [26-12-10-928](26-12-10-928-a-git-cache-that-cannot-pack-recovers-its-stale-lock-and-reports-the-pool-impaired.md):
  an `impaired` condition does not hold schedulable)
- **Amended by**:
  [26-12-23-703](26-12-23-703-a-pool-at-its-machine-limit-takes-no-new-sandboxes-and-says-why.md):
  adds the `machines` condition, which the server also reads to hold automatic
  repairs. When it is the only hold, §4's check refuses a new box's first
  create and lets every other create through.
- **Date**: 2026-11-26; amended 2026-12-02, before it merged, by the owner's
  decision on #1098 that a full disk and a host that can't write are two
  conditions with two messages, and the agent derives schedulable from them
- Accepted by the owner, who chose on #1098 to land it with its
  implementation rather than on its own; merging that PR accepts it.
- **Issue**: [#1098](https://github.com/discobox-ai/discobox/issues/1098),
  split from [#1094](https://github.com/discobox-ai/discobox/issues/1094)
- **Relates to**: [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  §7 (no capacity gating, which still holds);
  [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  (a host that can't write is repaired)

## Context

0029 §2 removed every capacity check from placement: a pool out of disk "fails
the way any full disk fails a write". #1094 showed what that looks like. A VM
pool that never reclaimed its images went down to 140 MiB free of 98 GiB and
kept reporting `ready` and schedulable, so the server kept placing boxes on it
and each create failed somewhere deep in provisioning with an error that named
no disk. Nothing anywhere said the disk was full.

0029's objection was to a comparison of a box's declared request against a
stale snapshot of free space: it reserved nothing and caught only honest
callers. A pool whose own disk is nearly full is a different fact. It is the
pool's state, measured by its agent on every report, and it fails every
create on that pool, whatever the box asks for.

The principle that separates the two: **the control plane never decides
placement from resource figures it is sent; it obeys backpressure from the
component that observes the condition.** 0029 was right that the server must
not judge a pool by its reported `available*` values, which are stale and
overcommitted by design. But a pool or a box that has found it cannot take
more work has to be able to say so, and the server has to act on what it
says. A resource condition that should stop work is judged by the agent that
sees it, and reaches the server as a typed signal to obey, never as a figure
for the server to compare against a threshold of its own. A box is untrusted,
so a signal from a box may only ever hold back that box; a pool's, sent on its
authenticated status report, holds back the pool.

## Decision

1. **The pool agent judges its own disk, and pushes back.** On every status report it reads
   `statfs` on the project's data tree (the figure it already reports as
   `availableStorageBytes`) and calls the disk nearly full when the space an
   unprivileged writer can still use is under **the smaller of 5 GiB and 5%
   of the filesystem**. The server compares nothing with free space. The
   agent decides, as it already decides `ready` and `schedulable`.
2. **A nearly full pool is unschedulable, not not-ready.** It reports
   `schedulable: false` and stays `ready`. The server refuses every request
   into the boxes of a pool that is not ready, and on a Docker pool those
   boxes are where space gets freed. The first report after space is freed is
   schedulable again.
3. **Each thing the agent checks is its own typed condition, with its own
   message.** The status report carries `healthConditions`, a list of
   `{type, status, message, since}` (`pkg/poolhealth`), kept on the pool row
   and returned on the Pool resource. A full disk and a host that can't write
   are two kinds of state, so they are two conditions:
   - `disk`: `ok`, `low`, or `unknown` when it can't be measured. A low disk
     is a **hold**: the host is healthy, and takes no new box until space is
     freed. Its message names the free space, the size and the threshold.
   - `host` (26-12-01-798 §4): `ok` or `failed`. A host that can't write is a
     **failure**: the pool is also degraded, and the reconciler repairs it
     (798 §5), reading this condition, no longer `conditions.host`.

   **The agent derives `schedulable` from its conditions**: it reports it
   only while every condition is `ok` or `unknown`. The server never derives
   it, and reads the conditions only as signals: to repair a failed host,
   and to say why a create is refused. The `conditions` blob still carries
   diagnostics such as the disk byte figures and runtime, and the
   `sandboxEdge` verdict used for credential renewal.
4. **A create on such a pool fails at once, with the conditions' messages.**
   Placement finds a ready pool, in service, that isn't schedulable and
   reports conditions that aren't ok. It doesn't start a reconcile or wait
   out the placement budget, and returns their messages, one per condition.
   No wait frees a disk, and a host's repair (4.5 min) outlasts the wait
   (2 min), so failing at once only says sooner, and more truly, what the
   wait would end in. Which condition it is doesn't matter to placement. A
   pool that becomes held during a wait ends the wait the same way. A pool
   being made or replaced (`registering`) is waited for, whatever its
   previous agent last said, and the API shows its conditions only while it
   is ready and in service, as placement reads them.
5. **A machine pool is held too.** Its boxes' disks are its driver's, but the
   pool machine's own disk holds the Git cache, the origins and each box's
   records, and a create fails without them. Its reason names the pool
   machine's disk and does not tell anyone to free space inside boxes.

## Rejected

- **Report the pool not-ready.** This is what the issue first asked for. It
  makes every box already on the pool unreachable (exec, files, console)
  until space is back, and those boxes are where it is freed.
- **A fixed threshold** (2 GiB or 5 GiB on every disk). A fixed 5 GiB holds a
  small disk while most of it is free. A fixed 2 GiB, or 5% on its own, lets
  a large disk keep placing boxes until a few hundred megabytes are left.
- **Leave the reason in the opaque `conditions`.** A client reading one key of
  an undocumented blob depends on a contract the API document doesn't state,
  and the placement wait can't tell a full disk from a pool on its way up.
- **One `unschedulableReason` field on the pool.** This ADR's first version.
  It names one reason while the agent can hold a pool for two different
  kinds of state at once, a hold and a failure, and it put the disk's words
  where a host failure's would also be read. Typed conditions keep each
  state's status and message apart, and leave `schedulable` the agent's.
- **Make the existing `conditions` blob itself the typed list.** The cleaner
  final shape, but the server would have to read both forms while agents of
  earlier releases still report the blob. A new field avoids that.
- **Leave the host failure without a message to the creator, waiting.** The
  repair takes longer than the placement wait, so the caller would get a
  timeout that names neither the host nor its repair.
- **Keep waiting, and only say why when the wait expires.** A full disk is not
  freed by waiting out the placement budget. The caller gets the same answer
  two minutes later.
- **Hysteresis around the threshold.** Deferred. The report runs every 30
  seconds and placement reads the latest one, so a pool sitting on the line
  flips at most once per report. Revisit if pools are seen flapping.
