# Reconcile engine

The durable dirty set coalesces work by resource type and ID. Reconcilers
read the latest desired and observed state on each run. They must tolerate
repetition and newer intent arriving during a provider call.

## Completion, failure, re-marks

Commit new intent and `MarkDirtyTx` together. A new intent can break a
failure backoff. Observations and periodic [scans](reconcile.go) use
`MarkDirtyDrift` so repeated discovery of a broken resource cannot drive
unbounded retries.

A mark advances a sequence. Completion of a claimed sequence cannot consume
a newer mark. This protects the scheduling decision. Resource owners still
need generation guards on their writes. They handle `ErrSuperseded` as a
clean settlement because the newer intent already carries a mark.

A returned error triggers backoff. When the reconciler records a terminal
failure on the resource, `Result.Failure` lets the engine count that failure
without scheduling a retry. A zero result without an error settles the run.

### Self-marking

Return `RequeueAt` or `RequeueAfter` for a future deadline. Marking the
current key would defeat the completion guard forever and is rejected with
`ErrSelfMark`. Marking a different key is how work crosses resource boundaries.

## Claims

The [engine](engine.go) limits concurrent work by type and can partition a
type's capacity. A renewable lease lets another server recover abandoned work.
When a claim is lost or renewal falls too far behind, the run's context is
canceled. Relying on cancellation alone cannot undo external side effects.

`SingleNode` allows startup to clear claims and disables the lapse timer.
Use it only when another process cannot share the database. See
[cluster membership](../cluster/DESIGN.md) for the worker identity.
