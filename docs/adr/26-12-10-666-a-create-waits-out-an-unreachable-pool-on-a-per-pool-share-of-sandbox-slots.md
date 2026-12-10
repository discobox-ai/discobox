# 26-12-10-666 — A create waits out an unreachable pool on a per-pool share of sandbox slots

- **Status**: Accepted
- **Date**: 2026-12-10
- Accepted by the owner on 2026-12-10, while #2298 was being delivered: they
  chose the per-pool share when asked, and asked for this ADR in the same PR.
- **Issue**: [#2298](https://github.com/discobox-ai/discobox/issues/2298)
- **Relates to**: [26-12-07-180](26-12-07-180-limit-sandbox-delivery-reconcile-slots-per-pool.md),
  which this extends from the delivery types to the `sandbox` type;
  [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md) §3

## Context

A create the pool does not answer (`sandbox.ErrPoolNotReachable`: an agent
restart, a dropped tunnel, a pool that reads ready but whose host does not
answer within the provider's wait for a lease) settled the sandbox `failed`, and nothing reconciles a settled failure
again. The owner decided on #2298 that such a create is retried with the
engine's backoff and no ceiling, as a create refused by an agent older than
the server (`ErrPoolAgentUnsupported`) already was.

Each attempt runs the pool provider's wait for the host, up to
`poolAgentWaitCeiling` (5 minutes), and holds a `sandbox` reconcile slot for
all of it. The type has one per-node budget, `sandboxReconcileJobConcurrency`
(default 32), shared by every create, start, stop, delete and repair. Before,
a pool that stayed down held a slot once per box, which then settled. With no
ceiling it holds one for every attempt, so a few dozen boxes on one dead pool
keep nearly every slot busy, and every other pool's boxes wait behind them for
as long as it stays down.

## Decision

1. A create that fails with `ErrPoolNotReachable` or `ErrPoolAgentUnsupported`
   is not settled: `ensure` keeps the state, records the error, leaves the
   generation unobserved and returns the error for the engine to retry, with
   no ceiling. The pool provider reports a create whose host is not back by
   its deadline after a lost request as `ErrPoolNotReachable` too.
2. The `sandbox` reconcile type is registered with the per-pool partition key
   26-12-07-180 gave the delivery types (`store.SandboxPoolKey`): one pool's
   boxes take at most half the type's slots on a node, rounded down. A single
   slot, which the engine cannot partition, is left unpartitioned.

Not decided here: the provider's placement wait for a pool to read ready ends
as `*sandbox.PoolFailure` (`ErrNoSandboxCapacity`), not `ErrPoolNotReachable`,
once a pool has missed its heartbeat long enough, and that still settles. A
create that has never run passes it first, so on a pool that stays down it
still fails. That case is #2281's, which the owner decided separately (retry,
capped at 30 minutes); revisit this ADR's slot share if that retry holds slots
the same way.

The cost is accepted: a server with only one pool now runs at most half its
sandbox slots at once (16 of the default 32), healthy or not.

## Alternatives

- **Accept the slot cost, cap nothing.** A pool that stays down would stall
  every other pool's boxes indefinitely, which the owner did not accept.
- **A retried create skips the host wait.** A create already waiting on an
  unreachable pool would fail fast, so a retry would barely hold a slot, and a
  single-pool server would keep its full budget. It needs the provider to know
  an attempt is a retry and to give up its wait for exactly that case, across
  the provider and the reconciler, and it gives up the wait that lets a create
  ride out an agent restart without a backoff step. Rejected for the larger
  change.
- **Retry up to a ceiling, then fail.** Bounds the slot use in time, but a box
  still fails for good after an outage longer than the ceiling. The owner chose
  no ceiling on #2298.
