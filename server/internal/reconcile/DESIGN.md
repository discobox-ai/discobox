# Reconcile Engine

A small level-triggered reconciliation core, and the only runner of resource
lifecycle work. There is no job queue: callers **mark a resource dirty** and a
registered **reconciler** converges it by reading the latest persisted state.

```mermaid
flowchart LR
    api[API intent] --> dirty[(dirty set)]
    watcher[watcher / drift event] --> dirty
    timer["MarkDirtyAt (at T)"] --> dirty
    scan["periodic scan (drift)"] --> dirty
    dirty --> runner["runner (claim + lease)"]
    runner --> reconciler["Reconciler.Reconcile(id)"]
    reconciler -- "failure: re-mark with backoff" --> dirty
    reconciler -- "success: delete row (unless re-marked)" --> dirty
    reconciler -- "success + Result.RequeueAt: keep row, arm it" --> dirty
```

## Concepts (all of them)

- **Reconciler** — one per resource type. `Reconcile(ctx, id) (Result, error)`
  reads current desired + observed state from the store and converges. It must
  be idempotent; it may block for the duration of the work. The id is opaque to
  the engine; the registering package defines its shape.
- **Result** — what a successful reconcile reports beyond "no error". The zero
  value settles. `Result.RequeueAt` (helpers `RequeueAt(at)`,
  `RequeueAfter(d)`) asks to run again at an instant only the reconciler can
  know, and is the **only** way for it to schedule its own re-run (see
  Self-marking).
- **Dirty set** — the `reconcile_dirty` table, one row per
  `(resource_type, resource_id)` that may need attention. Marking is coalescing
  by construction (primary-key upsert): a thousand marks while a reconcile is
  queued collapse into one row.
- **Engine / runner** — every node runs one `Engine` over the shared database.
  `New` migrates the table, `Register` installs reconcilers (before `Start`),
  `Start` launches the claim, lease-renewal, and scan loops, `Stop` waits for
  in-flight reconciles. No leader election: nodes are competing consumers, so
  multi-node scales out rather than merely failing over.

There are deliberately no job types, payloads, priorities, results, terminal
observers, or max-attempt counters. A reconcile's "payload" is the resource id;
its "result" is the status it writes on the resource; its retry policy is
"stay dirty with backoff until convergence succeeds".

## Marking

```go
MarkDirty(ctx, "sandbox", id)              // reconcile as soon as possible
MarkDirtyAt(ctx, "sandbox", id, at)        // reconcile no earlier than `at`
MarkDirtyTx(ctx, tx, "sandbox", id)        // MarkDirty in the caller's transaction
MarkDirtyAtTx(ctx, tx, "sandbox", id, at)  // MarkDirtyAt in the caller's transaction
MarkDirtyDrift(ctx, "pool", id)            // drift mark: never cuts a failure backoff
MarkDirtyDriftTx(ctx, tx, "pool", id)      // MarkDirtyDrift in the caller's transaction
```

