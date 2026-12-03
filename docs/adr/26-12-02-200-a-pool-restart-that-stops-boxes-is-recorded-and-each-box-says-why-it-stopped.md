# 26-12-02-200 — A pool restart that stops boxes is recorded, and each box says why it stopped

- **Status**: Accepted (§3 amended before implementation landed: a box's
  `reason` is the provider's own fixed words for what it found, not the
  pool's whole reason, since every box with the API enabled reads it and the
  pool's reason can carry an error's text; and the record is served only
  while the box is stopping, stopped or suspended, so a box a use started
  before the record was written never reads as stopped by it; and §1
  amended likewise, taking the hook its Open for implementation offered: a
  provider says it stopped the host by calling `sandbox.HostStopped`, which
  `RepairPool` is given, as soon as the host is stopped, not in a value it
  returns, so the restart is recorded before the new host's agent can report
  a box stopped. Amends [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1, the event data gaining `poolRestart`; keeps [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §13 as it stands)
- **Date**: 2026-12-02

  Accepted by the owner by merging #1942, 2026-12-02.
- **Issue**: [#1713](https://github.com/discobox-ai/discobox/issues/1713)
- **Relates to**: [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §§9 and 13 (no desired power state; a recovered box stays stopped until
  used); [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  (a pool whose host is broken is repaired); [26-12-01-242](26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md)
  (a box's out-of-memory kill, the same shape of record);
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md)
  (a running box's warning); [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §1 (an observe neither starts a box nor waits out its start).

## Context

On a Mac under memory pressure, a local vz pool's guest stalled
(`rcu_sched kthread starved`), the server restarted the pool's VM, and the
VM was back within a minute (#1713). The person saw only this:
`discobox wait` printed `502 the discobox's pool could not be reached` and
exited, and their boxes were `stopped` after one restart and `running`
after the other. Nothing said a restart had happened, or why.

What is true at `11478a243`:

- **A pool VM is the pool's one host.** On a VM-backed pool (vz, libkrun,
  wslc), one VM runs Docker, the pool agent's container, and every box as a
  container beside it. Replacing the VM stops it and boots it again from
  its disk (`RepairPool`, `server/providers/dockerworker/engine.go:360`).
  The box containers survive, and every process in them is lost.
- **When it is replaced.** The pool reconciler calls `RepairPool` in three
  places (`server/internal/resources/pools/reconciler.go`):
  - a registration that is owed or expired (`:380-385`);
  - a broken host, per ADR 26-12-01-798 (`brokenHost`, `:399-407`);
  - a failed reconcile of a pool with boxes assigned (`repairAssignedPool`,
    `:756`).

  Inside, the engine replaces the VM only when the VM is missing or not
  running, or, for a VM hosted on this machine, when its Docker daemon does
  not answer within 15 s (`dockerAnswerWait`, `engine.go:370-389`).
  Otherwise it replaces only the pool agent's container, and the boxes run
  on. A disco-vm pool's boxes are machines of their own, so repairing its
  pool machine stops none of them.
- **The restart leaves no record.** The engine drops the reason it is given
  (the `_ string` parameter) and logs `slog.Warn`. The reconciler keeps
  `repair` only as an attribute of its `pool reconcile settled` log line
  (`logSettled`), and a successful repair clears the pool's `ErrorMessage`.
  The pool row, the sandbox rows and the event stream carry nothing of it.
  Sandbox events are `created`, `updated` and `deleted`, with no cause
  (`server/internal/model/sandbox_event.go`).
- **Boxes come back stopped, and use starts them.** Box containers have no
  restart policy (`pool-agent/sandboxruntime/runtime.go`). The new pool
  agent reports each one `stopped` (`statereport.go`, `stateFromStatus`).
  Nothing restarts them (ADR 0017 §13; `ensure`,
  `server/internal/resources/sandboxes/reconciler.go`). Three things start
  a stopped box:
  - start-on-use of an action (`pool-agent/server/autostart.go`);
  - an attach, which also waits out an unreachable pool for 30 s
    (`server/internal/server/sandbox_pool_retry.go`);
  - a scheduled wake.

  So "both came back running" was a use that reached the boxes after the
  new agent came up, and "both stopped" was the rule.
- **`wait` exits on the outage.** A terminal wait is an observe. Its proxy
  gets no `poolOutageRetry` (only an attach does), and the server answers a
  pool it cannot reach with 502. `awaitTerminalBox`
  (`cli/internal/cli/terminal_drive.go:563`) reads the box: one that still
  reads `running` returns the 502 at once, and one that reads `stopped`
  gets `wait does not start it`. The triage's failing test,
  `TestWaitRidesOutAPoolThatCannotBeReachedForAMoment`, shows the first case.
- **A repair can be long.** A registered pool's broken host is repaired
  only after 4.5 minutes of silence (ADR 26-12-01-798 §1), then booted, so
  an outage can outlast any fixed retry window.

The triage asked three questions:
- how a repair is recorded and shown;
- whether `wait` rides out a pool outage;
- whether 0017 §13's "stopped until used" stands, or interrupted boxes are
  resumed.

The owner chose the last: they stay stopped, and say so.

## Decision

### 1. `RepairPool` says whether it stopped the pool's boxes

`RepairPool` returns, alongside its error, what it did:
`sandbox.PoolRepair{BoxesStopped bool, Cause string}`. `BoxesStopped` is
true when the repair stopped the host the boxes run in. For the Docker
worker engine that means the VM was replaced. `Cause` is the provider's own
one-line reason, such as `the pool's VM did not answer: its Docker daemon
did not answer within 15s`. Every implementation changes:
- `dockerworker.Engine`;
- `discovm.Runtime`, which reports `BoxesStopped: false` for a pool machine
  repair;
- `poolruntime.Provider`, which passes the result through;
- the `sandbox.PoolRuntime` interface.

The result is a return value, not an optional interface.

A repair that fails after it stopped the host still reports
`BoxesStopped`. The boxes are stopped whether or not the new host comes up.

### 2. The pool records its last restart

A pool gains `lastRestart`, written by the reconciler whenever a repair
reports `BoxesStopped`. It holds:
- `at`: when the repair began;
- `reason`: the reconciler's reason for repairing, followed by the
  provider's `Cause`;
- `sandboxIds`: the boxes it stopped (§3).

The next restart replaces it. Nothing else clears it. It is history, not
the pool's state, so a pool that came back is `active` with `lastRestart`
set. The reconciler's own verdict stays in `errorMessage`, which success
clears, as it does today.

### 3. Each box it stopped says why

The boxes a restart stopped are the ones assigned to the pool whose
`runtimeState` read `starting`, `running`, `stopping` or `suspended` when
the repair began. That is read from the server's rows, before the new
agent reports. A frozen box loses its processes too.

Each gets `poolRestart: {at, reason}` on the sandbox, the same `at` and
`reason` as the pool's record. It is served on the sandbox's read and in
its event data (`SandboxEventData`, contract `SandboxEventData` in
`server.yaml`). Writing it is a change of event data, so a
`sandbox.updated` event is recorded. No new event type is added: a box's
latest event stays all a client needs (ADR 26-10-29-316 §1).

The next restart replaces it. The first state report after `at` that
observes the box running clears it. A box that was used back up says no
more than any running box. The pool's `lastRestart` still names it.

It changes no state axis. The box is `stopped` because its container is,
and `displayState` is unchanged (ADR 0017 §7). It is not a reconcile
failure, so it is not written to `errorMessage`.

### 4. Boxes stay stopped (0017 §13 stands)

A restart does not start the boxes it stopped. They start as any stopped
box does: on use, on an attach, or at a scheduled wake. Every restart leaves
them in the same state, and §3 says why.

### 5. Where it is shown

- **`ls`** shows the record in `ERROR` when there is no reconcile failure,
  worded `stopped: its pool's VM was restarted at <time>: <reason>`. A
  reconcile failure keeps precedence (ADR 26-11-07-519). Where ADR
  26-12-01-242's `oomKill` is also set, the newer of the two is shown.
- **The console** draws it as it draws a running box's warning, on the
  line under the cursor, without changing the state dot.
- **`discobox events`** carries it in the event data. JSON output carries
  `poolRestart` as the API serves it.
- **`discobox pool get`** and the console's pool view show `lastRestart`:
  when, why, and how many boxes it stopped.
- **A command refused because the box is not running** (`wait`, and the
  observes that say `does not start it`) appends the record's wording when
  it is set.

The wording says what discobox knows: the VM stopped answering and was
restarted. It does not guess at a cause, such as host memory, that the
server has not observed.

### 6. `wait` rides out a pool it cannot reach

When a terminal wait is refused because the pool could not be reached, and
the box still reads `running`, the CLI makes the wait again. That covers
the server's 502 `the discobox's pool could not be reached`, and a 502, 503
or 504 from a hop on the way. Retries start at 1 s and back off to 5 s. The
first refusal of an outage prints one line on stderr: `the discobox's pool
could not be reached; waiting`. The ride-out ends when:
- the wait is answered;
- the box reads anything other than `running`, and §5's answer applies,
  including the pool restart when one stopped it;
- `--for` runs out, with exit 124 as for any wait that ran out;
- the person interrupts it.

The ride-out has no bound of its own. A repair can come only after
4.5 minutes of silence (ADR 26-12-01-798 §1), and a wait without `--for`
already waits without limit.

The retry is in the CLI, not the server. `wait` already calls its route
again on a loop with its deadline (`waitTerminal`). Retrying on the server
would hold one request open across the outage, inside the route's 60 s
bound, and still not cover a 4.5-minute one.

## Alternatives rejected

- **Resume the boxes a restart stopped.** It gives the same state every
  time with no action, but the owner chose to keep them stopped.
  - The programs in them are lost either way.
  - It needs a stored "was running" intent, and 0017 §9 deliberately has no
    desired power state.
  - On a host that just failed for lack of memory, starting every box at
    once brings the load straight back, and can freeze the new VM into
    another repair.
- **A pool event on the sandbox event stream** (`pool.restarted`). The
  stream is per sandbox, and a box's latest event is meant to describe it
  whole (ADR 26-10-29-316 §1). A pool event would make clients merge two
  kinds of record. A field on each box carries the same fact into the
  events the person already reads.
- **A new `displayState`** (such as `interrupted`). The box is stopped, and
  the state axes are its lifecycle (ADR 0017 §7). Why it stopped is a
  record, as an out-of-memory kill is (ADR 26-12-01-242 §3).
- **Writing the restart to the pool's or the box's `errorMessage`.** That
  is the reconciler's verdict on a failed attempt, and success clears it. A
  restart that worked is not a failure, and the record would be gone on the
  pass that wrote it.
- **Inferring the stopped boxes from the agent's first report after the
  repair** (boxes that went from running to stopped). That report can come
  after a use has already started a box again, which would hide exactly the
  box the person is asking about. The server's rows at the start of the
  repair are the boxes it stopped.
- **The server's 30 s attach retry for `wait`** (`poolOutageRetry`). It is
  sized for a hop that drops for seconds (#1218). A VM restart takes 30 to
  45 s by the report, and a broken-host repair begins after 4.5 minutes.

## Deferred

- **A warning when the host is short of memory or swap.** It is a separate
  feature: the server would have to observe the host it runs on, per
  platform. The issue asks for it as a "maybe". Filed as #1941. When it
  lands, §5's wording may name low memory where the server observed it.
- **Showing the restart while it runs.** Today the boxes read `running`
  until the new agent reports. The pool reads `registering` during a
  repair (ADR 26-12-01-798 §1), and `wait` says it is waiting (§6). A box
  state for "its pool is restarting" waits for a case where the minute it
  covers matters.

## Open for implementation

- **When the record is written.** It can be written as the replacement
  begins, through a hook the provider calls before stopping the host, or
  when `RepairPool` returns. The first shows it sooner. The second keeps
  the interface to a return value.
- **Storage.** The pool's `lastRestart` is a nullable JSON column, and the
  sandbox's `poolRestart` likewise, added by `AutoMigrate` with no
  backfill. Whether the sandbox's is its own column or part of an existing
  observation column is left to implementation.
- **The CLI's classification of an outage refusal** (§6): whether it keys
  on the status alone or also on the server's message.

## Consequences

- A restart that stopped boxes is visible in `ls`, the console, `events`
  and `pool get`, with its reason, until the box next runs. The pool keeps
  it after that.
- Every such restart leaves the boxes stopped, and use starts them, as
  before. "Came back running" is now explained by the pool's record rather
  than unexplained.
- `discobox wait` survives a pool restart. It answers once the pool does,
  or says the box was stopped by the restart.
- `RepairPool` changes signature in the interface and in every
  implementation.
- The sandbox event data and the pool resource gain a field each, in
  `server.yaml`.
