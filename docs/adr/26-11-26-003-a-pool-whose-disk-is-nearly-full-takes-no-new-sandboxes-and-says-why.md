# 26-11-26-003 — A pool whose disk is nearly full takes no new sandboxes, and says why

- **Status**: Accepted (supersedes [0029](0029-sandboxes-have-no-per-sandbox-resource-requests.md)
  §2's "a pool that is genuinely out of disk fails the way any full disk
  fails a write" for new sandboxes; the rest of 0029 §2, no capacity gating
  on a sandbox's request or on the pool's reported `available*`, stands)
- **Date**: 2026-11-26
- Accepted by the owner, who chose on #1098 to land it with its
  implementation rather than on its own; merging that PR accepts it.
- **Issue**: [#1098](https://github.com/discobox-ai/discobox/issues/1098),
  split from [#1094](https://github.com/discobox-ai/discobox/issues/1094)
- **Relates to**: [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  §7 (no capacity gating, which still holds)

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
3. **The reason is typed.** The status report carries `unschedulableReason`,
   a sentence naming the free space, the disk's size and the threshold. The
   server keeps it on the pool row and returns it on the Pool resource, empty
   while the pool schedules. The agent's `disk` condition carries the same
   figures for display. No client decodes `conditions`.
4. **A create on such a pool fails at once, with the reason.** Placement
   finds a ready pool that is unschedulable and names a reason. It does not
   start a reconcile or wait out the placement budget, since neither frees a
   disk, and returns the reason. A pool that turns full during a wait ends
   the wait the same way.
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
- **Keep waiting, and only say why when the wait expires.** A full disk is not
  freed by waiting out the placement budget. The caller gets the same answer
  two minutes later.
- **Hysteresis around the threshold.** Deferred. The report runs every 30
  seconds and placement reads the latest one, so a pool sitting on the line
  flips at most once per report. Revisit if pools are seen flapping.
