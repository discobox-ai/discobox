# Pools

A pool binds to one provider instance and owns a runtime host, capacity and
shared caches. The [API service](service.go) validates user operations.
[ControlPlane](controlplane.go) implements the trusted `sandbox.PoolManager`
contract for providers. Keep provider callbacks separate from user-facing
operations. The [reconciler](reconciler.go) converges the host from durable
intent and records the result under a generation guard.

## Health is independent of runtime reconciliation

Only a status report renews health. Enrollment, build progress and resource
telemetry establish other facts. A control plane starting alone begins fresh
health checks. A server joining its peers keeps their observations. Until a
new report arrives, distinguish unknown health from stale or negative
evidence. Check current health, eligibility and host readiness for placement.

The agent reports readiness, schedulability, platform and capabilities.
The reconciler records lifecycle status and observed generation. A provider
can record runtime identity, host credentials and machine size mid-pass via
`RecordPoolHost` so recovery can find a host even if reconciliation stops.
Keep intent and telemetry writes from reverting these independent fields.

### Offline is a liveness verdict

A stale heartbeat can leave a converged pool offline. A failed reconcile
can leave a live pool serving with an error. Preserve `StateChangedAt` when
the pool stays offline because it controls repair timing. Placement can
still see the last ready report during a brief host restart. The pool
runtime waits for a returning host on create.

## Initial bootstrap waits

Bind progress to a durable attempt and generation. Use
[bootstrap evidence](../../model/pool_bootstrap.go) to measure real work.
Display messages do not extend a deadline. An attempt can fail without
ending the pool's lifecycle. Its replacement retains an obligation to repair
the old host until the provider reports that repair. Attempt counts survive
clean requeues that reset the engine's failure count.

[UpgradeWatch](upgrade.go) tracks pools present at standalone startup.
A clean reconcile alone cannot prove an agent was upgraded. A provider may
have retained the previous runtime, or an old agent may still be reporting
during an in-place restart. The watch combines provider signals with fresh
reports, including the first report after an in-place start.

## Pool and sandbox policy

[Outbound routing](outbound.go) selects a whole API override ahead of
pool-specific and global configuration. An explicit direct route is
meaningful. This governs how the pool connects upstream. Sandbox policy
separately limits which destinations it may reach.

Explicit start authorization checks pool ownership and the current wake epoch
while the requesting pool holds its power lock. Suspend completion uses that
same serialization point to record the outcome before a later start.
