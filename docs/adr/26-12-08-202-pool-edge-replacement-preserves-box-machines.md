# 26-12-08-202 — A pool edge replacement preserves its box machines

- **Status**: Proposed
- **Date**: 2026-12-08
- **Issue**: [#2173](https://github.com/discobox-ai/discobox/issues/2173)
- **Relates to**: [26-10-29-481](26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md)
  §4 and [26-12-02-200](26-12-02-200-a-pool-restart-that-stops-boxes-is-recorded-and-each-box-says-why-it-stopped.md).

## Context

On Archil, a pool machine's service hostname survives a stop and start.
Replacing that machine changes the hostname. Each box machine has one
allowed hostname and DNS closed. The pool agent refuses an existing machine
whose fence differs from the current pool fence. Deleting a box machine to
recover it also deletes its files when the box has no data disk.

The pinned disco-vm driver exposes egress policy at create and lookup.
Archil already reads back network changes during provisioning. The pool
runtime record outlives the pool machine, but replacement currently
discards the machine-specific fields without recording the hostname.

## Decision

1. The control plane records the hostname it obtains from the driver's
   pool service endpoint on the pool's durable runtime record. Save it
   before the placement that can use it, and preserve the set across
   replacement. Reconcile existing hosts to seed the record while the driver
   can still resolve their endpoint. When a replacement is requested, record
   the outgoing host's endpoint before removing it. If a host was already
   lost before its hostname was recorded, its old fences remain ineligible
   for automatic repair. The agent receives the pool's recorded hostnames
   in a separate server-authored file that older agents can ignore.
2. disco-vm exposes a required driver operation to set an existing instance's
   egress in place and verify the applied policy by reading it back. Archil
   uses the provider's network policy operation and preserves the instance's
   other network settings. Boxd uses its network APIs. Drivers that cannot
   perform the operation return `ErrUnsupported`.
3. On finding an existing box machine in the pool's machine scope, the
   agent accepts its current fence or repairs it when the reported policy is
   exactly a DNS-closed fence to one recorded former hostname. Placement
   requires the read-back to match the current fence. Archil starts the
  machine under its verified former fence before changing it. Missing fences, open
   DNS, additional hosts, unrelated hostnames, and failed read-back prevent
   placement. A retry after a successful write can accept the current fence
   without writing again. Errors preserve the box machine and its disks.
4. Use the recorded pool-restart path for affected running boxes. Stop them
   in place before publishing the replacement agent for placement and record
   the restart through the pool lifecycle. On their next start, place the
   new bootstrap endpoints before starting or restarting the sandbox agent. A runtime
   revision can rotate a tunnel's address and credentials, while the
   WebSocket Host and TLS server name still come from the bootstrap URL.
   Revisit live handoff when the runtime can deliver and apply the new URL
   authority to every affected bridge and the transition has been verified
   on a running Archil box.

## Consequences

Pool replacement preserves box machine identity and root files when the
old hostname is known. Running processes on affected boxes stop, and the
recorded restart explains the interruption. A hostname under the same
provider zone can belong to another pool, so matching the zone would admit
a fence with no proof of ownership. Deriving history from box fences has
the same problem. The server keeps the history for the pool's lifetime
because a stopped box can retain a fence across multiple replacements.
