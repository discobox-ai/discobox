# 26-12-08-382 — A container box is imported onto a machine pool, and a same-server move is a new box

- **Status**: Accepted (lifts, for import alone, the deferral of "export and
  import of a machine sandbox" in [ADR
  26-10-09-106](26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md)
  (Deferred) and in [ADR
  26-11-02-023](26-11-02-023-every-machine-sandbox-mounts-its-volumes-from-its-own-data-and-cache-roots.md)
  (Deferred); supersedes [ADR
  26-11-01-122](26-11-01-122-a-harness-is-only-a-bundle-and-a-sandbox-takes-its-kind-and-platform-from-its-pool.md)
  §3; narrows [ADR 0123](0123-a-discobox-is-exported-as-its-spec-and-its-durable-tree.md)
  §6 to allow a transfer between two pools of one server, and §7 to archive
  a transfer's source once the new box is running)
- **Date**: 2026-12-08
  Accepted by the owner by merging #2190, 2026-12-08
- **Issue**: [#2165](https://github.com/discobox-ai/discobox/issues/2165)

## Context

A box can't move from a Docker pool to a machine (VM) pool, such as archil.
Two refusals block it.

**Import onto a machine pool is refused**, in three places:

- the import service, before any data moves (`refuseMachinePool`,
  `server/internal/resources/sandboxes/transfer.go`, through
  `ImageKind.TakesContainerTree`, `pkg/platform/imagekind.go`);
- the server's pool provider, for a pool that had not declared its kind
  (`Provider.ImportTree`, `server/providers/poolruntime/tree.go`);
- the machine runtime itself (`MachineSandboxRuntime.ImportTree`, and
  `ExportTree`, return `ErrUnsupported`,
  `pool-agent/sandboxruntime/machine.go`).

ADR 26-10-09-106 deferred "export and import of a machine sandbox", to be
revisited "when disco-vm can read a stopped instance's disk". That condition
is about *export*: reading a machine's files. *Import onto* a machine only
needs a container tree, which a Docker pool already exports (ADR 0123, ADR
0129).

A machine's data root already follows a container's durable layout (`pool-agent/DESIGN.md`,
Machine Sandboxes, "The data contract"; ADR 26-11-02-023, ADR 26-11-14-302).
Every machine has its data root at `/.discobox/data`. That is a driver's
data volume where it attaches one (archil with `dataDisk` on, disco-vm's
fake and docker drivers), and a directory of the machine's disk otherwise (boxd, archil by default). On that root:

- declared volumes are laid out by `volumeDir`, with their layouts recorded
  under the root's layouts directory, as a container's data root has them;
- the working root of a box that no source backs is at `.working-root`
  (`sandbox-agent/boot/workingroot.go`), which a container's data subtree
  already holds;
- each source is kept at its target's own path
  (`machineSourceDir`, `sandbox-agent/boot/wire.go`). A container keeps it at
  `sources/<slug>` instead.

The tree's `origins` are the pool's, not the box's. Both runtimes keep them
in the same place, `sandboxCore.sandboxOriginPath` under the pool's state
root (`pool-agent/sandboxruntime/runtime.go`), on the pool machine for a machine pool.

A tree carries numeric ids only: `sandboxtree.Writer` empties `Uname` and
`Gname` (`pkg/sandboxtree/sandboxtree.go`). The box's account is in the
spec the archive carries. A Linux machine takes a Linux container's id range
(ADR 26-11-12-060 §1) and deletes a guest account in its way (ADR 26-10-16-423
§14).

**`transfer` refuses a move within one server.** `discobox admin box
transfer X --to <this server>` answers "already on <server>"
(`isSameServer`, `cli/internal/cli/sandbox_transfer.go`). The guard exists
because `--to <this server> --name other` once copied a box onto its own
pool and archived the original. Moving between pools on one server is
therefore export, import and archive, by hand.

The concrete case is a manager box that leads 58 live children in a Docker
pool. They should move to the archil pool, where its newer children already
run.

The owner decided this ADR's two questions on the issue: lift the import
deferral, and keep a same-server move a new box.

## Decision

### 1. A container tree is imported onto a Linux machine pool

Import takes a pool of either kind, `oci` or `vm/<driver>`. Each of the three
refusals above goes:

- The import service refuses only a pool with no declared kind yet
  (unchanged: the provider refuses it once it has a kind). It no longer
  refuses a pool that declares a VM kind.
- The provider takes a schedulable pool of either kind.
- The machine runtime restores the tree (§2).

A tree still moves between machines, never between platforms (ADR 0145 §8,
`refuseOtherPlatform`, unchanged). So a darwin or windows machine pool
still refuses a Linux container's tree, by its platform.

The archive format doesn't change. Machine export stays deferred (§7), so
every archive holds a container's tree. If machine export is ever added, its
archive marks itself as a machine's tree.

`ImageKind.TakesContainerTree` and `NotOCIError` go, with the error text
"a machine discobox is not imported".

### 2. The tree is staged on the pool, and placed by the create's first placement

The machine runtime's `ImportTree` restores the tree exactly as the Docker
runtime's does: under the sandbox's root in the pool's state
(`sandboxRoot`), through `os.Root`, verified by its `SHA256SUMS`, removed
whole when it fails, and refused for a sandbox the pool already holds
(`ErrTreeExists`). It shares the restore with the Docker runtime instead of
keeping a second copy. It refuses one thing more: a tree whose `data` and
`sources` have more owners other than root than the placement gives back
(`provisioner.MaxTreeOwners`), answered 422 before anything is kept, since
the placement would refuse it only once it was a box, after a transfer had
archived its source. *(Amended: the first draft refused it only at the
placement. Nothing had shipped against it.)*

- `origins` lands where a machine pool already keeps origins, the same
  path the Docker runtime uses, and serves the box from there as it does for any machine box.
- `data` and `sources` stay *staged* there. They belong inside a machine,
  and the machine does not exist yet.

The create's **first placement in an instance** places them. That is after
the machine is made and the placed agent is stopped (`stopPlacedAgent`), and
before `discobox-provision apply` wires the machine. The pool copies them
into the guest's data root with the guest copy (`provisioner.Place`), laid
out as §3 says. Then the wiring runs over a data root that already holds the
box.

Placement belongs to the create, not to `ImportTree`, because only the
create knows what the placement needs:

- the sources' targets, which map `sources/<slug>`;
- the account;
- whether the machine comes from a plan's snapshot or the driver's base;
- the machine's size.

The import knows none of these. It addresses a tree by
`(project, pool, sandbox)` alone (ADR 0123 §3).

The placement is recorded in the machine's record (`machine.json`), beside
what it already records of a placement, as soon as the copy is on the
guest's disk. From then on the machine holds the tree, and nothing places it
there again, whatever its next start or root: a new root keeps the volume
that holds it. Only a machine made again with nothing of the old one's
(`remakeFresh`, or a create that finds its machine gone) is recorded without
it, and the staged tree is placed into the new machine. The staged `data`
and `sources` are removed once a start finds the machine's agent answering,
or the machine already running on its placement; a removal cut short is
finished by the next start. From then on the box's data is its machine's,
kept and lost on the same terms as any machine box's (the data contract
above). *(Amended: the first draft kept the staged copy, and placed it into
any new instance, until a start's agent answered. A start that ended between
the copy and that answer left the machine holding the tree unrecorded, and a
new root that kept its volume would have copied the import-time tree over
the box's later edits. Nothing had shipped against it.)*

An import that dies between the restore and the sandbox row leaves a staged
tree with no row. The machine runtime's volume reaper
(`WatchSandboxVolumes`) collects it after its retention, as for a container
pool (ADR 0123 §3).

### 3. One layout mapping, for every driver

| Container tree | Machine guest |
| --- | --- |
| `data/<p>` | `/.discobox/data/<p>`, as it is: declared volumes and their recorded layouts, and `.working-root` |
| `sources/<slug>` | `/.discobox/data/<target>`, where `<target>` is that source's target in the create (`machineSourceDir`) |
| `origins/` | the pool's own origins (§2), never in the guest |

No mapping is per driver. archil's `dataDisk` setting changes only what
backs `/.discobox/data`: its own volume when on, a directory on the root
disk when off. The paths under it are the same either way.

A source whose slug the create does not name is not placed. A source the
create names that the tree lacks is delivered as a create delivers it. The
cache root is not in a tree (ADR 0123 §1) and starts empty, as a
container's does.

**The restored tree wins over the new machine.** A box made from a plan's
snapshot, or a base that has files at a path the tree holds, gets the
tree's contents there, wired as the container had them. The placement
writes each placed source's record itself (`sourceRecordPath`, a bind), and
the tree's `data` carries each declared path's recorded layout, so the
wiring's `moveIn` keeps both and moves nothing over the tree:

- a source, and a path recorded as a bind, is bound from the tree, and what
  the machine had there is hidden under the bind, as a new root's is;
- a path recorded as an overlay keeps the container's upper over what the
  machine has there, as it was over the container's image;
- the working root sets the machine's own entries aside under names of
  their own (`setAsideClashes`), as at any boot.

*(Amended: the first draft set what the machine had aside at every path
and merged nothing. A source's checkout is the user's repository, and
`.carried` entries in it would show in its `git status`; and a layout the
tree records already says how its path is wired. Carrying the layout as it
is means an overlay-recorded path is the container's upper over the
machine's files, which are the same platform and harness bundles the
container's image had. An export carries no whiteouts, so a file deleted
from such a path in the container is the lower's again, as on a container
pool.)*

### 4. Origins need nothing new

`origins/<slug>.git` is restored to `sandboxOriginPath` on the pool machine.
A machine box already reaches its origins there over Git HTTP, as any
machine box does. The import still records each source as delivered
(`SourceDeliveredAt`, ADR 0123 §4), so the box does not wait for a push. Its
intake finds the checkout already at the target and does not clone again.

### 5. Ids travel as numbers, and nothing is re-owned

The tree's entries keep their numeric ids. The tree has no names to map.
The box keeps the account its spec names, and its ids mean the same on a
Linux machine as in a Linux container (ADR 26-11-12-060 §1). So the restored
files are already the account's, and nothing is re-owned to another. The
guest's copy unpacks as root and owns what it unpacks by root (disco-vm's
`Guest.CopyTo`), so the placement gives each entry back the ids the tree
states, a `chown` in the guest for each owner, before it syncs. The wiring
owns source targets and volume mountpoints as it does on every boot.
*(Amended: the first draft took the guest's copy to keep the tree's ids. It
does not, and a box placed so had a home and a checkout its account could
not write.)*

