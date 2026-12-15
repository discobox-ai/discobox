# 26-12-08-241 — A pool whose in-place apply keeps failing is recorded, and one failing on its host is repaired

- **Status**: Accepted with #2258 (amends [26-10-24-953](26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
  §5: a running pool is still never taken down over its bundles, and the
  next reconcile still tries again, but the failures are counted on the
  pool, shown on it, and one the server sees is its host's is repaired;
  amends [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  §5: a host failure is also one the server observed in an apply, not only
  one the agent reports)
- **Date**: 2026-12-08
- **Issue**: [#2246](https://github.com/discobox-ai/discobox/issues/2246)
- **Relates to**: [26-12-01-848](26-12-01-848-a-pool-repair-that-did-not-hold-recreates-the-machine.md)
  (the recreate a repair that did not hold escalates to, and §4's naming of
  a failed filesystem), [26-11-14-624](26-11-14-624-after-an-upgrade-the-server-is-not-ready-until-its-pools-are.md)
  and [26-12-02-231](26-12-02-231-health-carries-the-last-error-of-each-pool-it-waits-on.md)
  (the upgrade watch that hears a kept box today),
  [26-11-26-003](26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)
  (the agent derives schedulable; the server never does).

## Context

Two pools on one server were "still upgrading" for more than a day, and
both read `active`, ready and schedulable (#2246):

- **boxd.** The machine's root had been read-only since 2026-11-26. Every
  in-place apply failed placing the box's tree (`make the pool's identity:
  … place the tree in /: boxd: copy into /: exit 2: tar: …: Read-only file
  system`), about 3,264 times in a day. The pool ran an agent from before
  the host write check (26-12-01-798 §4), because the bundles that carry
  the check could not be copied onto the root. So it reported no `host`
  condition, and §5's repair never fired.
- **archil.** A feature step failed (buildkitd could not restart, #2245) on
  every apply, 114 times.

At `f8e2beb35`:

- discovm (`server/providers/discovm/poolmachine.go`) and dockerworker
  (`applyMovedPoolBundles`, `server/providers/dockerworker/engine.go`) keep
  a running pool's box when its moved bundles fail to apply, as 953 §5
  says. They call `sandbox.ReportBoxKept` and return nil.
- The reconciler hears the kept box (`WithBoxKeptReporter`,
  `server/internal/resources/pools/reconciler.go`) only for the upgrade
  watch, which holds it in memory while it waits on the pool (26-12-02-231).
  The pass settles a success and clears any failure. Nothing counts the
  failures, keeps them across a restart, or shows them on the pool.
- Every retry closes placement before the apply (`begin`, `registering`)
  and the settle reopens it (`active`), so `StateChangedAt` moves on every
  pass. 26-12-01-798 measures its bound from that clock, so even a host
  failure measured from it would never come due.
- `poolruntime.filesystemFailure` (26-12-01-848 §4) names a read-only or
  failing filesystem in the error's text. It is text only: nothing typed
  reaches the reconciler. It is matched on any step's output, a feature
  step's included.

## Decision

### 1. The pool records a kept box, and a settle without one clears it

The pool's row gains `applyFailure`, written by the pool reconciler alone,
on the write its pass ends with:

- `since`: the first pass of the current run that kept the box,
- `failures`: how many passes in a row kept it,
- `reason`: the latest pass's reason, as the provider reported it, bounded,
- `hostSince`: while the latest pass's failure is the host's (§3), when
  the run's latest stretch of such failures began; absent otherwise,
- `repairedAt`: when the reconciler last repaired the pool while the
  record stood (§4).

A pass that keeps the box adds to the record, whether it settles or fails
(a moved outbound routing fails it, `ErrPoolConfigApply`). A pass that
settles without keeping it clears the record: its apply succeeded, or
there was nothing left to apply, or its repair provisioned the box anew. A
pass that fails without keeping it leaves the record as it was. It is
persisted, so a server restart neither resets the count nor forgets the
reason. It is not intent: new intent leaves it, and the next pass's apply
says whether it still fails.

The record is on the pool's API read, for an admin, and is left out of the
read a discobox gets of its pool, as every pool error is.

### 2. A kept box is shown as itself, and the pool stays in placement

The record is shown where a pool's own message is, after a reconcile
failure or a wait for the pool to come up: `admin pool ls`'s message,
`admin pool get`, and the console's pool card, which name since when, how
many attempts, since when on the host, and the latest reason. The pool's
`errorMessage` is not written. It says a reconcile failed, and is read so:
the upgrade watch says "its reconcile failed" over it, and a create whose
wait on the pool runs out says "the pool's last reconcile failed". A pass
that kept the box settled. The state stays `active`.

The pool stays in placement. It still serves the agent and bundles it last
provisioned, which took sandboxes before the apply was tried. What failed is
the move to new ones, and the agent alone says whether its pool takes
sandboxes (26-11-26-003).

The upgrade watch is unchanged: it still holds the pool while its box is
kept, with the reason (26-12-02-231).

The issue asked for a pool whose apply fails for a reason not its host's to
be marked degraded after a bound, so it stops looking ready. This decision
departs from that: such a pool is shown from its first failure, with no
bound, and its `ready`, `health` and `degraded` are left as its agent
reports them. Nothing reads `degraded`: not placement, not the CLI, not the
console. Setting it would change nothing an admin sees. What does make a
pool look not ready, `ready` and `health`, is what placement reads, so
lowering them takes the pool out of placement, which this section rejects.
The record is the pool's own word on it instead.

### 3. A failure to place the box's own tree on a filesystem that refuses it is the host's

A failure is the host's when the step that failed is placing the box's own
tree into the box (`provisioner.Place`: the copy, and the restore of the
modes of the directories it placed), and the error or the output it shows
has the kernel's text for EROFS or EIO (26-12-01-848 §4's
`filesystemFailure`). `provisioner.Place` returns a typed `*PlaceError`, and
`poolruntime` marks such a failure `sandbox.ErrPoolHostFilesystem`, in
`ProvisionBox` (through `provisionError`) and `PlaceBoxFiles`. The
reconciler reads the mark on the reason the provider reports with the kept
box, and records `hostSince`.

Only placement counts. The tree is the pool's own files, written by root
into the paths discobox owns, so a refusal there is the filesystem's. A
feature step's output can show the same words for a mount it chose to make
read-only, so the apply and units steps' output is still named in their
error (848 §4), and is never host evidence.

The evidence is the server's own: the agent that would report the failure
is the one the read-only root cannot take.

### 4. A host failure seen in an apply is repaired, on its own clock

`Pool.HostFailure` is the agent's failed `host` condition, as before, or,
when there is none, a standing `applyFailure` with a `hostSince`. Every
reader of it takes both:

- **The reconciler's repair** (26-12-01-798 §5) repairs the pool once that
  failure has lasted longer than `poolHostRepairAfter` (three heartbeat
  timeouts, 4.5 min), on a fresh report of
  a ready or not-ready pool, as for the agent's condition. The bound is
  measured from the latest of the record's `hostSince`, its `repairedAt`
  and the server's start (`HealthCheckStartedAt`). Not the run's `since`: a
  run that failed otherwise for a day, then once on the host, has not
  failed on the host for a day. Not `StateChangedAt`: every failed apply
  moves it, and the bound would never come due. A repair while
  the record stands sets `repairedAt`, written by the repair's own `begin`,
  so repairs over it are at least one bound apart, and a restart does not
  reset the pacing.
- **A repair that held** (26-12-01-848 §1) needs a pool whose host has not
  failed. A restarted machine whose root is still read-only fails the next
  apply the same way, the record stands, and the next repair recreates the
  machine. A restart that mends the root lets the repair's own provisioning
  succeed, and that settle clears the record.

An `applyFailure` with no `hostSince` repairs nothing (§2).

## Alternatives rejected

- **Count on the provider's runtime record** (discovm's `poolRuntimeState`,
  as 848's repair count is). Two providers keep a box, and the reconciler
  is the one that hears both, decides repairs and writes the pool's error.
  A record per provider would be two records for one fact, with the
  reconciler reading neither.
- **Show the failure as a health condition** (`bundles` beside `disk` and
  `host`). Health conditions are the agent's own report, rewritten on every
  heartbeat (26-11-26-003). A server verdict there would be overwritten
  every 30 s, or need a second writer on a field that has one.
- **Write the record as the pool's `errorMessage` past a bound.** Every
  surface already shows it, but every reader also takes it to mean the
  reconcile failed (§2), and would say so of a pool whose reconcile
  settled.
- **Mark the pool degraded past a bound** (the issue's ask). Its
  `degraded` is the agent's, rewritten on every report, and read by
  nothing; one derived on the server's read would change nothing an admin
  sees. Lowering `ready` or `health` instead is taking it out of placement,
  below.
- **Take a pool out of placement past a bound.** Every failed upgrade
  would become an outage of the project's pool, for a pool that still runs
  what it ran before the upgrade. Placement reads the agent's word alone
  (26-11-26-003).
- **Take a pool whose apply failed on its host out of placement at once.**
  A second source for `schedulable`, the server's, beside the agent's.
  The repair closes placement while it runs. An agent new enough to check
  its host takes the pool out on its next report anyway.
- **Treat EROFS or EIO in any step's output as the host's.** A feature
  step writing to a mount it made read-only prints the same words, and
  would restart the pool and every box on it over a step's own mistake.
- **Measure the host bound from `StateChangedAt`, and stop closing
  placement on a retry.** `begin` closes placement because the apply
  restarts the agent: a stale ready report from the old agent must not
  admit work while it does. Leaving it open would trade a clock for that.
- **Leave pools whose repair would recreate an edge-fenced machine out of
  it** (#2173, a recreate strands the boxes fenced to the old machine's edge
  host). The agent's own `host` condition already leads to the same repair
  and recreate on those pools. Excluding only the server-observed evidence
  would leave the old-agent pool, the one that cannot report, as the one
  never repaired. #2173 is fixed in the recreate.

## Deferred

- **Backing off a retry that keeps failing.** Every pass still re-runs the
  apply, and closes and reopens placement around it, about once a minute
  on the drift scan. A backoff needs the reconciler to tell the provider to
  skip its apply, which is a new parameter on `sandbox.PoolRuntime` and
  every implementation. Revisit if a failing apply's load, or its moments
  with placement closed, are seen to cost a pool its sandboxes.

## Consequences

- A pool whose apply keeps failing says so on its row from the first
  failure (`applyFailure`), and in the CLI's and the console's views of it.
- A pool whose root refuses the box's own tree is restarted 4.5 min after
  its first failure there, whatever agent it runs, and recreated on the next
  repair if the restart did not mend it.
- A pool whose apply fails for any other reason keeps taking sandboxes,
  reads ready, and is never repaired or marked degraded over it: it is
  shown failing, with no bound.
