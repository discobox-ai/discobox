# 26-11-29-024 — A pool machine with no size of its own takes its pool's size

- **Status**: Accepted (supersedes in part [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md):
  §8's "Absent or 0 is the driver's default", §5's "The pool's own machine
  on a disco-vm provider is not sized from the pool's
  `cpuVcpus`/`memoryBytes`", and its rejected alternative "Size the disco-vm
  pool machine from the pool's size"; the rest of §8, a size of its own that
  waits for the next machine, stands)
- **Date**: 2026-11-29
- Accepted by the owner by merging #1858, 2026-11-29
- **Issue**: [#1857](https://github.com/discobox-ai/discobox/issues/1857)
- **Relates to**: [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  §§2, 3, 5, 8.

## Context

ADR 26-11-23-445 §8 gave a disco-vm pool's own machine (the one running its
agent, proxy and caches) a size of its own, `poolMachineCpuVcpus` and
`poolMachineMemoryBytes`, with unset meaning the driver's default. It
rejected sizing that machine from the pool's `cpuVcpus`/`memoryBytes`: those
are the boxes' default (§3), and an 8-vCPU pool would pay for an 8-vCPU
proxy. #1853 shipped §8.

At `f9d86c04a`, `PoolManifest.AskedPoolMachineSize`
(`server/internal/model/model.go`) reads only the two pool-machine fields;
`poolMachine.create` (`server/providers/discovm/poolmachine.go`) makes the
machine at that size and records it as `PoolMachineSize`. So an archil pool
sized 4 vCPU / 8 GiB for its boxes still runs its pool machine at Archil's
1 vCPU / 2 GiB, the size #1751 found too small, unless the person also
knows to set the pool-machine fields. The owner (#1857, 2026-11-29): "if we
don't explicitly set a pool machine size shouldn't it get the set size for
the instances for pool?"

## Decision

### 1. Pool machine, else pool, else driver default, per field

The size a pool asks of its own machine is resolved per field, as a box's is
(445 §2): `poolMachineCpuVcpus` if set, else the pool's `cpuVcpus` if set,
else the driver's default; likewise `poolMachineMemoryBytes`, else
`memoryBytes`, else the default. Set and unset are as everywhere: absent or
0 is unset. vCPUs are rounded up to a whole one after resolving, as 445 §8
rounds.

So a pool that sets only `cpuVcpus` gets a machine at that many vCPUs and
the driver's default memory; one that sets the pool-machine fields gets
them whatever its boxes' size.

### 2. Only where the pool-machine fields are declared

The fallback applies only on a provider that declares
`poolMachineCpuVcpus`/`poolMachineMemoryBytes` (445 §§6, 8), that is a
disco-vm driver that sizes a machine. Elsewhere nothing changes: on a docker
worker provider `cpuVcpus`/`memoryBytes` already size the pool VM (ADR 0003
§1), and a disco-vm driver that does not size a machine declares none of
them.

### 3. The fallback is the asked size, and waits like it

The resolution is the server's, in the one place the asked size is computed
today (`AskedPoolMachineSize`), so `poolMachine.create` and the
`PoolMachineSize` it records are unchanged. 445 §8's rule holds for the
resolved size as for an explicit one: it reaches the machine only when
`converge` next makes it, and never replaces a running one. A change to the
pool's `cpuVcpus`/`memoryBytes` is therefore also a change to the size its
machine asks for when no pool-machine size is set, and shows as waiting
until the next machine.

The pool's read and `discobox admin pool get` compare the resolved asked
size, not the two raw fields, with what the machine runs at, so a pool
whose machine was made at its pool's size does not read as waiting, and one
whose machine predates this change does.

The API, CLI and console help for the pool-machine fields say that unset is
the pool's own size where it has one, and the provider's default otherwise.

## Open, for implementation

- **How the read carries the resolved asked size**: a field on the pool's
  read the CLI and console show, or the CLI and console resolving the same
  rule from the fields the read already has. A field keeps the rule in one
  module.

## Alternatives rejected

- **Keep the driver's default when the pool-machine fields are unset** (445
  §8 as shipped). A person who sizes an archil pool for bigger boxes expects
  the pool to be that size, and the default is the size #1751 found too small
  to carry a few box creates at once. 445's case against it, an 8-vCPU pool
  paying for an 8-vCPU proxy, is answered by the explicit fields, which still
  win: the pool's size is a default here, not the only answer.
- **Copy the pool's size into the pool-machine fields at create.** The
  stored value would stop following the pool's size, and a pool could not
  tell "asked for this" from "inherited this", which the read must show.
- **Fall back as a whole (both fields from the pool, or neither).** A pool
  setting only one of its pool-machine fields would lose the pool's value
  for the other; per field is how a box's size resolves (445 §2).
- **Replace existing pool machines to apply the new default.** 445 §8's
  reasons stand: the machine holds its agent's durable state on its root.

## Consequences

- An archil pool made with `--cpu-vcpus 4 --memory 8g` and no pool-machine
  flags has a 4-vCPU, 8 GiB pool machine.
- A pool with neither size set keeps the driver's default; explicit
  pool-machine fields override both.
- A disco-vm pool that already set `cpuVcpus`/`memoryBytes` and has a machine
  at the driver's default shows its pool's size as waiting; it gets it when
  its machine is next made, or by recreating the pool. Nothing is replaced on
  upgrade.
- A pool whose boxes are sized large and whose machine should stay small
  must now say so with the pool-machine fields.
- 445 is marked superseded in part by this ADR; the
  model's, CLI's and console's comments and help, and the discovm provider's
  `DESIGN.md`, change with the code.
