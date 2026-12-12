# 26-12-12-200 — A box caps its workload below its memory and keeps a reserve for its sandbox agent

- **Status**: Proposed. Supersedes in part
  [26-12-01-242](26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md)
  §2's limit rule, "none for a group's limit inside the box", for the
  workload cap's group (§5). The rest of 26-12-01-242 stands.
- **Date**: 2026-12-12
- **Issue**: [#2449](https://github.com/discobox-ai/discobox/issues/2449)
- **Relates to**: [26-12-01-242](26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md)
  (the kill report, and its deferred default per-box limit);
  [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  (a box's memory size); [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
  §2 (exec units); [26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md)
  (rex-server runs a box's terminals).

## Context

On 2026-12-12 the boxd box `sbx_fkg3abvm8rnng21v` stopped answering for
about 45 minutes while `deadcode` grew to 4.66 GB RSS in a 7.8 GB guest
(#2449). The pool's status and inventory polls timed out, `discobox exec`
hung, and the box sat in `degraded`. No kill was reported. The box recovered
on its own with no restart. Read from inside it afterwards: swap 1007 of
1023 MB used, and a 15-minute load average of about 85. That is a guest
thrashing on reclaim, not a crash. The kernel log could not be read, so
whether the out-of-memory killer ran is not known. Not reproduced: a real
reproduction exhausts a whole machine's memory.

What is true at `8cde15bf1`, read in code and in a live archil machine box
(pool `archil2`):

- **Nothing caps the workload.** Exec units set no `Slice=` and run in
  `system.slice` (`execs.UnitSlice`, `sandbox-agent/execs/manager.go:838`).
  So do Docker's containers (`system.slice/docker-<id>.scope`, the systemd
  cgroup driver's default parent), `nix-daemon.service` and its builds, and
  every feature's services (`xvfb`, the desktop, the bridges). On archil
  `system.slice`'s `memory.max` reads `max`. Nothing in the repository writes
  a `memory.max`, `memory.high`, `memory.min` or `memory.swap.max`.
- **Nothing protects the sandbox agent.** `discobox-sandbox-agent.service`
  (`pkg/agentlayer/units/discobox-sandbox-agent.service`) sets no
  `OOMScoreAdjust`, `MemoryMin` or `MemoryLow`, and runs in `system.slice`
  beside the workload. Its `oom_score_adj` is 0. `dbus.service` has -900 and
  `systemd-journald.service` -250, from their own units.
- **The agent's control path is small.** On the archil box, anonymous
  memory per unit: the agent 16.6 MB, the proxy bridge 14.5 MB, journald
  1 MB, dbus 0.7 MB. The agent's group also holds 171 MB of page cache.
- **The guest swaps hard before it kills.** Archil guests have 7.8 GB of RAM
  and a 4 GB zram swap at `vm.swappiness=100`; the boxd guest had 1 GB of
  swap. With swap full, reclaim evicts file pages, executables' text
  included, and they fault straight back in. The kernel counts that as
  progress, so the global out-of-memory killer can wait a long time. Every
  process in the guest, the agent included, stalls on the same reclaim.
- **No pressure-based killer can run on archil.** Its kernel has PSI built
  in but off (`CONFIG_PSI_DEFAULT_DISABLED=y`, no `psi=1` on the command
  line, no `/proc/pressure`). `systemd-oomd` needs PSI. The command line is
  the provider's, not discobox's. The boxd guest was not checked.
- **No session uses `user.slice`.** A machine box's cgroup root holds only
  `init.scope` and `system.slice`.
- **The kill report needs a live agent.** ADR 26-12-01-242 has shipped: the
  agent's `oomwatch` counts `oom_kill` in `memory.events` and reads the
  kernel's `oom-kill:` line. A kill reaches the box's state only when the
  agent can still read and report it. Its limit rule (§2) gives a
  `CONSTRAINT_MEMCG` kill at a group inside the box no limit.

## Decision

### 1. `system.slice` is the box's workload, and it is capped

The sandbox agent sets `system.slice`'s `MemoryMax` to the box's memory less
a reserve (§3), and its `MemorySwapMax` to 0. Most of what a person or a
harness runs in the box is already in `system.slice`: exec units and rex's
run scopes, Docker's containers, nix builds, and feature services. So the
cap covers them, and a feature's service added later is covered without a
drop-in of its own. What the agent starts as its own children is not; §2
says where those run.

A process that pushes the slice past its cap is killed by the kernel's
memory-cgroup out-of-memory killer (`CONSTRAINT_MEMCG`), choosing within
the slice. With no swap for the slice, its anonymous memory has nowhere to
go: reclaim drops the slice's page cache and then kills. A workload that
stays under the cap while refaulting its own file pages can still stall.
That case is deferred (Deferred), and it stalls the slice, not the agent.

No `MemoryHigh` is set. `memory.high` throttles a group above it and never
kills, which is the stall this ADR removes.

### 2. The agent's control path runs outside it, protected

A new top-level `discobox-agent.slice` holds what the agent needs to answer
the pool and start a terminal:

- `discobox-sandbox-agent.service`;
- `dbus.service`, which the agent uses to start and read units;
- `systemd-journald.service`;
- `discobox-rex.service`. Its runs are adopted into scopes under
  `system.slice` (ADR 26-12-08-817), so a terminal's processes stay in the
  workload.

The agent's unit names the slice itself. The others get a `Slice=` drop-in
from the agent layer (`pkg/agentlayer/units`) or from their feature. The
slice has `MemoryMin=256M`, so its pages are not reclaimed while it is under
that. The agent's unit gains `OOMScoreAdjust=-1000`, so a global kill never
picks it.

Whether the proxy bridges belong in this slice is left to implementation.
They carry the box's egress, not the agent's answer to the pool. Moving one
is a `Slice=` drop-in on its unit.

**What the agent runs for the box runs in the workload.** The agent starts
some commands as its own children, and those would move with its unit into
this slice, outside the cap, and inherit its `-1000`:

- monitor scripts, declared by the repository, a skill or the image
  (`sandbox-agent/monitors/runner.go:200`);
- feature provisioning commands (`sandbox-agent/provision/runner.go:975`);
- run-once commands through `execs.RunOnce`
  (`sandbox-agent/execs/oneshot.go:90`), the harness capture hook among them
  (`sandbox-agent/terminal/capture.go:180`).

Each of these runs code the agent did not write, so each is started in a
transient scope under `system.slice`, as rex's runs are adopted (ADR
26-12-08-817), with its `oom_score_adj` reset to 0. The cap then covers it,
and a global kill can choose it. A scope keeps the agent's pipes to the
command, which a transient service would not. The moment between the fork
and the scope's start, while the command is still in the agent's group, is
too short to allocate much.

The agent's own short tool calls (its `git` and `docker` CLI calls) stay its
children, in this slice. Their `oom_score_adj` is reset to 0, and the 512 MiB
floor (§3) is measured with them running.

### 3. The reserve is an eighth of the box's memory, at least 512 MiB and at most 2 GiB

The reserve is `max(512 MiB, memory / 8)`, capped at 2 GiB. It is what
`discobox-agent.slice`, `init.scope` and the kernel's own use have outside
the cap.

| Box memory | Reserve | Workload cap |
|---|---|---|
| 2 GiB (an archil box with no size) | 512 MiB | 1.5 GiB |
| 8 GiB | 1 GiB | 7 GiB |
| 32 GiB | 2 GiB | 30 GiB |

The 512 MiB floor is checked at implementation against the agent slice's
measured use under a hog. A box whose cap would be under 512 MiB (a box of
1 GiB or less) gets no cap, and the agent logs that it set none.

### 4. The box's memory is the box's own limit, or else its kernel's

The agent computes the cap when it starts, and again on each start, from
the memory the box can use:

- **A machine box** uses its kernel's `MemTotal`. A box made with
  `--memory` is a machine of that size (ADR 26-11-23-445 §5), so the same
  rule covers it.
- **A container box with its own limit** (`--memory`, ADR 26-11-23-445 §4)
  uses its cgroup root's `memory.max`. The cap then sits below Docker's
  limit, so the box's own kill, not Docker's, takes the hog.
- **A container box with no limit** uses `MemTotal`, the pool VM's or the
  Docker host's. The cap then keeps the agent ahead of its own box's
  workload, and does nothing about other boxes sharing that memory. That is
  ADR 26-12-01-242's deferred default per-box limit, and stays deferred.

The agent sets the cap with systemd's `SetUnitProperties`, at runtime, so a
reboot clears it and the next agent start sets it again from the size it
then sees. Processes started at boot before the agent run uncapped for those
seconds. darwin and Windows guests have no `system.slice`, and nothing
changes there.

Whether systemd in a privileged container box accepts the write on every
provider is checked at implementation. Where it does not, the agent logs it
and runs uncapped, as today.

### 5. A kill at the cap is the box's limit

A `CONSTRAINT_MEMCG` kill whose `oom_memcg` is the box's `system.slice` is
reported with the limit `box`, and its size is the cap the agent set. In a
container box the kernel names that group by its path on the pool VM's
side, which the agent resolves against its own cgroup root, as it already
does for the container's root. This replaces
ADR 26-12-01-242 §2's "none" for that group. A limit on any other group
inside the box, a container run in it with its own limit, still reports no
limit. Nothing else about the report changes: its count, its terminal and
its process are read as 26-12-01-242 says, and `system.slice` is where its
exec units already are.

## Alternatives considered

- **Let the workload swap, capped** (`MemorySwapMax` a quarter of the cap,
  say). The workload keeps part of the extra room zram gives, and a hog
  stalls for a bounded time before it is killed. The agent stays reachable,
  since its slice is outside. The owner decides between this, the next one
  and §1's no swap in review of this ADR.
- **Let the workload swap without limit.** The workload keeps all of zram's
  room, up to 4 GB on archil. The agent stays reachable. The hog, and every
  terminal in the box with it, can thrash inside the slice for as long as
  #2449's box did before the kernel kills anything. A new `discobox exec`
  starts its shell in that slice, so it answers but its shell stalls.
- **A workload slice of its own,** with exec units, Docker's containers
  (`cgroup-parent`), `nix-daemon` and each feature's services moved into it.
  It is the same cap with a long list of moves, and every unit a feature
  adds later lands in `system.slice`, uncapped, unless it remembers a
  drop-in. Moving the agent's four units out is the short list.
- **Keep the agent's children in its slice, with `oom_score_adj` reset.**
  A global kill could then choose a monitor or a provisioning step, but it
  would still sit outside the cap and inside the reserve. A leaking monitor
  would use up the memory §3 sets aside for the agent. Only the agent's own
  `git` and `docker` calls stay its children (§2).
- **Protect the agent alone** (`OOMScoreAdjust=-1000` and `MemoryMin`, no
  cap). A global kill then spares the agent, but nothing makes the kill
  come sooner: the guest still thrashes, and the agent stalls on the same
  reclaim. Kept as part of §2, not on its own.
- **`memory.high` below `memory.max`.** It slows the workload before the
  cap and kills nothing, so a hog that keeps growing stalls before it dies.
- **`systemd-oomd`.** It acts on PSI memory pressure, and archil's kernel
  has PSI off. Turning it on is the provider's kernel command line.
- **The agent as its own pressure killer.** Without PSI it would have to
  infer thrashing from refault counts, and pick a victim the kernel already
  picks at a cgroup limit.
- **`vm.min_free_kbytes` or `vm.overcommit_memory=2`.** Both are global, so
  neither separates the agent from the workload. Strict overcommit also
  refuses programs that reserve large virtual mappings, such as Go's
  runtime and Chromium.
- **Turn off the guest's swap.** It takes swap from the agent as well, and
  the swap device is the provider's.

## Deferred

- **`systemd-oomd`, or a pressure threshold on the cap,** once guests boot
  with PSI on. It would kill a workload that thrashes on page cache below
  the cap, which a cgroup limit does not catch. Revisit if a provider's
  kernel enables PSI, or if capped boxes are still seen stalling.
- **Resizing the cap while a box runs.** No provider resizes a running
  machine today (ADR 26-11-23-445). The cap is recomputed on each agent
  start.

## Consequences

- A process that outgrows a box is killed at the cap, quickly with no swap
  for the workload, and the agent, dbus and journald stay outside it, so
  the pool keeps hearing from the agent and the kill is reported (ADR
  26-12-01-242).
- A box's workload has less memory than today: an eighth of the box, from
  512 MiB to 2 GiB. With §1's no swap, it also loses zram's room, which on
  archil was up to 4 GB.
- `discobox-agent.slice` is new, with drop-ins moving `dbus` and
  `journald`. The agent writes `system.slice`'s limits on every start.
- An unreachable agent that never recovers, and a snapshot of what was last
  seen, are #2444 and #2445. This ADR covers the guest side of #2449: a hog
  is killed and reported, and the agent and exec stay reachable.
