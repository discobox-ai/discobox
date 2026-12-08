# 26-12-07-505 — Defer stopped sandbox upgrades until start

- **Status**: Accepted
- **Date**: 2026-12-07
- Accepted with [#2156](https://github.com/discobox-ai/discobox/pull/2156)
- **Issue**: [#2141](https://github.com/discobox-ai/discobox/issues/2141)
- **Supersedes**: [ADR 0082](0082-a-stopped-sandbox-tracks-its-harness-image.md) §1's digest-triggered re-pin for healthy stopped sandboxes.

## Context

The release and harness digest handlers in `server/internal/resources/sandboxes/service.go`
record a new generation for each affected stopped sandbox. Reconciliation sends
the pins to its pool and queues proxy policy delivery. Development builds change
digests frequently. Machine pools already replace the root at the next boot, so
sending each intermediate pin to an idle machine does no useful work. Docker
pools do replace the container at delivery time.

## Decision

Record a stale-pin marker for healthy stopped sandboxes with an available
upgrade. The marker changes neither the pins nor the generation and schedules
no work. Repeated digest moves coalesce. Existing rows default to an empty
marker. Availability compares the current pins with the current target.

A server start of a healthy stopped sandbox in an automatic project uses
the last resolved release pins and the current harness config on the
primary database to find the target. It records the same re-pin intent as
a typed upgrade, then uses the fenced start and pending-upgrade wait from
[ADR 26-11-05-143](26-11-05-143-a-start-waits-for-a-compatible-pool-and-its-pending-upgrade.md).
Use the current target even if the digest sweep overlapped admission or missed
the stop. Docker follows the same policy as machine pools. Its first start
after a digest change can include the container replacement.

Pool traffic may start on the delivered pins. The same applies to starts on
use and scheduled wakes. When the pool reports a healthy sandbox going
from live to stopped, that observation durably makes an upgrade check due.
This covers sandboxes that were running during the digest sweep. Reconciliation
rechecks policy, lifecycle, and runtime state, looks up the current target,
and records the ordinary re-pin intent. A runtime
that starts again before admission defers the upgrade to its next stop. A
start racing after admission follows the replacement power rules in
[ADR 0021](0021-upgrade-is-a-re-pin-and-preserves-power-state.md). Autonomous
starts require no new callback and can complete with the pins their pool has
during a control-plane outage.

Keep the immediate digest-triggered retry for settled failures under
[ADR 0121](0121-a-stopped-sandbox-that-failed-tracks-its-harness-image-too.md).
A sandbox owed a source push is excluded. Manual projects retain their pins
until an explicit upgrade or another existing operation changes them.
Migration of pre-bundle sandboxes retains its existing trigger.

## Alternatives considered

- Ask the server before every pool-managed wake. A local stale flag would
  require per-sandbox delivery at digest time. Checking centrally on every
  wake instead would add latency and a new availability dependency to the
  pool's start path.
- Keep eagerly rebuilding stopped Docker sandboxes. This moves replacement
  out of the start path but repeats it for versions a sandbox may never run.
  Deferring on all providers removes that work and keeps the policy uniform.
- Wait for an explicit start after every autonomous session. Traffic-only
  sandboxes could then stay on stale pins indefinitely.