An archive whose spec records no account (a box exported from before the
create recorded its default account, ADR 26-11-19-859) is imported with
none: the import applies no default account. Its sandbox agent then runs as
the image's own account, which is root on both kinds of box, so its tree is
root's and its home root's on the machine as in the container. Nothing is
re-owned or refused. *(Amended: the first draft took such a box to get the
Linux default account, as a create does, and left re-owning or refusing it
open.)*

### 6. A move between pools on one server is a new box

`transfer --to <this server>` is allowed when `--pool` names a pool other
than the box's own. It runs the same pipe as a transfer between servers:
stop, export, import, then archive the source, or with `--keep` leave it
stopped (ADR 0123 §6–7). A same-server transfer with no `--pool`, or with
the box's own pool, is still refused, for the mistake the guard was made
for.

On every transfer, between servers too, the source is archived only once the
new box is running, not on the import's answer as ADR 0123 §7 had it. A
machine pool refuses some trees only when it places them (a link where a
source is placed, a guest with no systemd, a full disk), which comes after
the import has answered, so archiving on the answer could leave a box that
never starts and an archived original. The CLI waits up to 15 minutes, which
covers a first machine boot and its copy of the whole tree. A new box that
fails, or is not running by then, is left where it is, the source left
stopped and not archived, and the CLI names both and the way on from each:
archive the source once the new box runs, or remove the new box before
trying again. Rejected: refusing everything at the import. What depends on
the machine (its systemd, its disk) cannot be known before the create makes
it; the owner count, which can, is refused there too (§2). *(Amended: the
first draft archived on the import's answer. Nothing had shipped against
it.)*