A mark made in a `store.Transaction` is written just before the commit, after
the transaction has taken its other locks, and the marks of one transaction are
written in order of type and then ID. Two transactions that mark the same rows
therefore cannot deadlock, and a writer may mark at any point
([store lock order](../store/REVIEW.md#lock-order)). A mark that fails fails the
transaction at its commit, not at the call.

`reconcile.MarkTx(ctx, tx, type, id)` is `MarkDirtyTx` for a writer with no
engine — a database upgrade, which runs before one exists — and
`reconcile.MarkAtTx` its timed form, for a writer below the engine arming a
timer in its own transaction: the store, at a binding's expiry. A mark for a
later instant needs no wake; the engine's poll claims it when due. The
upgrade creates the table (`reconcile.Migrate`) so such a mark always finds it. It writes the same
mark, which the engine claims from the table once it starts; anything running
beside an engine marks through the engine, so it is woken.

`reconcile.ForgetTypeTx` deletes every mark of a type that no server in the
cluster registers any longer. Without it, those rows would be listed as
pending forever. The caller decides when no server still claims the type. For
example, the harness configs job that moves what save-back saved calls
`ForgetTypeTx` once no live server is below `ServerLevelNoSaveBack`.

- The `Tx` forms take the caller's transaction so a write and the dirty mark
  it earns commit atomically (transactional outbox): an intent write, or an
  observation whose mark nothing else would re-find if it were lost.
- Every mark bumps the row's `seq`. `seq` is how the engine detects "marked
  again while a reconcile was already running" (see Completion).
- A mark wakes this node's claim loop at once; otherwise the loop polls every
  `PollInterval`.
- `MarkDirtyAt` is the timer primitive **for other resources**. Marking earlier
  than an existing `not_before` pulls the row forward; marking later never
  pushes it back. A reconciler's own timer is `Result.RequeueAt`, which assigns
  `not_before` outright — pull-forward would let one stale past value pin the
  row as permanently claimable.
- `MarkDirtyDrift` is for observers ("the world may have moved"), not new
  intent: watchers, and the engine's own periodic scan. It differs only on a failing row (`attempts > 0`): it does not pull
  `not_before` forward, so watchers of a broken resource cannot cancel its
  backoff and turn it into a hot retry loop. It still pulls an armed
  `RequeueAt` timer forward. Intent marks (`MarkDirty`, `MarkDirtyTx`) always
  preempt a backoff.

### Self-marking

A reconciler must never mark the resource it is currently reconciling. Every
mark variant rejects it with `ErrSelfMark`, detected from the in-flight
resource the engine puts on the reconcile context — so it is caught however
deep in the call stack the mark is made.

This is a correctness rule, not style. Completion deletes the row under a `seq`
guard, and a self-mark bumps `seq`, so the delete misses **every time**: the row
survives, `attempts` resets to 0, and it is re-claimed with no delay and no
backoff. It is an unbounded hot loop, not a slow retry. Marking a *different*
resource stays ordinary — that is how work propagates.

Return `Result.RequeueAt` instead. The engine arms the row it already holds,
under the same `seq` guard, so newer intent still wins.

## Claiming and leases (multi-node)

Rows are claimed opportunistically by any node, only for types with free
per-node concurrency:

1. Select up to 8 candidate rows, oldest `not_before` first: `not_before <= now`
   and unclaimed **or lease expired**, and not in flight on this node (its own
   lapsed claim is never taken again while its run has not returned).
2. Atomically claim one: `UPDATE ... SET claimed_by=me, lease_expires=now+lease
   WHERE resource_type=? AND resource_id=? AND seq=? AND not_before <= now AND (claimed_by IS NULL OR lease_expires < ?)`.
   RowsAffected = 1 wins; 0 means another node got it, or a settle armed it
   for the future since the read — try the next.
3. The runner renews the leases of the rows it is executing, and only those
   (`UPDATE ... WHERE claimed_by=me AND resource_id = ?`, one statement per
   row), every third of the lease interval. Not one statement for several
   rows: on PostgreSQL it locks them in scan order, holding each while it
   waits on the next, and deadlocks with a transaction that marks two of
   them in another order (an intent marks `sandbox/X` then `sandboxPower/X`;
   a secret change marks many `sandboxSentinels` rows). A claim whose settle write failed is not
   renewed: it lapses at its lease and the row is claimed again, and the
   failed write is logged.

**Fencing.** Each run has its own context, canceled (`errFenced`) when its
claim is no longer provably this node's. Cancellation is cooperative: a run
stops when its reconciler next checks its context, so the guarantee is only
as tight as the reconcilers' attention to it (bounded provider calls, no
work started after `ctx` ends). A reconciler cannot yet tell a fence from a
shutdown: the writes some make under `context.WithoutCancel` to record a run
cut short (a sandbox's teardown error and pool wait, a pool's restart) are
still made after a fence, onto a resource another server may now be running
(#2417).
A run is canceled once (`claim.fenced`): its lapse is not re-armed, and a
lapsed claim is still renewed until the run returns, so no other server
takes the row while it winds down; a claim found lost is not renewed again.

A claim is held by the cluster's hold rule ([cluster](../cluster/DESIGN.md),
Lease) and under its clock requirement (Clocks): the servers' clocks within
5s of each other, and no server frozen mid-run. The engine's own budget is
looser, a third of its 30s lease less the time a canceled run takes to stop,
so the cluster's 5s is what a deployment must meet.

- **Lapsed**: a claim counts as held until a third of the lease before the
  lease it last wrote expires (two thirds of the lease from the renewal's
  start). One renewal (a statement per row) covers every row in flight. A
  row's statement that fails, or has not answered in a third of the renewal
  interval, is left out, the rest are still renewed, and the renewal is
  tried again within a second (a fifth of the interval, at most 1s), so a
  hold outlasts several attempts. Renewals start an interval apart, each
  timed from the last one's start, and a whole renewal is bounded by the
  interval less one statement's bound (two ninths of the lease), so the last
  row of one lands a ninth of the lease before the hold the previous one
  wrote ends: rows in flight (up to the sum of the types' concurrencies)
  times a statement's round trip has to fit in about 6.7s, or the rows it
  does not reach lapse. A claim not renewed by its lapse has its run
  canceled; the remaining third of the lease is what the run has to stop in,
  and the margin for the servers' clocks, before any other node can claim
  the row. Two differences from the cluster's leases: a statement is waited
  on for a third of the renewal interval (a ninth of the lease, about 3.3s
  at 30s) rather than a sixth of the TTL (2.5s at 15s), so the ten seconds
  between a missed renewal and the lapse still hold several attempts (the
  retry is 1s in both); and an attempt is not cut off at the lapse. One that
  answers after the lapse fired finds the run already canceled, and the
  lease it wrote is measured from its start, so it cannot extend the hold.
- **Settles are bounded** by the lease (`settleContext`), on a context of
  their own rather than `e.ctx`, so a settle written while the engine stops
  still lands. A row stays in flight until its settle is written (below), so
  a settle hung on a dead connection would otherwise hold its type's
  concurrency until TCP gives up. One that times out fails like any other.
  Its limit: a settle timed out on the client can still be applied later
  (pgx closes the socket without a cancel request, and a statement waiting
  on a lock runs once it gets it). By then the row is out of flight with
  this node's expired claim on it, so this node may claim it again, and the
  late settle clears that claim (another server can then run the row at the
  same time) or deletes the row under the new run. It takes a settle stalled
  for a whole lease (#2418).
- **Lost**: a row's renewal that touches no row finds the claim gone, and
  cancels its run at once; the claim is not renewed again (`claim.lost`).
  A claim is lost only past the lapse's margin (clocks further apart than a
  third of the lease, or a claim cleared outright), so the two runs can
  overlap by up to a renewal interval: the backstop, not the common path.
- A fenced run is **released as a failure**, whatever it returns (cut short,
  its success says nothing): `attempts++`, `last_error` names the fence,
  followed by the run's own error if it failed too, and
  `not_before` backs off, so a node that keeps losing its hold neither
  hot-loops the row nor hides it from the jobs view. Every settle (success
  delete, requeue, failure release) is guarded by `claimed_by = me`, so a run
  never settles a row another node holds; a lost claim's release writes
  nothing.
- A row stays **in flight until its settle is written**, and this node never
  claims a row in flight (step 1): `claimed_by` names the node, not the claim,
  so a settle landing after this node claimed the row again would clear that
  newer claim or delete its row.

Worker identity is a per-process id (hostname + random suffix); the server
passes its cluster member's run id ([cluster](../cluster/DESIGN.md)), so a
claim names the server run holding it, and a restarted server never renews
its dead run's claims as its own. A dead node's rows become claimable when their
lease expires — no separate stale-job scanner, no orphan state, no leader.

**Single-node optimization**: `Options.SingleNode` clears every claim at
startup, because no other process can hold a valid lease, so rows claimed by a
crashed previous run are claimable at once instead of after their lease. The
server sets it on SQLite only (`internal/server/router.go`): on PostgreSQL
other servers may share the database (ADR 26-12-08-417), and their claims are
theirs until they lapse. It also turns off the lapse, as the cluster's
SingleNode keeps a hold from lapsing: with no other process to fence against,
renewals timed out behind a long write (SQLite has one write connection) are
tried again and cancel nothing. The attempt bound, lost-claim detection,
`notInFlight` and the `claimed_by` guards stay in both modes. Nothing else
branches on it.

## Completion, failure, re-marks

```mermaid
stateDiagram-v2
    [*] --> Dirty: mark (upsert, seq++)
    Dirty --> Claimed: claim (not_before ≤ now, lease set)
    Claimed --> [*]: success ∧ zero Result ∧ seq unchanged (row deleted)
    Claimed --> Armed: success ∧ Result.RequeueAt ∧ seq unchanged
    Armed --> Claimed: not_before reached
    Armed --> Dirty: mark (seq++, pull forward)
    Claimed --> Dirty: success ∧ seq bumped mid-run (re-run)
    Claimed --> Dirty: failure (attempts++, not_before = now + backoff)
    Claimed --> Dirty: lease expired (node died, any node may claim)
    Claimed --> Dirty: fenced (claim lost or lapsed; run canceled, released as a failure)
    Dirty --> Dirty: re-mark (seq++, coalesced into same row)
```

- **Success** → `DELETE WHERE key AND seq = <claimed seq> AND claimed_by = me`.
  If the delete hits 0 rows, the resource was re-marked mid-run (or the claim
  was lost); the claim is released if still held and the row stays dirty,
  so the reconciler runs again and observes the newer state.
  This is the entire supersede story — no generation-assert pre-checks, no
  successor-cancellation rules.
- **Success + `RequeueAt`** → the row is kept and `not_before` is **assigned**
  (not pulled forward): the reconciler just read the resource, so it is the
  authority on when it next needs attention. Same `seq` guard (plus
  `claimed_by = me`), so a mid-run mark makes the update miss and its own
  earlier `not_before` stands — intent beats the timer.
- **Failure** → release the claim, `attempts++`, `last_error = err`,
  `not_before = now + backoff(attempts)` (`BackoffBase` doubling per failure,
  capped at `BackoffMax`). The row stays dirty until a reconcile finally
  succeeds, which resets `attempts` and clears `last_error`. This also serves
  as flap damping for hot resources: a resource that keeps failing backs off
  automatically. There is no attempt cap. The schedule is `Backoff`, with
  `DefaultBackoffBase`/`DefaultBackoffMax` when the options leave it unset.
- A success resets `attempts`, so a failure that recurs across clean passes
  (a provider call that succeeds, then a timer that finds it did not work) is
  not paced by the engine. A reconciler that needs that pacing counts the
  failures on its own resource and returns `RequeueAt` from the same
  `Backoff` schedule (the pool bootstrap attempt, see
  [pools](../resources/pools/DESIGN.md) "Initial bootstrap waits"). It uses
  the defaults, which every engine in the server runs with.
- A future `not_before` therefore means one of two things, told apart by
  `attempts`: a failure backoff (`attempts > 0`, `last_error` set) or an armed
  reconciler timer (`attempts == 0`). Observers (`ListDirty`, the
  [jobs API](../resources/jobs/DESIGN.md)) must not read every future
  `not_before` as a failure.
- A row's `created_at` is when its current wait began: re-marks move only
  `marked_at`, a settle without a requeue deletes the row, and a settle with
  one re-arms it with a fresh `created_at`.
- **Panic** → recovered and treated as failure.
- **`Result.Failure`** is for a failure that the reconciler recorded on the
  resource and will not retry. It is also for a run that failed in part and
  keeps its own timer with `RequeueAt`, where a backoff would delay the part
  that succeeded (`sandboxReports`). The engine settles the row as a success and
  counts the failure. It does not log the failure or write `last_error`, so the
  reconciler logs a failure that it records nowhere else.
- **Failures are counted** in `discobox.reconcile.failures`
  (`Engine.CountFailure`), once per failed run, by resource type and
  `error.type`. The engine names the general error types. A resource type adds
  its own names with `WithErrorType` when it registers. Code that runs a
  reconciler outside the engine calls `CountFailure` itself. It does not count
  a run that its own context cut short, as the engine does not count one cut
  short by its stop. The metric is
  described in [server/DESIGN.md](../../DESIGN.md#server-metrics).
- **`ErrSuperseded`** (`Superseded(msg)`) is a reconciler-side sentinel for a
  generation-guarded write lost to newer intent. The engine does not
  special-case it: a reconciler maps it to a zero `Result` to settle cleanly
  (the newer intent's mark re-runs it); returned as-is it is an ordinary
  failure.

## Periodic scan (the backstop)

A reconciler may implement:

```go
type Scanner interface {
    ScanDirty(ctx context.Context) ([]string, error) // ids needing attention
}
```

The engine calls it every `ScanInterval` and marks the returned ids with
`MarkDirtyDrift`: a scan is an observation, not intent, so it never cuts a
failure backoff. A failing row is never a lost edge — it is still dirty and is
claimed when its backoff ends — and the intent behind a scanned resource
(a generation bump, a deletion) was marked when it was written. Without this,
a scanner that keeps returning a failing resource (every pool, a sandbox
meant to be deleted) would retry it every `ScanInterval`, never reaching
`BackoffMax`. The canonical implementation is one query, e.g.
`SELECT id FROM sandboxes WHERE generation > observed_generation`. This is the
level-triggered safety net: a lost edge (crashed watcher, missed notify, driver
that forgot to reschedule) heals on the next scan instead of stranding the
resource forever.

## Concurrency

- **Per-resource**: serialized by construction — one row, one claim.
- **Per-type**: `WithConcurrency(n)` at `Register` caps simultaneous
  reconciles of a type on one node (defaults to `Options.DefaultConcurrency`).
  The types that carry a box's own operations each have a server setting,
  default 32: `sandbox` (create, start, stop, delete, repair) takes
  `sandboxReconcileJobConcurrency`, and `sandboxPower` (idle power-down,
  scheduled wake) `sandboxPowerReconcileJobConcurrency`. Each runs once per
  box, most of it spent waiting on the box's provider, and a provider call
  that hangs holds its slot until it returns. `sandbox` is also partitioned
  by pool (`WithPartitionKey`, unless it has a single slot): a create retries
  an unreachable pool with no ceiling, so one pool that stays down would
  otherwise hold every slot. A server with one pool therefore runs at most
  half its sandbox slots at once
  ([ADR 26-12-10-666](../../../docs/adr/26-12-10-666-a-create-waits-out-an-unreachable-pool-on-a-per-pool-share-of-sandbox-slots.md)).
  Every other type keeps `DefaultConcurrency`:
  - `pool` runs once per pool, not per box. A box create or start does wait
    while its pool is created or repaired, so more than four pools in long
    passes at once (a restart onto a new release) also hold up their boxes.
  - `sandboxSentinels` and `sandboxProxyPolicy` are per box, but a create
    carries the sentinels and the policy itself; these re-deliver after a
    change, or to a pool that lost its record. Each uses
    `WithPartitionKey` to limit a pool to two of the four local slots
    ([ADR 26-12-07-180](../../../docs/adr/26-12-07-180-limit-sandbox-delivery-reconcile-slots-per-pool.md)).
    The pool provider also bounds each delivery to an agent to 5 minutes
    ([ADR 26-12-05-248](../../../docs/adr/26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)).
  - `sandboxEventPrune`, `sandboxReports`, `secretBindingExpiry` and `secretRejectionExpiry` are a single row each.
- **Per-partition**: A registration can give the engine a SQL expression
  deriving the partition key from a dirty row. A nonempty key can use at
  most half the type's local slots, rounded down. The claim query excludes
  saturated keys before limiting its ordered candidates. The admitted key
  stays with the in-flight row until execution finishes. Null and empty
  keys use the per-type limit alone.
- **Cross-node**: one claim per resource (claim is atomic), and a run is
  canceled before its lapsed claim can be taken, so a reconciler that honors
  its context does not overlap another node's run of the same resource while
  the clocks and freezes stay within the lapse's margin (see Fencing); total
  throughput scales with node count.

## Options

| Option | Default |
| --- | --- |
| `WorkerID` | hostname + random suffix |
| `SingleNode` | false |
| `Lease` | 30s |
| `PollInterval` | 5s |
| `ScanInterval` | 60s |
| `BackoffBase` / `BackoffMax` | 2s / 5m |
| `DefaultConcurrency` | 4 |

## Registered resource types

| Type | Owner | Scanner |
| --- | --- | --- |
| `sandbox` | [sandboxes](../resources/sandboxes/DESIGN.md) | generation mismatch, plus archived sandboxes past retention and every sandbox meant to be deleted |
| `pool` | [pools](../resources/pools/DESIGN.md) | every pool |
| `sandboxSentinels` | [sandboxes](../resources/sandboxes/DESIGN.md) | none: marked by every change to a secret's routes or value, or to a binding covering the sandbox, and when the sandbox comes up |
| `sandboxProxyPolicy` | [sandboxes](../resources/sandboxes/DESIGN.md#proxy-policy) | none: marked with every egress level or gateway change and every write after a create |
| `sandboxPower` | [sandboxes](../resources/sandboxes/DESIGN.md#sleep-idle-and-the-scheduled-start) | none: marked as drift by a status that asks for a power-down, and with intent by every outside power instruction and archive and by its pool's turn to active and ready while its wake is due; the wake is a `RequeueAt` timer on its own dirty row, with `wake_at` as the durable copy, kept under failure backoff until the pool takes the start |
| `sandboxEventPrune` | [sandboxes](../resources/sandboxes/DESIGN.md#state-changes-are-a-stream) | one row (`all`), found when an event that is no sandbox's latest is past retention: nothing marks it, so after a quiet spell the scan is what starts it; armed with `RequeueAt` for the next event due |
| `sandboxReports` | [store](../store/DESIGN.md#sandbox-reports) | none: one row (`all`), marked at every server start, and armed with `RequeueAt` by each pass for a minute later. A pass that fails reports `Result.Failure` and keeps that time, because it has handled every sandbox but the one that failed |
| `secretRejectionExpiry` | [secrets](../resources/secrets/DESIGN.md) | one row (`all`), found when a refusal has gone unseen for 30 minutes unswept; armed with `RequeueAt` for the next refusal due. It clears them because sandbox events carry them, and nothing else reads them with no console open |
| `secretBindingExpiry` | [secrets](../resources/secrets/DESIGN.md#bindings-authorize) | one row (`all`), found when a binding has lapsed unswept; armed with `RequeueAt` for the next expiry, and marked at each binding's expiry by the store in the transaction that writes it (`MarkAtTx`) |

## What callers look like

```go
// API handler / service: intent + mark, one transaction.
s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
    sandbox.IncrementGeneration()
    sandbox.RecordIntent(desiredState)
    if err := txStore.UpdateSandbox(ctx, sandbox, store.WithGeneration(previous)); err != nil { return err }
    return s.engine.MarkDirtyTx(ctx, txDB, SandboxResourceType, SandboxDirtyID(projectID, sandboxID))
})

// Watcher (drift): one line.
s.engine.MarkDirtyDrift(ctx, PoolResourceType, PoolDirtyID(projectID, poolID))

// A reconciler's own deadline — retention, a registration timeout, a source
// await. Returned, never marked: see Self-marking.
return reconcile.RequeueAt(pool.StateChangedAt.Add(poolRegistrationTimeout))
```
