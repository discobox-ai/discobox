# 26-12-01-242 — An out-of-memory kill in a box is recorded by its sandbox agent and reported as the box's state

- **Status**: Accepted (amends [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1, the event data gaining `oomKill`, and [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  §5, the `AGENT` column saying a primary terminal has ended)
- **Date**: 2026-12-01
- **Superseded in part by**: [26-12-12-200](26-12-12-200-a-box-caps-its-workload-below-its-memory-and-keeps-a-reserve-for-its-sandbox-agent.md). §2's limit rule, "none for a group's limit inside the box", for the workload cap's group, `system.slice`: a kill at the cap is the box's limit. The rest of 26-12-01-242 stands.
- Accepted by the owner by merging #1906, 2026-12-02
- Amended before anything shipped against it, 2026-12-02, in review of its
  implementation: §2's attribution of a kernel log line and its limit, and
  §4's `ERROR` precedence and console, each marked where it changed.
- **Issue**: [#1834](https://github.com/discobox-ai/discobox/issues/1834)
  (with what #1844, closed as its duplicate, carried over)
- **Relates to**: [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
  (a box's memory size); [26-11-16-372](26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md)
  §1 (a killed shell is an exit); [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md)
  (a running box's warning); [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
  §2 (exec units are collected); [0071](0071-resource-accounting-is-a-pool-agent-differenced-report.md)
  (the resources snapshot); [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  (state axes).

## Context

When memory runs out where a box runs, the kernel's out-of-memory killer
kills a process in it, and nothing in discobox says so (#1834). The box stays
`running`, its row and its events are unchanged, and the server logs nothing.
When the process was a harness, or the terminal went with it, the person sees
an agent that stopped mid-task and `409 sandbox exec has ended` from `capture`
and `wait`; only `dmesg` in the box says why. With idle auto-stop, the box
then powers off and no trace is left (#1844).

What is true at `cb96c124d`:

- **One kill stops the whole terminal.** Exec units set no `OOMPolicy`
  (`unitProperties`, `sandbox-agent/execs/systemd.go:223`), so systemd's
  default, `stop`, applies: when the kernel kills any process in the unit's
  control group (a build the agent started, or the harness), systemd stops
  the unit, and with it the shell, the shim and the harness. Reproduced in a
  box (#1844's triage): with `OOMPolicy=continue` the hog dies and the shell
  lives on.
- **The unit's own record of the kill is lost.** Exec units are
  `CollectMode=inactive-or-failed` (ADR 0038 §2), so a unit stopped for an
  out-of-memory kill is unloaded before anything asks it. Its `Result`
  (`oom-kill`), which `unitStatusFromProperties` would read
  (`sandbox-agent/execs/systemd.go:449`), is gone, and the exec is demoted
  to `lost`, "exec unit is no longer loaded"
  (`sandbox-agent/execs/manager.go:1487`).
- **The kernel counts every kill, and nothing watches the count.** A cgroup
  v2 group's `memory.events` holds `oom_kill`, counted hierarchically, for a
  global kill as well as one at the group's own limit. The resources
  collector reads it into its snapshot (`sandbox-agent/resources/collector.go:75`),
  per exec unit, and nothing compares it with the last reading. A kill in a
  process outside any exec unit, or in a unit that lives on, leaves no trace.
  The cgroup root has no `memory.events` of its own (a machine box's real
  root), though its top-level groups each do.
- **The kernel log names the process.** The kill's `oom-kill:` line in
  `/dev/kmsg` names the constraint (`CONSTRAINT_NONE` for memory running out
  where the box runs, `CONSTRAINT_MEMCG` for a group's limit), the victim's
  group (`task_memcg=`, the full path on the kernel's side, which ends in the
  exec unit's name `discobox-exec-<id>…service` when it was in one), its
  command and pid. A box container is privileged (`pool-agent/sandboxruntime/runtime.go:952`),
  so its root reads `/dev/kmsg`, but on a pool VM that log is the VM's: it
  holds every box's kills.
- **The sandbox agent's status already reaches every surface.** Its status
  (`agentstatus.Response`, `sandbox-agent/agentstatus/agentstatus.go:78`) is
  polled by the pool agent and stored on the sandbox row (`agent_status`,
  `UpdateSandboxAgentStatus`, `server/internal/store/sandboxes.go:666`). A
  report that changes the sandbox's event data records an event; nothing
  else needs adding for that. A stopped box keeps the last status it posted.
- **No surface could carry a kill.** The sandbox's states, its event data
  (`SandboxEventData`, `server/internal/model/sandbox_event.go:38`) and `ls`
  have no field for one. `ls`'s `AGENT` column is only the primary's OSC 7501
  record (`cli/internal/cli/programstatus.go:52`); a dead harness's records
  are dropped (`sandbox-agent/shimruntime/screen.go:173`), and the session's
  `execStatus` is never read, so an ended primary shows `-`, as a box that
  never reported does. `ERROR` is the recorded reconcile failure (ADR
  26-11-07-519), which reconcile clears.
- **A box may now have a memory limit of its own.** Since ADR 26-11-23-445
  a box made with `--memory` runs under a Docker memory limit inside the pool
  VM (or is a machine of that size), so the kernel picks its victim in the
  box that grew. A box with no size shares the whole of the pool VM's memory,
  as #1834 reported.

The triage put the choice as (a) the kill recorded on the exec, as its end
reason, which covers only a kill that ends a terminal, or (b) the kill
recorded as the box's state, which covers a process killed while its
terminal lives on.

## Decision

### 1. A kill in a terminal leaves the terminal running

Exec units are started with `OOMPolicy=continue`. The kernel's kill takes
the process it chose and nothing else; systemd no longer stops the unit for
it. A terminal ends after a kill only when the process killed was its shell
(or the shim), which is an ordinary exit by ADR 26-11-16-372 §1: the shim
records it, and the box powers down for `exit` as it would for any other.

Whether the shim protects itself from being the victim (its own
`oom_score_adj`) is left to implementation.

### 2. The sandbox agent records each kill from `memory.events`

The sandbox agent is the one component present in every runtime a box runs
in: a container on the host's Docker, a container in a pool VM, and a
machine of its own. So it, not the pool agent, detects kills.

- **That a kill happened, and how many,** is the sum of `oom_kill` over the
  top-level groups under the box's cgroup root (its namespace root in a
  container, the real root in a machine). The counter is hierarchical, so
  the sum covers every process in the box: exec units, the box's own
  services, and containers run inside it. A rise is a kill.
- **Which terminal it was in** is the exec unit whose own `memory.events`
  `oom_kill` rose. The agent watches each live exec unit's file (cgroup v2
  signals a change to it as a file modification) rather than reading it on
  the status tick, because a unit that ends is collected and its counter
  goes with it. A kill whose unit is already gone when it is read is still
  counted by the box-wide sum; it is then a kill in no known terminal.
- **The process's name and pid** come from the kernel log's `oom-kill:`
  line when the agent can attribute it to this box. The agent reads the log
  from when it starts, and only the kernel's own records (facility 0). In a
  machine box any such line is the box's (the kernel is the box's own). In a
  container, a line is the box's only when its `task_memcg` is one of this
  box's exec units and that unit's own `oom_kill` rose with it, because the
  log is the pool VM's: it holds other boxes' kills, and another box can
  write to it or name a group of its own after this box's unit. A kill the
  agent cannot attribute has no name. A box never reports a line it did not
  attribute to itself. *Amended before anything shipped against it
  (2026-12-02): this said any line whose `task_memcg` ended in one of the
  box's exec unit names, from the log's backlog; a userspace record, or
  another box's group named after this box's unit, would have passed, and
  the backlog's timestamps cannot be compared with the box's boot after a
  suspend.*
- **The limit that applied** is the line's constraint and where the box
  runs. `CONSTRAINT_NONE` in a machine is the box's own memory, and in a
  container the memory where it runs (the pool VM's, or the Docker host's),
  which other boxes share; the agent reports that size (`MemTotal`).
  `CONSTRAINT_MEMCG` is the box's own limit only when the group whose limit
  was reached (`oom_memcg`) is the container's root; the server has its size
  (ADR 26-11-23-445 §2). A limit on a group inside the box (a container run
  in it with its own limit), and a kill without an attributed line, have no
  limit. *Amended before anything shipped against it (2026-12-02): this said
  `CONSTRAINT_MEMCG` was always the box's limit and `CONSTRAINT_NONE` the
  machine's or the pool VM's, which words a machine's own memory as shared
  and a nested container's limit as the box's.*

The agent keeps what it recorded in its store, so a restart of the agent
within a boot keeps it. A new boot of the box starts with none: a kill is a
fact about a run of the box.

### 3. The kill travels in the agent's status and is the box's state

The agent's status (`agentstatus.Response`) gains `oomKills`: the count of
kills this boot, and the last one (`at`, the process's `command` and `pid`
where known, `terminalId` where known, the `limit` that applied, `box` or
`host`, and its size where the agent knows it). The pool agent relays it as
it relays the rest.

The server reads the last kill from the stored status and reports it as the
sandbox's `oomKill`, on the sandbox's read and in its event data
(`SandboxEventData`, contract `SandboxEventData` in `server.yaml`), with the
limit's size filled from the box's `memoryBytes` where the limit was the
box's. Unlike `program`, it is reported whether or not the box is running:
it is most needed on a box that went down because of it. It is replaced by
the next kill, and cleared by the first status of the box's next boot.

A kill changes no state axis (ADR 0017): the box is still `running`, and its
`displayState` is unchanged. A kill is not a reconcile failure, so it is not
written to `errorMessage`.

### 4. `ls` and the console show it

- **`AGENT` says when the primary terminal has ended.** An ended primary
  (`execStatus` `exited`, `failed` or `lost`) shows that status instead of
  `-`, and `oom-killed` when the last kill was in the primary terminal and
  it ended at or after the kill. A box with no record still shows `-`.
- **`ERROR` shows the last kill when there is nothing a person can act on
  in discobox to show**, as `out of memory: killed <command> in <terminal>
  (<limit>)`, the limit worded as the box's memory or as memory it shares
  with other boxes. A reconcile failure, a repair's cause and the box's
  features' provisioning keep precedence. *Amended before anything shipped
  against it (2026-12-02): this gave precedence to a reconcile failure
  alone, which let a kill hide a failed feature.*
- **The console** draws a running box's kill as it draws a running box's
  warning (ADR 26-11-07-519 §2), the line above under the cursor, without
  changing the state dot, on the same terms as `ERROR`; a stopped box's is
  not drawn, since its row says why it is down. *Amended before anything
  shipped against it (2026-12-02): this did not say a stopped box's kill is
  not drawn.*

JSON output carries `oomKill` as the API serves it.

### 5. The docs say the pool VM's memory is shared

`docs/public/getting-started.md` says that a VM pool's boxes share its
memory, that a box can ask for its own (`discobox run --memory`), and how to
raise the pool's (`discobox admin pool update --memory`).

## Alternatives rejected

- **(a) The kill as the exec's end reason only.** It covers a kill that ends
  a terminal, and with §1 that is the rare case: the usual victim is a build
  or a harness whose shell lives on. It would also say nothing of a kill in
  a process outside any terminal. The terminal attribution (a) would have
  given is kept, as a field of the box's record (§3).
- **Keep units until their `Result` is read** (`CollectMode=inactive`).
  Collection is what gives each run of a terminal a fresh unit generation
  (ADR 0038 §2), and the unit's `Result` covers only a kill that stopped the
  unit, which §1 removes.
- **The pool agent reads the kernel log and attributes kills by container.**
  It works only where the pool agent shares a kernel with its boxes and may
  read its log: not the docker provider, whose boxes run on the person's own
  Docker host, nor a disco-vm pool, whose boxes are machines of their own.
  The sandbox agent is in every box; one detector, not one per runtime.
- **Docker's `OOMKilled`.** It is set only when a container's init is
  killed at the container's limit: it misses a process inside the box, a
  global kill, and every machine box.
- **Read `oom_kill` on the status tick.** A unit that ends between two
  ticks is collected with its counter; and a tick-to-tick difference is lost
  over an agent restart. A watch plus the box-wide sum (§2) misses nothing.
- **A new sandbox state for an out-of-memory kill.** The box is running, and
  its state axes are its lifecycle (ADR 0017); a kill is something that
  happened in the box, as a reconcile warning is (ADR 26-11-07-519).
- **Write the kill to `errorMessage`.** That is the recorded reconcile
  failure: reconcile clears and rewrites it, and a kill is not one. `ls`
  shows the kill in the same column (§4) without storing it there.
- **Keep the record across boots, or for a fixed time.** Across boots, a
  box would read as out of memory long after the processes involved are
  gone; a fixed time would make `ls` and the event stream disagree about
  the same box. One boot is the run the kill happened in.

## Deferred

- **A default memory limit per box** in a shared pool VM (the pool's memory
  divided among its boxes, say), so a box that grows is the one killed
  without asking for a size. Today a box opts in with `--memory`
  (ADR 26-11-23-445). Revisit if, once kills are reported, a box's kills are
  commonly found to land in another box.
- **Telling a person when a kill happens**, beyond `ls`, the console and the
  event stream: a notification, or the console re-emitting it to the outer
  terminal. The event stream is what a watcher would build it on.
- **Auto-stop's treatment of a `lost` primary** (`sandbox-agent/autostop/autostop.go:478`),
  which #1844 raised. With §1 an out-of-memory kill no longer makes a
  primary `lost`, so it is no longer this issue's path; a `lost` primary
  stays a broken launch (ADR 26-11-16-372 §1).

## Consequences

- An out-of-memory kill anywhere in a box is visible from the host: on the
  box's read, in its event stream, in `ls` and in the console, with the
  process and the limit that applied where they could be attributed.
- A kill takes one process, not the terminal it ran in; the harness's shell,
  and a person's shell, survive a build being killed.
- The sandbox agent gains a watcher of `memory.events` files and a reader
  of `/dev/kmsg`; a box's agent reads the pool VM's kernel log and must
  publish only lines it attributes to its own exec units.
- `SandboxEventData` and the sandbox's read gain `oomKill`, and the agent's
  status gains `oomKills`; an older agent reports none, which reads as no
  kill.
- An ended primary terminal shows its status in `AGENT`, not `-`.