The moved box is **a new box**:

- **A new ID.**
- **A new name.** The archived source keeps its name until purged, and a
  name is unique in its project across archived boxes too
  (`SandboxNameTaken`). So a same-server transfer requires `--name`, and
  refuses one the project holds, before it stops the box.
- **No parent link.** An archive does not carry one. The parent adopts the
  moved box again, and a person approves it (ADR 26-11-03-970).
- **Carried as by any import:** tags, the name the box reported for itself,
  secret bindings by name (the same secrets, on the same server), its
  origin, and its harness by name.

So the 58 children move with one command each, scripted as a loop, and each
then needs a re-adoption and its approval.

### 7. Machine export stays deferred

Export of a machine box, to any pool, stays deferred on 26-10-09-106's
condition: revisit when disco-vm can read a stopped instance's disk. So a box
moved onto a machine pool can't be moved again, not to another pool and not
to another server.

## Alternatives rejected

- **Move in place within one server, keeping the box's ID, name, parent,
  tags and bindings.** This was the recommendation the owner turned down. It
  would make a bulk move of a parent's children need no re-adoption. It
  also needs a second way for a box to change pools: a server-side move
  across two pool agents, a sandbox row whose pool changes under it, and
  every record keyed by the box's ID following it. A new box reuses the
  import path that already exists and is already tested. The cost is a
  re-adoption, with its approval, per moved child.
