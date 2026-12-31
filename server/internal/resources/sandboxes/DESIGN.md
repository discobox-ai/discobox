# Sandboxes

[Service](service.go) coordinates sandbox intent, runtime observations,
authorized access and delivery. Existence, power, proxy policy and credentials
can make progress independently. Their separate reconcile keys keep a
temporary delivery error from failing a running sandbox or erasing a wake timer.

## Two state fields, one writer each

- The [existence reconciler](reconciler.go) converges the requested generation
  and records lifecycle state and failures. Present, archived and deleted
  describe a runtime, retained data without that runtime, or removal.
- Pool state reports describe observed power. Ready does not imply running,
  and an empty observation does not prove a stop. A stalled operation reports
  lost progress without deciding the machine's state.

Capture intent and the dirty mark together. A late result must lose to a
newer generation without overwriting newer runtime reports. Archive, repair
and purge have different consequences for retained data. Loss of contact
alone cannot confirm teardown. The exceptional cleanup of a provider type
absent from this server must stay distinct from a driver that failed to build
or answer.

## Power is not orchestrated

[Explicit power commands](power.go) are one-time instructions. Their
completion is observed separately. Neither start nor stop is a durable
target for the existence reconciler.

### Sleep, idle, and the scheduled start

[Power reconciliation](power_reconcile.go) acts on a sandbox's reported
request and arms its own wake deadline. A start and the write consuming a
wake must respect the same epoch. A newer cancellation or suspend can
intervene while the pool call runs. A sandbox blocked on a human decision
also needs a transactional power mark when the request is answered.

## What a request is for

Choose `services.SandboxUse` at the route. Actions wait for a usable
workspace and can start or initiate repair before forwarding. Reads can
start a sandbox at the pool. Inspection can wait for an existing boot
without starting one. Observation does not wait for boot. Only endpoints
supporting [inventory](inventory.go) can substitute a stored answer.

### Attach waits, acquire does not

[Action admission](attach_wait.go) adds a usability check to acquiring
connectivity. A reachable sandbox can still await a client source push.
Check that condition on start, restart and repair too. [Source delivery](source_delivery.go)
records the server-selected cache identity. Completing delivery need not
restart a previously used sandbox.

A sandbox-authenticated request also requires live authority over a direct
child. [Child transport](child_stream.go) checks durable versions around
registration and during use. Release and immediate readoption can invalidate
authority even if the final parent matches. Keep read-only file access
separate from egress-sensitive writes and exec.

## Automatic bundle upgrades

Use [eligibility and policy](automatic_upgrade.go) to distinguish marking
a stopped sandbox stale from committing new pins. Explicit start, a newly
observed stop and failed provisioning are separate triggers. A pending
harness change or owed source push affects eligibility. A legacy agent
that needs removed save-back configuration has a compatibility path even
in a manual project. Compute [fingerprints](../../model/DESIGN.md) from
sandbox pins, never a mutable shared config.

## Proxy policy

Create carries [effective egress and gateways](proxy_policy.go) so the
first request is covered. A later push reconciles current policy. Recheck
after creation to cover changes committed while the pool was staging it.
[Sentinels](sentinels.go) deliver the effective bindings, routes and value
generations separately. Delivery retries do not require rebuilding a sandbox.

## Box size

[Size](size.go) resolves CPU and memory separately on creation. A shared
VM's size bounds the host and cannot be copied as a per-container default.
Use the destination pool's defaults on import. Later pool edits affect new
sandboxes.

## State changes are a stream

[Events](events.go) project the [transactional log](../../store/DESIGN.md#sandbox-events)
as a resumable stream. Clients can replay current state after a reset.
Preserve role-based filtering for both replay and incremental updates.
