# 26-12-22-334 — Boxes and their pools run in a slice with a tenth of the host's default CPU weight

- **Status**: Proposed
- **Date**: 2026-12-22; checked again on 2026-12-31 against `fbcca6756`
- **Issue**: [#2773](https://github.com/discobox-ai/discobox/issues/2773)
- **Relates to**:
  [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  §4, which leaves a box with no size, and the pool's container, without a CPU
  limit. Both stay without one.
  [26-12-12-200](26-12-12-200-a-box-caps-its-workload-below-its-memory-and-keeps-a-reserve-for-its-sandbox-agent.md)
  §1, which caps the memory of a box's `system.slice`. A pool that runs inside a
  box stays under that cap (§1 here).

## Context

A server that shares its host with a Docker pool loses the CPU to any box that
compiles. In #2773 one box's parallel `make` used up to 52 of 64 cores, and the
server's SQLite statements took over a second. The goroutine dumps show those
statements ready to run and waiting for a CPU, not waiting for a lock.

Boxes were not the only load. In a second burst the same night, the pool's own
agent used 5 to 10 cores at a time, and the pool's container as a whole used
about 13. Two causes of high CPU use in the agent were fixed on 2026-12-28
([#2889](https://github.com/discobox-ai/discobox/issues/2889),
[#2891](https://github.com/discobox-ai/discobox/issues/2891)). Whether they
caused that burst is not known, and
[#2776](https://github.com/discobox-ai/discobox/issues/2776) still tracks it.
This ADR decides only who gets the CPU when there is not enough.

In a third burst, boxes used about 48 cores and the pool agent almost none. The
server's lease renewals then timed out. With several servers on one database, a
server whose renewals keep timing out loses its lease.

Today, at `fbcca6756`:

- `boxConfig` (`pool-agent/sandboxruntime/runtime.go`) sets no parent cgroup and
  no CPU weight on a box's container. `poolContainerSpec`
  (`server/providers/dockerworker/engine.go`) sets neither on the pool's
  container, which runs the pool agent, the proxy, and BuildKit.
- On a host with systemd, Docker puts both containers in `system.slice`. A
  server that a person starts runs in `user.slice`. Each slice has the default
  weight, 100.
- The libkrun provider starts each pool VM as a child process of the server
  (`startLauncher`, `server/providers/libkrun/driver.go`). The VM's CPU threads
  run in the server's own cgroup at the server's own priority.
- BuildKit runs the steps of an image build in a `buildkit` cgroup at the root
  of the pool container, beside the container's own `system.slice`. The pool
  agent, the proxy, and BuildKit's daemon are units in that `system.slice`. A
  `RUN` step on a live pool confirmed this.
- Inside a box, the sandbox agent limits the memory of the box's `system.slice`
  (`sandbox-agent/workload/systemd_linux.go`), so that a large build cannot
  stall the box. Containers that Docker runs in the box are under that limit
  because Docker puts them in `system.slice`.
- A server may use PostgreSQL instead of SQLite. `task dev:ha` runs PostgreSQL in
  a Docker container on the server's host (`internal/cmd/discobox-dev-ha`), so
  that database is in `system.slice` too, and a box can starve it as well.

A cgroup's CPU weight counts only against its siblings, the cgroups with the
same parent. The kernel divides the CPU between `system.slice` and `user.slice`
first. A weight set on one container, or on the server's own unit, only changes
how its slice's part is divided.

### Measurements

These were taken on a 4 CPU VM with systemd 263, cgroup v2, and Docker 29.9.3. A
stand-in for the server ran in `user.slice`. It received one request every
3.2 ms, and each request needed about 8 ms of CPU, so it needed about 2.5 of the
4 CPUs. A container ran 64 busy loops. Each case ran three times for 2.5
seconds. The table gives the range of the three runs.

| Case | Median latency | 95th percentile |
| --- | --- | --- |
| No box running | 9 ms | 9 ms |
| Today's placement | 457 to 723 ms | 1473 to 1804 ms |
| Today's placement, server's scope at `CPUWeight=10000` | 509 to 1044 ms | 1334 to 2081 ms |
| Containers in a slice of their own, weight 100 | 248 to 388 ms | 832 to 1096 ms |
| The same slice, weight 10 | 9 to 12 ms | 18 to 60 ms |
| The same slice, weight 1 | 9 to 17 ms | 17 to 197 ms |
| The same slice, `CPUWeight=idle` | 9 ms | 14 to 16 ms |

At weight 10 the container still used 3.3 to 3.6 CPU seconds in each run, which
is about the CPU the stand-in left free. The triage measured a box in a slice of
weight 5 using 398% of 400% once the server's stand-in stopped.

The VM case ran the same stand-in beside four busy loops, one per CPU, in the
same cgroup:

| Niceness of the busy loops | Median latency | 95th percentile |
| --- | --- | --- |
| 0, as today | 424 to 458 ms | 1013 to 1184 ms |
| 10 | 11 to 14 ms | 23 to 75 ms |
| 19 | 9 to 11 ms | 22 to 43 ms |

A third test measured a pool inside a box. The stand-in for the server ran in
`system.slice`, as a server in a box does, against 64 busy loops:

| Placement of the busy loops | Median latency | 95th percentile |
| --- | --- | --- |
| In `system.slice`, as today | 417 to 515 ms | 1158 to 1224 ms |
| In a slice nested in `system.slice`, weight 10 | 10 to 14 ms | 30 to 182 ms |

A fourth test measured the weight of the pool's container against boxes. Inside
one slice, it ran eight boxes with 4 busy loops each, and a pool with an image
build of 16 busy loops. A stand-in for the pool agent, which needed half a CPU,
ran in the pool at ten times the build's weight.

| Pool's weight, against 100 for each box | Agent's median latency | Build's CPU, as a multiple of one box's |
| --- | --- | --- |
| 100 | 270 to 1009 ms | 0.5 to 0.6 |
| 174 | 21 to 121 ms | 1.0 to 1.1 |
| 639 | 8 to 9 ms | 3.3 to 5.9 |

Some of these cases were run again on 2026-12-31, twice each for 2 seconds, on
the same kind of VM. The medians were:

- 294 to 350 ms on today's placement, and 10 ms in a slice at weight 10;
- 242 to 323 ms for a pool inside a box today, and 12 to 13 ms in the nested
  slice;
- 281 to 445 ms beside a VM at niceness 0, and 11 to 12 ms at niceness 10.

The D-Bus calls in §2 and the build step's cgroup were also checked again, with
the sandbox base image and the pool built from `fbcca6756`. Both behaved as this
ADR describes.

## Decision

### 1. Pool containers and box containers go in a slice of their own

The engine gives these containers a parent cgroup, on a Docker daemon that uses
the systemd cgroup driver on cgroup v2:

- the pool's container;
- every container the pool agent makes: boxes, snapshot builds, and exports.

The pool's container is included for two reasons. A box's image build runs in
it, and the pool agent itself can use many cores (Context). Leaving that
container in `system.slice` would let either one starve the server as a box does
today.

Containers that discobox's engine and pool agent do not make stay where they are.
That includes a PostgreSQL container that the server uses, so the database ranks
ahead of boxes as the server does.

The parent is one of two slices:

| Where the daemon runs | Slice | What its weight counts against |
| --- | --- | --- |
| A host whose `system.slice` has no memory limit | `discoboxes.slice`, at the top level | `user.slice` and `system.slice` |
| A host whose `system.slice` has a memory limit, such as the inside of a box | `system-discoboxes.slice`, which systemd nests in `system.slice` | the other members of `system.slice`, which include a server running in the box |

The second row keeps a pool that runs inside a box under that box's memory
limit. A slice at the top level would be outside the limit, and a large nested
build could then stall the outer box again (#2449). The rule asks about the
limit, not about whether the host is a box, because the limit is what must be
kept.

`discoboxes.slice` has no hyphen on purpose. systemd reads a hyphen as nesting,
so the issue's example, `discobox-boxes.slice`, is created inside
`discobox.slice`. A weight on the inner slice would never count against the
server.

The engine passes the slice to the pool agent in its bootstrap. The pool agent
uses the slice it is given and does not choose one. All pools on one daemon
share the slice, including pools of different servers.

### 2. The slice's weight is 10, and the engine sets it through the host's systemd

The weight is a constant, 10. When nothing else wants the CPU, boxes use all of
it. When everything wants more than there is, all boxes and pools together get
about 9% of the CPU against one busy slice at the default weight of 100, and
about 5% against two.

Docker can name a parent cgroup but cannot set its weight. The engine sets it by
asking the host's systemd over D-Bus. It starts a short-lived container from the
sandbox base image, with the host's D-Bus system socket mounted, and runs
`busctl` in it. The container:

1. reads the memory limit of `system.slice`, which decides the slice (§1);
2. calls systemd's `SetUnitProperties` for that slice with `CPUWeight` 10, as a
   runtime property.

The container is not privileged, and shares no namespace with the host. It runs
without Docker's AppArmor profile and SELinux label (`apparmor=unconfined`,
`label=disable`), as the engine's other containers that reach the host do.
Docker's AppArmor profile has no rule for D-Bus, and SELinux normally keeps a
container from the host's sockets. It runs no program from the host, so it does
not matter where the host keeps its programs. Docker pulls the image for the
daemon's own CPU architecture, and the pool's container needs the same image
anyway. A process that can reach that socket as root can control the host's
services. That is no new power for discobox, because the pool's container is
already privileged and holds the Docker socket.

The engine does this before it creates or starts a pool's container, and once
for each daemon after the server starts. A box starts only through its pool's
agent, so the weight is set before any box runs. A runtime property is gone
after a reboot. The engine must start the pool's container again after a reboot,
and it sets the weight then.

The engine compares the answer with the parent the pool's container has:

| Answer | Pool's container | What the engine does |
| --- | --- | --- |
| A slice | Is in that slice | Keeps it. |
| A slice | Is anywhere else | Recreates it in that slice. |
| The call failed | Does not exist | Creates it with Docker's default placement. |
| The call failed | Exists | Keeps it where it is. A failed call never replaces a working container. |

After a failed call the engine logs a warning, starts the pool anyway, and calls
again on later passes over the pool until a call succeeds. A new container does
not go in `discoboxes.slice` after a failed call, because the engine could not
check for a memory limit. If the first call after a reboot fails, containers
that are already in the slice start at weight 100. They stay at that weight,
where a box can starve the server, until a call succeeds.

Tests confirmed both calls from such a container, on a host with neither
AppArmor nor SELinux. The weight can be set before the slice exists. It stayed
at 10 through a `systemctl daemon-reload`, and after the slice was stopped and
created again. Hosts that enforce AppArmor or SELinux are not tested yet, and §8
requires it.

### 3. The pool's container gets more CPU than a box, and its services more than an image build

- **The pool's container against boxes.** They are siblings in the slice, so
  Docker's `CpuShares` works here. The pool's container gets 10240, ten times
  Docker's default. On the Docker version measured, that is a cgroup weight of
  639, against 100 for a box.
- **The pool's services against image builds.** Inside the pool's container,
  `system.slice` gets `CPUWeight=1000`. The build steps are outside it, in
  `buildkit`, at 100. The pool agent and the proxy then come before the steps.
  `discobox-buildkitd.service` gets `CPUWeight=10`, for the work BuildKit's
  daemon does itself. In a test on a live pool, both weights took effect while a
  build step ran.
- **A build cannot choose its cgroup.** BuildKit lets each build step name a
  parent cgroup, so a box could move its steps in among the pool's services. The
  pool's `runc` wrapper (`pool-agent/cmd/discobox-pool-runc`), which starts
  every step, puts each one under `/buildkit` whatever the build asked for. If
  it cannot do that, the step does not start. The mediator cannot enforce this,
  because a build's frontend can add steps that the mediator never sees.
- **The builder's network rules must still match.** Rules in
  `pool-agent/destfence` keep the builder from addresses its pool may not reach.
  They find the builder's cgroup by its path in the pool's container, which does
  not change, and by its depth, up to `cgroupLevels`, 8. Some kernels count the
  depth from the machine's root. `system-discoboxes.slice` adds a level for each
  box that a pool is nested in, so a pool in a box in a box goes from level 8 to
  level 10, where the rules would silently stop matching. The change that adds
  the slice must also raise `cgroupLevels` to cover that nesting. A pool
  restricted to public addresses must refuse to start its builder when the
  builder is deeper than the rules cover.

**The cost: an image build also gets more CPU than a box.** Docker sets one
weight for the whole container, so when the pool agent is idle, a build gets the
container's full share. On a full host, one build gets about 86% of the slice
against one busy box, and about 44% against eight. Today the two sides are
equal. This is accepted because the alternative is worse: at a box's weight, the
agent's median latency was 270 to 1009 ms, and every box depends on the agent
and the proxy. The same cost applies when the agent itself uses many cores.

The pool agent gets no CPU limit. A limit would slow every box that waits on the
agent, and would hide a fault that needs fixing.

### 4. A pool VM on Linux runs at niceness 10

The libkrun launcher, with every thread it starts, runs at niceness 10. The VM
shares the server's cgroup, where niceness decides between threads. Lowering a
process's own priority needs no privilege and no systemd.

Sections 1 to 3 also apply to the Docker daemon inside a pool VM. There they
keep boxes from starving the pool agent in the same VM.

### 5. Existing pools move at upgrade, and existing boxes when they are rebuilt

Docker fixes a container's parent cgroup when it creates the container.

- **Pools.** The engine recreates a pool's container when its parent or weight
  is not what §§1 to 3 give it, by the table in §2. The parent is known only for
  each daemon at run time, so it cannot be part of the layout version in the
  engine's config, which is the same for every daemon. At the upgrade, each pool
  on a host that qualifies is recreated once, and its boxes keep running. Pools
  on other hosts are not recreated for this.
- **Boxes.** A box keeps its old parent until its container is next made again,
  for example by an upgrade of the box. Stopping and starting a box does not
  move it. discobox does not rebuild a box for this alone, because a rebuild
  discards what the box wrote outside its volumes. Until then, that box can
  still starve the server.

### 6. Some hosts keep Docker's default placement and are not protected

| Host | What happens |
| --- | --- |
| Docker with the `cgroupfs` driver, or cgroup v1 | Default placement. A box can still starve the server. |
| A host whose systemd the container in §2 cannot reach: no D-Bus system socket, or a user namespace remapping or security policy that still blocks the call | The same. |
| Rootless Docker | The same. Its slices belong to the user's systemd, not the host's. |
| Docker Desktop | Its daemon is in a VM, and the rules above apply inside that VM. The server runs outside the VM, so nothing here protects it. |
| A remote Docker daemon | The slice applies. It protects the pool's services and that host's other work. |
| macOS and Windows pool VMs (vz and wslc) | §§1 to 3 apply inside the VM where its daemon qualifies. The VM's priority on the host does not change (Deferred). |
| disco-vm providers | Nothing changes. Their boxes are not containers of this engine. |

On the first three rows, the engine logs a warning once for each daemon. It says
that boxes there have no lower CPU priority than the server, and why.

### 7. The server logs when it is short of CPU

The server runs a ticker and measures how late each tick is. When ticks are late
by more than a threshold, it logs a warning with the lateness and, on Linux, the
`some` figures from `/proc/pressure/cpu` when that file exists. Warnings are
rate limited. This runs on every platform, whichever sections above apply, so a
stall can be explained from the log without a goroutine dump.

### 8. The fix is checked by latency, not only by placement

The implementation adds a recipe to `verify-recipes`: with `stress-ng --cpu 0`
in a box of a Docker pool, the server's `SLOW SQL` lines and stall dumps stay
near their idle level, no lease renewal times out, and the box uses the idle
cores. The recipe repeats the check with:

- an image build with a `RUN` step that uses every core, during which the pool
  agent must also answer promptly;
- a CPU load run directly in the pool's container, which stands in for a busy
  pool agent;
- a build whose steps name `system.slice` as their parent cgroup, which must
  still run under `/buildkit`;
- a pool inside a box, where the box's memory limit must still cover the nested
  pool and its boxes, and the builder's network rules must still match.

Before the implementation merges, §2 must also be shown to work on stock Ubuntu,
which enforces AppArmor, and stock Fedora, which enforces SELinux. If either one
blocks the call, this ADR's §2 has to change. Listing such a common host in §6
is not enough.

Unit tests cover the parent and weights each container is created with. The
triage's test is the first of them.

## Open, for implementation

- How the libkrun launcher lowers all of its threads. Linux sets niceness per
  thread, and a Go program has several threads before `main` runs, so one
  `setpriority` call at the start of the launcher is not enough. Whatever is
  chosen must keep the launcher the server's direct child, since the VM's life
  is tied to that.
- The ticker's interval, warning threshold, and rate limit, and whether the
  lateness is also exported as a metric.
- The field's name in the pool agent's bootstrap.
- The name, timeout, and cleanup of the container in §2. A call that hangs must
  not hold up a pool's start.
- How the engine recognizes rootless Docker, which can also report the systemd
  driver.
- How often the engine repeats a failed call.

## Alternatives rejected

- **`CpuShares` on each box, with Docker's default parent.** The weight counts
  only inside `system.slice`. The triage measured the server's share at 212%
  with it, and 182% without it, of the 400% available.
- **A higher weight for the server.** A person's server is in `user.slice`, and
  its own unit's weight counts only there. The measurement at `CPUWeight=10000`
  is no better than today. Raising `user.slice` itself needs root, which the
  server does not have, and raises everything else the person runs. It would
  also depend on how the server was started: by the CLI, `task dev`, a service,
  or a container.
- **`CPUWeight=idle` for the slice.** It had the lowest latency in the table.
  But an idle group gets almost no CPU while anything else on the host is busy.
  The pool agent and the proxy are in this slice, and every box's network
  traffic goes through the proxy. A person's own long compile would stall all of
  them. Weight 10 keeps about 5% of the CPU for the slice when `system.slice`
  and `user.slice` are both busy.
- **Writing `cpu.weight` in the cgroup filesystem.** systemd owns the slice. In
  a test the written weight went back to 100 at the next `daemon-reload`.
- **Running the host's `systemctl` from a privileged container.** The engine
  already runs commands on a pool VM's host this way (`prepareHostOutbound`,
  `server/providers/dockerworker/host_outbound.go`). That helper needs
  `/usr/bin/nsenter` on the host, which NixOS does not have, and is built for
  the server's CPU architecture, which a remote daemon may not share. It also
  needs a privileged container in the host's PID namespace. The D-Bus call needs
  none of this.
- **`discoboxes.slice` at the top level everywhere, with the sandbox agent
  limiting that slice too.** Two slices limited separately can together use more
  than the box's limit, and so take the sandbox agent's reserve.
- **Creating containers in `discoboxes.slice` when the call fails.** The
  measured latency at 100 is close to today's, and the slice could be outside a
  memory limit that the engine failed to read.
- **A unit file in `/etc/systemd/system`, or `set-property` without
  `--runtime`.** Either one leaves a permanent change on the person's host that
  uninstalling would have to find and remove.
- **Asking the person to create the slice.** Most would not, and the server
  would keep stalling on a default install.
- **Setting the weight from the pool agent.** The agent runs inside the slice
  and starts after it exists. The engine already reaches every daemon before the
  pool's container starts.
- **A CPU limit, or cores set aside for the server.** Either one leaves cores
  idle that a build could use. ADR 26-11-23-445 leaves a box with no size
  unlimited on purpose.
- **Leaving the pool's container in `system.slice`.** Its agent and proxy would
  rank with the server, but so would every image build. The agent's own bursts
  would also keep competing with the server on equal terms.
- **The same weight for the pool's container and a box, or twice a box's.** Both
  keep an image build closer to a box's share. The fourth test above shows what
  they cost the pool agent.
- **A systemd scope for the libkrun VM.** It needs a user systemd manager, which
  a server started without one does not have. Its weight would count against the
  server only when both are in the same slice. Niceness works in both cases.

## Deferred

- **Hosts with the `cgroupfs` driver.** The same slice could be a plain cgroup
  path there, with its weight written directly. Revisit when someone runs a
  server beside a pool on such a host and reports stalls.
- **The priority of a pool VM on macOS and Windows.** Neither has cgroups, and
  each needs its own mechanism. Revisit when the lateness warning (§7) appears
  on one of them while boxes are busy.
- **BuildKit in a container of its own.** It could then have a box's weight
  while the pool agent keeps a higher one, which removes the cost in §3. It
  changes how the pool places, updates, and restricts the network of its
  builder. Revisit when image builds are reported to slow other boxes.
- **disco-vm's docker driver.** #487 may move Docker pools onto it. That work
  must carry §§1 to 3 over, or the stalls come back.
- **A setting for the weight.** Revisit when a host needs a value other than 10.

## Consequences

- A build in a box, an image build, or a busy pool agent no longer starves a
  server on the same Linux host, except on the hosts §6 lists as
  unprotected. A build finishes later when the host is busy with other work, and
  at the same speed when it is not.
- Boxes and pools also rank behind everything else on the host, such as the
  person's editor and their own builds. While a person's own build fills the
  machine, all boxes and pools share about 9% of the CPU, or 5% if
  `system.slice` is also busy. Boxes' network traffic slows with them, because
  it goes through the pool's proxy.
- On a full host, an image build gets several times the CPU of one box (§3).
- A person's own work in `user.slice` still competes with a server there on
  equal terms. This ADR does not change that.
- The first server start after the upgrade recreates the container of each pool
  on a host that qualifies, once. That includes pools inside a libkrun, vz, or
  wslc VM. A build that is running in the pool then fails.
- The host's Docker daemon does some work for boxes itself, such as unpacking an
  image and committing a snapshot. That work stays in `system.slice` and still
  competes with the server as it does today.
- Starting a pool runs one more short-lived container on its daemon. Its call
  changes a runtime setting of the host's systemd, for a slice that only
  discobox uses.
- `systemd-cgls` and `systemd-cgtop` show all of discobox's containers on a host
  in one place.