- **Make the machine in `ImportTree` and stream the tree straight into it.**
  This avoids staging a copy on the pool machine. But the import doesn't know
  the targets, account, snapshot or size the machine needs (§2). Making a
  machine at import would also leave a billed machine behind, where an import
  that dies before its row today leaves only a tree for the reaper.
- **Place the tree from the machine's sandbox agent at its first wiring**,
  fetched from the pool. That adds a new pool route and an agent-side
  restore, and the agent's version is the box's pin. The pool already copies
  into the guest at every placement.
- **Map the layout per driver.** Not needed: every driver's machine has one
  data root at one path (§3).
- **Re-own the whole tree to the guest's account at placement.** The
  account is the spec's on both kinds of box, so the ids already agree.
  Re-owning would also take away ownership the user set inside the home on
  purpose. §5 leaves only the archives with no recorded account open.
- **Derive a name for a same-server move**, such as `<name>-<pool>`. A name
  the user never chose is one more thing to rename. The command refuses
  before it stops anything, so asking costs nothing, and a loop can pass the
  name.
- **Copy server-side for a same-server move**, instead of through the
  client's pipe. One server could copy pool to pool without the bytes
  leaving it. That is a second transfer path with its own failure handling,
  for one hop. Deferred below.

## Deferred

- **A same-server transfer that streams within the server.** The bytes
  travel server → client → server. Revisit if the client's link makes a
  same-server move too slow to use.
- **Machine export**, as §7 says.

## Consequences

- A machine pool's `ImportTree` uses the Docker runtime's restore, shared.
  The pool machine needs room for the staged tree until the first
  placement.
- The machine's first placement gains a step. Its record says whether the
  machine holds the tree, so only a machine made again with nothing of the
  old one's places it again.
- The import service, the pool provider and the pool agent all take a
  machine pool, so a newer server and an older pool agent are refused by the
  agent's `ErrUnsupported`, as today.
- Tested on disco-vm's fake driver (`pool-agent/vmtest`), and end to end on
  archil from a Docker pool, with `dataDisk` both on and off.
- A box moved onto a machine pool can't be exported, so it can't be moved
  again (§7).
- A transfer takes as long as the new box takes to start, up to 15 minutes,
  before it archives the source (§6).
