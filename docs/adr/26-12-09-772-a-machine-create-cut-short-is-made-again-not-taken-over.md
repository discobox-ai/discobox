# 26-12-09-772 — A machine create cut short is made again, not taken over

- **Status**: Accepted with #2294 (narrows
  [26-10-09-106](26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md)
  §1's and
  [26-10-23-551](26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md)
  §3's "a lost create is found by name": a machine found by name is taken
  over only when no create of it is marked begun; the rest of both stands)
- **Date**: 2026-12-09
- **Issue**: [#2285](https://github.com/discobox-ai/discobox/issues/2285); found while working on [#2184](https://github.com/discobox-ai/discobox/issues/2184)

## Context

A machine pool names each sandbox's machine by the sandbox's ID
(`machineName`), so that a create whose answer was lost is found by name and
taken over rather than made twice. `ensureInstance`
(`pool-agent/sandboxruntime/machine.go`) asks the driver for the name first
and returns what it finds, after only the fence check (`fenced`); `startLocked`
(`machinepower.go`) does the same through `instance`.

That holds only if every machine a driver answers by name is finished. The
archil driver's is not: `makeSandbox` (discobox-ai/vm,
`pkg/machine/archil/archil.go`) gives the Archil sandbox the VM's name and
labels first, then fences it, launches systemd and stops it. A create that
fails in-process removes it (`made.undo()`); a pool agent killed mid-create
runs no undo, and the leftover is answered as the VM. Archil labels are set
once and never change, so the driver cannot relabel a sandbox as finished.

On a real Archil pool (#2285) one create from a warm image hung in that stop,
the pool agent restarted, and the box stayed `starting`: its machine was the
half-made copy, running with nothing placed, and every start's delivery to it
failed with `EOF`. The triage reproduced the adoption against the vm
repository's fake Archil.

The same create path serves a fresh machine, the plan snapshot's copy
(`snapshotFor`), and a machine made again (`remakeMachine`, which a failed
first boot from a snapshot takes, ADR 26-11-03-986 §6). A snapshot build
(`machinesnapshot.go`) already destroys whatever holds its name before it
creates, and is not changed.

## Decision

1. **A create is marked begun, durably, in the sandbox's tree.** Before
   `ensureInstance` asks the driver to create, it writes
   `machine-create-begun` beside the machine record (`fsdurable.WriteFile`).
   It is removed, synced, only once the machine record names the machine a
   create returned (`endCreate`, after the record is written by
   `buildMachine` or `remakeMachine`), and before anything is placed on it.
   Removed as soon as the driver returned, a pool agent stopped before the
   record was written would leave a record naming the machine replaced, and
   no mark. A create that fails leaves it standing: what holds the name then
   is not known to be finished. A mark that cannot be read is an error, never standing:
   standing removes a machine, and a look that did not answer saw no mark.
   It is the
   sandbox's file, not a field of `machine.json`: a sandbox's first create
   has no record yet, and the record's writers each write a copy they read
   earlier, which would drop a field written meanwhile.
2. **A create finds no machine where the mark stands.** `ensureInstance`,
   seeing the mark, destroys the machine of the sandbox's name and confirms
   it gone (`removeMachine`) before it looks the name up, then creates as
   for a sandbox with none. A create answered that the name is taken
   (`machine.ErrExists`), which the power lock leaves to something outside
   this pool agent or to a create of its own it lost track of finishing
   late, takes nothing over either: the machine of the
   name is removed, the mark stands, and the create fails, for the next one
   to make it. A machine found by name with no mark (one a pool agent from
   before this made) is taken over as before.
3. **A create or a start makes the machine again where the mark stands**,
   before it reads anything of the machine (`settleCutShortCreate`, the first
   step of `CreateSandbox` and of `startLocked` under the power lock). With a
   machine record, `remakeMachine` removes it, makes it fresh from the
   driver's base and points the record at it, never started, so the create
   or start goes on as for a new machine. With none (a first create cut
   short), the machine of the name is removed: a create then makes it, and a
   start answers `ErrNoContainer`, as for a sandbox with none. A mark beside
   a record that names the very machine of the name is stale, and only
   cleared: the record is written only once a create returned that machine,
   and each machine a driver makes has an ID of its own (archil's sandbox,
   boxd's VM). It is what a pool agent stopped between the record and the
   mark's removal leaves, or an older pool agent, which ignores the mark,
   making or taking over the machine after it. Nor is a sandbox answered
   running from the pool's records alone while its mark stands
   (`answersRunning`): it is started, which settles it.
4. **The stop inside an Archil create is bounded in the driver, not here.**
   `makeSandbox`'s stop-and-wait is bounded only by the driver's 10-minute
   `waitLimit`; that it should force the guest off sooner and fail the create
   with that error belongs in discobox-ai/vm, and is to be filed there
   ([#2285, comment](https://github.com/discobox-ai/discobox/issues/2285#issuecomment-7545800067)). This
   repository takes it with a vm bump. Until then a hung create holds the
   box `starting` for up to that limit, and §§1–3 recover it if the pool
   agent restarts meanwhile.

## Alternatives rejected

- **Mark completion in the driver** (discobox-ai/vm), so that `Instance`
  and `Instances` skip, and `Create` replaces, a sandbox without the mark.
  Archil labels are immutable after create, so the mark would need some
  other place Archil can change afterwards; and it would fix one driver,
  where the pool agent's mark covers every driver's create. The driver
  still owes the bound in §4.
- **Record the mark in `machine.json`.** Rejected in §1: no record exists
  before a sandbox's first create, and a field set in one read-modify-write
  is lost to the next writer holding an older copy.
- **Clear the mark when the create returns, failed or not.** A failure whose
  driver undo did not remove the leftover (an undo that itself failed) would
  then be taken over by the next create, which is this bug again.
- **Bound the whole create in the pool agent** with a deadline of its own.
  How long a create may take is the driver's to know (a fresh machine, a
  copy, an image pull), and the issue asks for the bound in the driver.
- **Take over the leftover and repair it** (stop it, place it). A half-made
  machine may lack its fence, its systemd or its volumes; nothing the pool
  agent reads tells it which, and one create costs less than a wrong guess.

## Consequences

- A create the pool agent did not see return costs one more create on the
  next attempt, even when the driver had finished it: a lost answer in the
  pool agent now makes the machine again instead of taking it over. Nothing
  of the sandbox's is on such a machine yet: the mark is cleared once the
  record names it, before anything is placed.
- A machine made again by a start is made fresh from the driver's base, not
  from the plan's snapshot, as `remakeMachine` does for §6 of ADR
  26-11-03-986.
- `fenced` still refuses a machine found by name with no mark whose fence
  is not the pool's.
- A box already on a half-made machine when its pool agent is upgraded to
  this, as #2285's was, is not recovered by it: no earlier pool agent wrote
  a mark, so its machine is taken over as before. It is recovered by
  deleting the box and making it again.
