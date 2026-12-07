# 26-12-03-800 — The digitalocean and exec providers are removed, and a type this server cannot build takes no pools and deletes its boxes as rows

- **Status**: Accepted with #2063
- **Date**: 2026-12-03
- **Issue**: #2056
- **Supersedes in part**
  [26-11-22-507](26-11-22-507-a-disabled-provider-takes-no-new-pools-and-its-existing-pools-keep-working.md)
  §2: an instance of a type this server cannot build now also refuses new
  pools, enabled or not, and deleting a box on one of its pools drops the
  box's row alone. §2's rule that the type decides, not a stored state, is
  kept.

## Context

Two pool providers are built and registered that nobody runs:

- `digitalocean` (`server/providers/digitalocean`): a droplet per pool, its
  Docker daemon reached over SSH.
- `exec` (`server/providers/execvm`): an operator's command that creates,
  deletes and inspects a VM per pool and prints its Docker endpoint.

Both are `dockerworker` drivers, and `dockerworker/sshdocker` exists only
for them. Every change to the Docker engine's pool lifecycle has to account
for them (#1404: `exec` is a daemon the engine cannot vouch is the pool's
own).

Removing them leaves databases holding `sandbox_provider_instances` rows of
those types, with pools and boxes. ADR 26-11-22-507 §2 already covers an
instance whose type has no factory on this server (`unsupported`, a migrated
`vm` row, a `vz` or `wslc` row on another OS): startup skips it
(`providers.Service.EnsureExistingSandboxProviderInstances`), its pools are
not converged and drop out of the upgrade wait (`convergedProvider` in
`server/internal/resources/pools/reconciler.go`), and deleting one of its
pools drops the row alone. That path was written for types whose instances
never had pools that ran, and two things are missing for these:

1. `CreatePool` (`server/internal/resources/pools/service.go`) refuses only a
   `Disabled` instance. A `digitalocean` or `exec` row is enabled, so a pool
   is accepted on it and never converged.
2. A box's delete (`SandboxReconciler.deleteSandbox`,
   `server/internal/resources/sandboxes/reconciler.go`) resolves the pool's
   provider and fails with `sandbox provider "digitalocean" not found`. A
   purge is retried until the provider confirms (ADR 0022 §3), so it retries
   forever, and the pool's delete waits on its boxes, so that never finishes
   either.

## Decision

### 1. The two providers are deleted

`server/providers/digitalocean`, `server/providers/execvm` and
`server/providers/dockerworker/sshdocker` are deleted, with their
registration, definitions, the CLI's examples and default for
`admin provider create --type`, the `digitalocean` source in `pool logs`'
help, their tests and every description of them in the design and public
docs. Engine code that served only them goes with them.

`storedProviderCredentials` in `server/internal/store/providers.go` keeps
its `digitalocean` and `exec` entries: it is a fixed record of what an
earlier migration moved (ADR 26-10-31-694 §4), not a registration, and a row
of either type still has its credentials sealed by it.

### 2. Their rows stay, handled as a type this server cannot build

No migration removes the rows or their pools. A `digitalocean` or `exec`
instance becomes one more instance of a type with no factory here, and 26-11-22-507 §2
applies: the server starts, the instance is not resolved, its pools are not
converged and drop out of the upgrade wait, and deleting a pool drops its row
alone.

### 3. A type this server cannot build takes no new pools or sandboxes

`CreatePool` refuses an instance whose type is not `Buildable` with 409,
naming the instance, as it refuses a disabled one. It is the same check: a
pool made there would never be converged. `CreateSandbox` refuses a pool
on such an instance with 409 too, since a sandbox placed there would never
be built; a disabled instance's pools still take sandboxes (26-11-22-507
§1). The server's own `unsupported`
default and migrated `vm` rows are still stored as disabled; the refusal no
longer depends on it.

### 4. A box on such a pool is deleted as its row alone

`deleteSandbox` drops the box's row and calls no provider `Remove` when the
pool's instance type is not `Buildable`, the way the pool's delete already
does. Nothing this server could build could reach whatever the box ran.
Its pool's delete then finds no boxes and finishes. Because it is the one
delete written without a provider's confirmation, it logs a warning that
nothing the box ran was removed.

A buildable type whose provider fails to build or to answer is still a
failure, retried as today. The row-only delete is never a fallback for an
error.

## Alternatives rejected

- **A migration that deletes the rows, their pools and their boxes.** It
  removes the same rows the row-only deletes do, but without the operator
  asking, at an upgrade they may not have read the notes for, and it can no
  more reach a droplet than the server can. The row-only path already
  exists and is what 26-11-22-507 chose over a stored state; keeping the
  rows lets the operator see the pools, delete them when ready, and find
  the droplets they name.
- **Refuse to start while such a row exists.** One forgotten provider row
  would take every other pool down with it, and the operator could not use
  the API to delete it.
- **Mark the rows disabled in a migration**, so the existing `Disabled`
  check refuses new pools. That is the stored state 26-11-22-507 rejected:
  a server that registers the type again would still read it, and it would
  not mend the box delete.
- **Keep the providers.** Each is a `dockerworker` driver with its own
  lifecycle rules that every engine change has to carry, and neither has a
  user.

## Consequences

- A droplet or `exec` VM still running when the server is upgraded is never
  reached again, and deleting its pool or its boxes leaves it running and
  billed. Its pool proxy still holds the secrets bound to its boxes and
  swaps them in for their sentinels, and the server can no longer revoke or
  audit that. The release notes tell operators to delete those pools before
  upgrading, and, for any such VM left running, to destroy it at the cloud
  provider and rotate every secret bound to its boxes.
- The verify recipe that made a control-plane channel pool from an `exec`
  provider on the local Docker goes. A channel pool is now made only by
  `vm` on a remote driver (boxd), and without one the channel is verified
  by its tests.
- Any other type that stops being buildable here (a `vz` database moved to
  Linux) gets the same: no new pools, and its boxes delete as rows.
- The providers, pools and sandboxes `DESIGN.md` files change with the code.
