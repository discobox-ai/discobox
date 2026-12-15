# 26-12-08-903 — Each server start gives every pool one reconcile pass ahead of its backoff

- **Status**: Accepted (narrows
  [26-11-14-624](26-11-14-624-after-an-upgrade-the-server-is-not-ready-until-its-pools-are.md)'s
  Consequences, where a plain restart can wait on a failure backoff carried
  over from the last run: it no longer does, and the decision stands; and
  [26-11-09-593](26-11-09-593-a-never-registered-pool-gets-a-new-bootstrap-attempt-after-one-ends.md)
  §2's "Drift marks still don't shorten the backoff. New intent still does": a
  server start, which is not new intent, shortens the engine's backoff too,
  while the attempt pacing recorded on the pool and the rest of §2 stand.
  [26-12-02-231](26-12-02-231-health-carries-the-last-error-of-each-pool-it-waits-on.md)
  stands whole)
- **Date**: 2026-12-08
  Accepted by the owner by merging #2191, 2026-12-08.
- **Issue**: [#2151](https://github.com/discobox-ai/discobox/issues/2151); found while working on [#1822](https://github.com/discobox-ai/discobox/issues/1822)

## Context

A pool reconcile that returns an error leaves its dirty row backing off:
`attempts`, `last_error` and a later `not_before`, doubling to five minutes
(`server/internal/reconcile/engine.go`, `release`). The row is durable, so the
backoff outlives the server.

Startup marks every pool (`server/internal/service/service.go`,
`reconcileEveryPool`), but as drift (`SchedulePoolReconciliation`,
`server/internal/resources/pools/controlplane.go`), which does not shorten a
failure backoff. So a pool that was failing when the server stopped waits for
its old deadline or the first periodic scan, whichever comes first. Until then,
health has no error to carry for it (26-12-02-231 §1 takes none from an earlier
run), and a pool whose dependency came back while the server was down does not
settle.

The issue puts the delay at up to five minutes. It is shorter: the
periodic scan marks with `MarkDirty` (`engine.go`, `scanLoop`), which does
override a backoff, and the pool scanner returns every pool. The first scan
comes one `ScanInterval` (60s) after the engine starts, so the wait is up to
about a minute, and its bound rests on a side effect of the scan that no
decision asks for ([#2189](https://github.com/discobox-ai/discobox/issues/2189)).

The owner, on #2151 (2026-12-08): "One fresh pass per pool at startup. Each
waited-on pool becomes eligible at once and reports a current error within
seconds; a restart loop repeats that early attempt each time."

## Decision

### 1. The startup mark overrides a pool's failure backoff

The mark a server start gives each pool makes its row eligible now, whether or
not it is backing off. It does not depend on the scan.

It covers every pool startup already marks, which includes every pool health
waits on (26-11-14-624 §1).

No generation moves: this is not new intent for the pool.

### 2. It is one pass, not a new schedule

The mark keeps `attempts`. A pool that fails its early pass backs off from
where it had got to, as any further failure would, and drift marks still do not
shorten that backoff. A pass that returns no error resets the count, as any
such pass does.

The mark overrides the engine's backoff only. A never-registered pool whose
last bootstrap attempt failed is paced by what its row records
(26-11-09-593 §2): until its next attempt is due, the early pass neither
reconciles nor repairs its runtime, and arms a timer for the attempt. A pass
that cannot build the provider fails before it gets that far.

### 3. Only a server start, and only pools

Every other drift mark of a pool is unchanged, including the one a moved
release bundle gives every pool through the same function. No other resource
type's backoff is touched at startup.

### 4. Health is unchanged

What health carries, and when, is 26-12-02-231. The early pass only makes this
run's evidence arrive sooner. An earlier run's error is still not shown.

## Alternatives rejected

- **Keep the deadline and show the earlier run's error until the first pass.**
  No early attempt, but the error may no longer be true, and the pool that
  recovered still waits. The dirty row's `last_error` is also any error a pass
  returned, wider than what 26-12-02-231 §1 lets an unauthenticated caller
  read.
- **Leave it to the scan.** It already bounds the wait at about a minute, but
  that is not "within seconds", and a scan that stopped overriding backoff
  would silently restore the five minutes.
- **Reset `attempts` as well.** A dependency that comes up just after the
  server would be seen sooner, but a pool that has failed for hours would
  retry at 2s, 4s, 8s and on again after every start. The owner chose one pass.
- **Only the pools health waits on.** It matches the decision's reason, but a
  pool that never registered or is being deleted can be backing off too, for
  instance on a provider that did not answer, and a restart after fixing that
  should try it. Startup would also need two kinds of mark.
- **Clear every backoff when the engine starts.** One statement, but it reaches
  every resource type, including per-box work that would all come due at once.
  Nothing has asked for that.

## Deferred

A server that runs as more than one instance, where each instance's start
would cut every pool's backoff. Revisit when `SingleNode` is turned off.

## Open

- Whether the periodic scan should override a failure backoff at all. This
  decision holds either way.
- The shape of the change: how the startup path and the release-move path, which
  share `reconcileEveryPool` today, come to mark differently.

## Consequences

Eligible is not run: the pool type runs four passes at once, so long passes
delay the others.

A pool's error appears within seconds only when its pass ends within seconds
and ends in an error 26-12-02-231 carries. A pass still waiting on a host, or
one that hangs, shows the count alone, as now.

The early pass is an ordinary pass. Where a failing pool's pass would repair
its host, it does so sooner, and a server in a restart loop repeats that each
time it starts.

While the scan overrides backoff, a pool that fails its early pass is tried
again within about a minute. If the scan stops doing so, it waits its full
backoff, up to five minutes.
