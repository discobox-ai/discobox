# Pool agent review

## Bootstrap fields reach older agents

- Check strict bootstrap readers in both directions. Omit optional defaults
  unknown to older agents. Choose the guest config version from the pinned
  bundle's declared support. A manually pinned bundle may disappear from
  its registry, so retain what later starts need. Cover old pins in
  [API version tests](sandboxruntime/apiversion_test.go).
- Treat pool-side JSON as a durable schema. Exercise upgrades and rollback
  with earlier records. Distinguish unknown fields from corrupt records
  before any cleanup that would discard user state.
- Advance the create revision for incompatible semantics. Keep discovery
  and create on one connection and wait for the final response copy before
  closing it. Use the [model's problem types](api/model/errors.go) when
  several outcomes share one status.

## Running is not ready

- Test first boot, restart, thaw and a retry after the caller disconnects.
  Check the guest health and delivery gates. Keep status waits as wakeups
  of the sole publisher. A failed list must never become an empty sync.
- Authorize an explicit start inside the power lock without falling back
  to an unfenced route. Exercise lost suspend callbacks, stale retries and
  an intervening stop in [operation tests](sandboxruntime/operation_test.go).
- Confirm a power-down against the current run. Any path relying on
  sustained unreachability must discard evidence from earlier boots.
  Distinguish a provider pause from a recorded suspension.
- Route child processes through [childproc](childproc). When the agent is
  PID 1, orphan reaping competes with ordinary process waits.

## Ownership of host-backed roots

- Preserve the contents and ownership of existing home, source and shared
  cache trees. Set mountpoint ownership only. Recursive ownership changes
  belong on trees materialized entirely by the pool. Leave unspecified
  IDs unresolved. A Docker working directory can create root-owned paths
  before the guest can prepare its checkout.
- On restore, validate every subtree the pool later opens by name. A rooted
  unpack alone cannot guarantee that a later host-path open is safe.
  Treat missing, dead and removing containers separately from loss of the
  durable tree. Reclaim anonymous volumes on removal.

### Live configuration after create

“Nothing is written into a sandbox after create” applies to live changes.
Use runtime delivery for them. Write bootstrap before container creation
and TLS keys before each start through `os.Root`. A reused volume can
contain links planted by an earlier guest. Keep pool records and repair
markers beside the mounts, outside guest control.

## A machine's placement

- Prefer in-place application when supported. Bound each guest operation
  independently. Verify restored ownership on a real guest since test
  doubles may discard archive ownership.
- **What runs in a machine straight after `engine.Start`** can race boot.
  Wait for systemd to answer on its bus before managing units. Its
  directory under `/run` can appear earlier.
- **What the pool reads from a guest is bounded.** Copy records with size
  and time limits. Guest commands can be replaced by the sandbox, so cap
  their output even on failure. Exercise a silent guest and stalled
  placement in [placement tests](sandboxruntime/machineplacebound_test.go).

### Removing a machine

A timeout or a single missing observation cannot establish that a disk is
unowned. Recheck the durable machine record, creation markers and retention
before removal. Fence late driver completions against a subsequent start,
including one from a different agent process. See
[power-lock tests](sandboxruntime/machinepowerlock_test.go).

### A machine's ingress port

A sandbox can replace its own listener. Check strict driver requests for
no ingress and for pool reachability on both sandbox and snapshot machines.
Keep provider credential endpoints fenced from builds, forwarders and
ordinary sandbox traffic. Use driver capabilities to select fencing.

## A listener the proxy forwards to

- A handler trusting the proxy's client header alone belongs on a private
  socket. Ensure the proxy replaces caller-supplied identity. Check scoping
  on every asset, registry reference, cache and audit artifact.
- For a policy push racing a replacement create, check that server-side
  convergence sends the latest policy again. Remove a proxy record only
  after checking absence under the power lock followed by the record lock.
  See [redelivery tests](sandboxruntime/redelivery_test.go).
- Keep Git origin fetches confined to the advertised namespace. Preserve
  fetch-only protocol restrictions in [namespace tests](githttp/namespace_test.go).
  Hold cache use through the response and serialize shared ref changes.
- Keep sandbox-specific identity, credentials, sources and overrides out
  of snapshot builds. Check reuse, failed builds and restricted starts
  in [snapshot tests](sandboxruntime/snapshot_restricted_test.go).

## A handover

- Register shared sockets under the same name in unit rendering and listener
  acquisition. Stop accepting without cancelling active work. Exercise
  interrupted takeover, rollback and an occupied draining slot separately.
- Stop singleton reporters on drain. Delay destructive sweeps until the prior
  process exits. Power, boot and policy locks must work across processes.
  Check lock removal against waiters in [lock tests](sandboxruntime/powerlock_test.go).
- Recheck absolute expiry against wall time after sleep. Elapsed process time
  alone can leave an expired credential active on a resumed machine.
