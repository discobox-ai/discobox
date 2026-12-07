# 26-12-07-180 — Limit sandbox delivery reconcile slots per pool

- **Status**: Accepted
- **Date**: 2026-12-07
- Accepted with #2145
- **Issue**: [#2139](https://github.com/discobox-ai/discobox/issues/2139)
- **Relates to**: [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)

## Context

Proxy policy and sentinel delivery each run once per sandbox and share four
slots per server node. A single pool can occupy every slot of both types
until its calls time out. A backlog of deliveries to that pool can then
take every slot again while deliveries to healthy pools wait.

## Decision

Give each pool half of each delivery type's per-node slots, rounded down
with a minimum of one. Partitioned registrations require at least two
slots. This reserves capacity for other pools from the first attempt.
One pool alone can use two slots per delivery type at the current default.

A reconciler registration supplies a SQL expression for its partition key.
For sandbox deliveries the expression reads the sandbox's immutable pool
assignment using its project and sandbox IDs. Existing dirty rows use the
same lookup. A row with no matching sandbox can still run and settle.
The engine counts in-flight work per type and partition on its own node,
then excludes saturated partitions before limiting the ordered claim
candidates. Shared per-row claims and lease renewal keep their existing
semantics across nodes.

Delivery failures use the dirty row's existing exponential retry schedule.
A failure increases the attempt count even if the row was marked again
while the delivery was in flight. Drift keeps the scheduled delay. Fresh
intent after a failure may bring the next attempt forward and retains the
failure count so subsequent failures continue to increase the delay.
Independent rows have independent retry schedules.

## Alternatives

A circuit breaker would need a failed probe before protecting other pools.
It would also need to decide when a pool recovered and whether one stuck
sandbox implied the whole pool was unavailable. Admission by pool protects
other pools immediately and allows deliveries to responsive sandboxes
within the affected pool as its slots free up.

Borrowing all idle slots would improve throughput for a server with one
healthy pool. Once borrowed by a hung pool, those slots would remain
unavailable to a healthy pool arriving later until a call returned.
