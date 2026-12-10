# 26-12-10-662 — An archil box on a data disk starts, stops and deletes, and nothing rebuilds it on a new root

- **Status**: Proposed (would supersede in part
  [26-10-27-345](26-10-27-345-a-machine-sandbox-is-made-again-in-place-and-its-bootstrap-names-where-its-agent-listens.md)
  §1's "A data volume" mode, where a rebuild gives a machine a new root
  that keeps its volumes, and
  [26-11-14-302](26-11-14-302-a-boxs-working-root-is-durable-when-no-source-backs-it.md)
  §4, which decides when a machine may have that new root: every machine
  is rebuilt in place on the root it has)
- **Date**: 2026-12-10
- **Issue**: [#2357](https://github.com/discobox-ai/discobox/issues/2357)
- **Relates to**: disco-vm ADR 26-12-09-169 (data and cache disks removed),
  disco-vm ADR 26-12-09-454 (an Archil VM with a data disk keeps working and
  keeps its disk; discobox-ai/vm#306), [#1953](https://github.com/discobox-ai/discobox/issues/1953)

## Context

discobox pins disco-vm at `7fddeed` (`server/go.mod`, `pool-agent/go.mod`).
disco-vm then removed data and cache disks (disco-vm ADR 26-12-09-169,
discobox-ai/vm#293): `machine.Instance.Data`, `Capabilities.Attaches`,
`machine.VolumeData`/`VolumeCache`, `machine.DataVolume`/`CacheVolume` and
`engine.CreateOptions.Data`/`Cache` are gone. Every driver fix after that,
discobox-ai/vm#318's staged Daytona copy and the Boat driver included, is out
of discobox's reach until it builds against them.

Which of discobox's boxes have a disk:

- The pool agent links only the archil and boxd drivers
  (`pool-agent/drivers.go`; daytona joins with #2353). Of those, only archil
  ever attached a volume, a data volume and no cache volume, and only when its
  provider's driver configuration set `dataDisk: true`, which was off by
  default. The server's own local driver hosts no pool agent yet
  (`server/providers/discovm/DESIGN.md`). So a box on a data disk is an archil
  box made by a pool whose provider set `dataDisk: true`.
- `createMachine` (`pool-agent/sandboxruntime/machine.go`) asks for the data
  volume, and a cache volume, wherever the driver attaches one. The sandbox
  agent finds the data volume mounted at `/.discobox/data`
  (`machineDataVolume`, `sandbox-agent/boot/boot.go`). It mounts the box's
  declared paths and sources from it, and records on the volume that the
  sandbox's data is kept there (`sandboxconfig.MachineDataWiredFile`,
  `pkg/sandboxconfig/machinedata.go`).
- The pool reads that line at each start (`recordDataOnVolume`,
  `wiredThisStart`) into `machine.json`'s `DataOnVolume`. Only a machine that
  has it is given a new root when rebuilt: `remakeOnNewRoot` asks for one, and
  `upgradeMachine` (`engine.Upgrade`) makes it at the next start
  (`machinepower.go`). Every other machine is placed again on the root it has
  (ADR 26-10-27-345 §1, ADR 26-11-14-302 §4).

ADR 169 had each disk-backed VM's workspace exported and restored onto a
root-backed VM before the upgrade, and an unmigrated VM blocked from start,
destruction and cleanup. That is how vm `main` builds today
(`requireRoot`, `pkg/machine/archil/archil.go`). The owner chose otherwise: an
existing VM keeps starting, stopping and being deleted, its delete deletes
its disk, and nothing else is done with it. disco-vm ADR 26-12-09-454
(discobox-ai/vm#306) supersedes 169's rollout for Archil to do exactly that:

- **A VM has a data disk** when its sandbox lacks the root-only label and a
  disk of its name exists. New VMs never have one.
- Start mounts the disk at `/.discobox/data`. Stop, Attach, guest operations,
  Service and SetEgress work as before.
- Destroy removes the VM's sandboxes, then its disk. With no sandbox left, a
  disk is kept.
- Commit, a VM or root made from it, and membership of a pool are refused
  (`machine.ErrUnsupported`). So is a cold start of a VM whose disk is gone.
  Upgrade keeps the disk.
- `dataDisk` stays a removed key: a configuration that still has it, whatever
  its value, is refused (`machine.Normalize`). The server opens a driver with
  the provider's `driver` object (`machine.New`), and the pool agent validates
  the same object in its bootstrap (`pool-agent/bootstrap.go`). An archil pool
  whose provider has the key fails to open on both. A driver field can't
  change while its provider has pools (ADR 26-11-11-080 §5), so an owner
  can't remove it.

## Decision

### 1. discobox builds on disco-vm with ADR 26-12-09-454

The vm pin in `server/go.mod` and `pool-agent/go.mod` moves to a disco-vm
that has ADR 26-12-09-454, never to one with ADR 26-12-09-169 alone. On the
latter, a data-disk box can't be started or deleted at all. discobox
migrates no workspace off a disk: there is no export, no restore, and no
inventory step before the bump.

### 2. A box on a data disk starts, stops and deletes, and nothing else

Such a box keeps its disk and works as it does today: it starts, stops,
pauses, attaches, runs its terminals and exec, and is reached at its service.
A delete deletes it and its disk, through the driver's Destroy.

discobox asks nothing else of it. Two calls the driver refuses for such a VM
are never made for one:

- **Commit.** A pool commits only its snapshot builds' machines
  (`machinesnapshot.go`), which are made fresh and never have a disk.
- **A copy of it.** A box is made from a snapshot or fresh, never from another
  box's VM (`snapshotFor`).

### 3. Every machine is rebuilt in place

The pool gives no machine a new root. A rebuild (a spec change, a project
layer, a frozen or running box's new bootstrap) places the bootstrap, the
agent, its units and pins again on the root the machine has, as every
machine without a data volume already is (ADR 26-11-23-458). A box on a data
disk is rebuilt the same way. Its disk is mounted at its next cold start, and
its workspace stays on the disk.

This removes the data-on-volume path from the pool agent:

- `keepsDataOnVolume`, `recordDataOnVolume`, `wiredThisStart`,
  `remakeOnNewRoot` and `upgradeMachine`;
- `machineRecord`'s `DataOnVolume`, `NewRoot`, `NewRootSnapshot` and
  `NewRootAsked`;
- `createMachine`'s `opts.Data` and `opts.Cache`.

A `machine.json` written before still reads, and those keys are ignored. A
new root it asked for and never finished is dropped: the machine is placed
again on whatever the driver answers for its name.

### 4. The sandbox agent still wires a mounted data disk

A box on a data disk keeps its workspace there, and the disk is mounted at
`/.discobox/data` at every cold start. So the sandbox agent keeps
`machineDataVolume` and everything it gates: wiring from a mounted data
volume, the adoption of an older agent's layouts (`adoptLegacyLayouts`), and
the working root's place on the volume. A box's agent is its own pin, and any
pin, older or newer than this change, wires the disk as before.

Only the record kept for the pool goes: the line on the volume
(`sandboxconfig.MachineDataWiredFile`, `MachineDataWiredLine`,
`MachineWorkingRootWired`), whose one reader was the new-root gate.
`sandboxconfig.MachineWiredFile` stays: it is what keeps a start from wiring
twice.

### 5. What the driver refuses is the box's error, never a cue to remake or reap it

disco-vm refuses a cold start of a box whose disk is gone, so that its guest
never comes up without its workspace. A start that gets `machine.ErrUnsupported`
fails with the driver's message. The box is not given a fresh root, not
remade by its name (ADR 26-12-09-772 remakes only a create marked begun), and
not reaped as broken. It can still be deleted. Recovering the workspace stays
an operator's job, as in #1953.

A delete that removes the VM and then fails to delete its disk fails with the
driver's message, which names the disk. Asked again, the delete finds no VM
and succeeds. The disk is kept (ADR 454: a disk with no sandbox has no
owner), shows in the driver's resource listing, and is deleted by an
operator.

### 6. The server drops `dataDisk` from every stored archil provider

At start, the server removes `dataDisk` from the `driver` object of every
archil provider row, whatever its value, as `dropDeliverProviderKey`
(`server/internal/store/vmproviders.go`) removes a key the store no longer
holds. Rows without it are not written. The pool's placement carries the
driver configuration in its fingerprint (`poolmachine.go`), so a pool whose
row changed is placed again with a bootstrap that has no `dataDisk`.

The key doesn't decide anything any more. A new VM never has a disk, whatever
the configuration says. An existing VM's disk is found by the driver from
the VM and the disk's name, never from the configuration (ADR 454).

## Alternatives rejected

- **Export each workspace onto a root-backed box before the bump** (disco-vm
  ADR 169's rollout): a discobox release on the old pin that copies each
  data-disk box's workspace onto its root and verifies it. The owner does not
  want workspaces moved off their disks. It would also need a machine tree
  export discobox doesn't have (`ExportTree` answers
  `ErrUnsupported`, `machine.go`).
- **Block such boxes, and only surface the refusal** (vm `main` as it is,
  with ADR 169 alone): every data-disk box could then be neither started nor
  deleted until an operator migrated it by hand. The owner wants them to keep
  working.
- **Keep the new-root rebuild for boxes on a data disk.** ADR 454's Upgrade
  keeps the disk, so it would still work. But `machine.Instance` no longer
  says a VM has a disk, so the pool would have to trust the guest's
  `.discobox-wired` line alone, with no driver fact behind it. A rebuild in
  place already serves every other machine. Keeping it would also keep a
  second rebuild path alive for a set of boxes that only shrinks: the owner
  asked for start, stop and delete, and nothing else.
- **Drop only `dataDisk: false` and keep `true`, so that its pool fails with
  guidance.** That would take down every box of the pool, though each keeps
  working on the new pin. A pool kept down until its provider is replaced
  can't be repaired without deleting its boxes.
- **Leave stored provider rows alone.** The pool fails to open with
  disco-vm's message, and the owner can't change a driver field short of
  replacing the provider and its pools.

## Consequences

- discobox builds on disco-vm's `main` once it has ADR 454 (and the bumps
  before it, #2353 and #2072). The Daytona copy fix, Boat and later driver
  fixes can follow.
- New archil boxes are root-backed, whatever their pool's provider once said.
  A pool that had `dataDisk: true` holds both kinds of box, and only the
  older ones have a disk.
- A box on a data disk can no longer have a new root. A rebuild keeps its
  root, as on boxd, and its workspace stays on its disk.
- A data disk left after a failed delete, or after its sandbox was lost
  (#1953), is an operator's to delete or recover. discobox never deletes a
  disk by its name.
- The sandbox agent's data-volume wiring stays, for archil boxes made before
  this change, until no such box is left. Removing it then is a later change
  that needs no ADR.

## Left to implementation

- Whether the pool agent also drops `dataDisk` from a bootstrap placed before
  the server's migration (§6). That matters only if a new pool agent can start
  on an old placement.
- How a start refused with `machine.ErrUnsupported` reads on the box (§5):
  its state and the words the CLI and console show.
- What an upgrade asked on the old pin and cut short left (§3): which of the
  VM's sandboxes the driver answers for its name, checked on real Archil.
- The real-Archil check ADR 454 asks of discobox: a data-disk box made on the
  old pin starts, stops, is rebuilt, and keeps its workspace across a restart
  on the new one, and its delete deletes its disk.
