# 26-12-02-595 — The server warns when the machine running a local pool VM is short of memory

- **Status**: Accepted with #1965
- **Date**: 2026-12-02
- **Issue**: [#1941](https://github.com/discobox-ai/discobox/issues/1941)
- **Relates to**: [26-12-02-200](https://github.com/discobox-ai/discobox/pull/1942)
  (proposed: the pool restart record, which leaves this warning out),
  [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  (the pool's `host` condition, the agent's view of its own host).

## Context

When the machine running a local pool VM (vz, libkrun, wslc) is short of
memory or swapping hard, the VM's guest can stall (`rcu_sched kthread
starved`), and the server restarts the VM. The person sees the restart and
nothing before it (#1713, macOS with a vz pool).

At `11478a243`:

- The server is the process that shares the machine with a local pool VM: vz
  runs in it, libkrun in a re-exec'd `__pool-vm-launcher` child, wslc through
  its COM session. All three report `VMInfo.HostedHere`
  (`server/providers/dockerworker/driver.go`).
- The pool agent runs inside the guest. Its `availableMemoryBytes` and its
  resource report are the guest's, so it can't see the machine's memory.
- `server/providers/vmsize/memory_{linux,darwin,windows}.go` read the
  machine's total memory, to size the VM. Nothing reads how much is free.
- No pool field carries anything the server observes of its own machine.
  `conditions` is the agent's, `errorMessage` the reconciler's verdict.
- A sandbox carries its pool in every read, and `ls` and the console read
  sandboxes and pools on every listing (the console every 5 s).
- `Engine.RepairPool` logs `restarting pool VM whose Docker daemon does not
  answer` with the daemon's error and nothing about the machine.

## Decision

### 1. The server samples its own machine's memory

A process-level watch in the server (`server/internal/hostmemory`) samples
the machine every 10 s. The per-OS probes for total memory move there from
`vmsize`, which reads them through it. A sample is **critical** when the OS
says memory is nearly gone, by the OS's own measure:

| OS | Critical when |
|---|---|
| Linux | `MemAvailable` ≤ 5% of `MemTotal` (`/proc/meminfo`), or tasks fully stalled on memory ≥ 10% of the last 10 s (`/proc/pressure/memory`, `full avg10`; a kernel without PSI is read by the first rule alone) |
| macOS | the kernel's memory pressure level is critical (`kern.memorystatus_vm_pressure_level` = 4, Activity Monitor's red) |
| Windows | available physical memory ≤ 5% of installed, or available commit ≤ 5% of the commit limit (`GlobalMemoryStatusEx`) |

**Swap in use doesn't count by itself.** macOS and Linux both keep cold pages
in swap on a healthy machine, and macOS grows its swap as it goes, so "swap
used" says nothing on its own. A machine swapping hard enough to stall shows
up in the measures above: Linux's stall time, macOS's pressure level, and
memory that can't be reclaimed. The reason the warning gives names swap in
use, so the person reading it sees it.

**It clears a minute after the last critical sample.** One critical sample
raises the warning, and it stays up until no sample has been critical for
60 s. A machine hovering at the threshold shows one steady warning, not one
that flickers on every listing.

A machine whose figures can't be read is never critical.

### 2. It is recorded on each pool whose VM runs on the server's machine

A provider declares that it runs each pool's VM on the server's own machine
(`ProviderDefinition.PoolVMOnServerHost`: vz, libkrun, wslc). Every pool of
such a provider carries `hostMemoryPressure: {reason, since}` while the
machine is critical, and nothing once it clears. `since` is when the warning
was raised; `reason` is the latest figures, each whole, joined by `; `
(`1.1 GiB of 32 GiB available; swap 7.8 GiB used`), which the API promises,
so a client short of room drops whole figures rather than cutting one.

The declaration is the same fact as `VMInfo.HostedHere`, which the same
three drivers report. It is a second place for it because `HostedHere` is
learned from a running driver's `InspectVM`, inside its engine, and the
watch must know which pools to mark with no provider resolved and no VM
asked: the pools service reads it from the definition, beside
`BoxesInPoolVM`. A test pins which providers declare it, and a review note
holds a new provider to setting both or neither.

It is a pool field, not a server-wide status, because it is the pool that is
at risk: a server with only remote pools has nothing to warn about, and the
sandbox reads `ls` and the console already make carry their pool, so it
reaches both with no extra request.

It is stored on the pool row, written by the watch:

- on each change of verdict, and once a minute besides, which marks a pool
  created while the machine was already critical and refreshes the figures;
- in one transaction over every pool, which marks every such pool not
  already holding the same value and clears any other, and writes nothing
  else. Nothing else writes the column. The writers that save the whole pool
  row (enrollment, the agent's heartbeat) read it under a row lock in the
  same transaction, as they already do for every other telemetry column, so
  they write back what is there.
- The server's first sample writes the verdict whatever it is, so a mark a
  previous server process left behind is cleared, or confirmed, within 10 s
  of start.

A discobox reading its pool through the API is not sent it (ADR 26-11-23-743
§2): it describes the person's machine, not the pool's room.

### 3. `ls` and the console show it

- **`ls`** prints one warning on stderr for each pool of the listed boxes
  that carries it, after the table: the pool, since when, the reason, and
  what to do (free memory, or the pool's boxes may stall and its VM restart).
- **The console** leads its `machine` row with the warning, in the warning
  color, whether or not the resource figures beside it are known yet. The row
  re-reads the pools with every listing, so the warning appears and goes
  with the next refresh after the server's verdict changes.

### 4. A VM restart says the machine was short of memory

When `RepairPool` restarts a pool VM whose Docker daemon doesn't answer, and
the pool carries `hostMemoryPressure`, its log line carries the reason, so
whoever reads the server's log sees the likely cause beside the restart.

## Alternatives rejected

- **A server-wide status, printed once by `ls`.** It is per machine, which is
  accurate, but it needs a request of its own to every server `ls` lists, and
  a server with only remote pools would warn about a machine nothing of
  discobox's is at risk on.
- **Derive it at read time from an in-memory verdict, unstored.** It would
  never be stale, but every pool and sandbox read would need the watch and the
  pool's provider type: a parameter added to each of the sixteen places that
  turn a sandbox into its API form, and a provider instance lookup per pool
  on every listing. The stored field is read like every other, and the
  first-sample write (§2) bounds its staleness after a restart to 10 s.
- **One threshold for every OS ("available memory below 5%").** macOS doesn't
  expose a figure that means "available" (its compressor and file cache are
  counted elsewhere), and its own pressure level is what the OS acts on. Each
  OS is read by its own measure.
- **Warn on macOS's pressure level "warn" (yellow).** It is common on a
  machine that is only busy, and the issue asks for critical pressure. The
  warning would be up for hours on a healthy laptop.
- **Count swap in use.** See §1: healthy machines keep pages in swap.
- **Have the pool agent report it.** It runs inside the guest and can't see
  the machine.

## Deferred

- **The restart record's reason** ([26-12-02-200](https://github.com/discobox-ai/discobox/pull/1942)'s
  `lastRestart.reason`) naming host memory pressure. That record doesn't
  exist yet. Once 26-12-02-200 is accepted and built, its reason takes the
  pool's `hostMemoryPressure` at the restart, as §4's log line does now.
- **A memory warning for a remote pool's host** (a Docker pool on another
  machine, a cloud VM). Its agent would have to read the host, which it can
  only do where it isn't in a VM of its own. Revisit if a remote pool's host
  is seen stalling.

## Consequences

- A person sees, in `ls` and the console, that their machine is critically
  short of memory while a local pool VM runs on it, within 10 s of it
  starting and about a minute after it ends, plus the console's 5 s refresh.
- The server reads `/proc/meminfo` and `/proc/pressure/memory`, two
  sysctls, or one Windows call every 10 s, and writes the pool table at most
  once a minute, or on a change of verdict.
- Every pool row gains a nullable `host_memory_pressure` column, added by the
  schema migration; existing rows read as no warning.
