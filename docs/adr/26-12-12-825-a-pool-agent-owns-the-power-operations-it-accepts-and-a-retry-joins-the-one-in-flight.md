# 26-12-12-825 — A pool agent owns the power operations it accepts, and a retry joins the one in flight

- **Status**: Proposed. Builds on
  [26-12-12-853](https://github.com/discobox-ai/discobox/pull/2447) (#2444,
  proposed in PR #2447), and is to be accepted with it or after it: it
  replaces 853 §4's interim rule that "the request ending ends the
  operation", and takes up 853's Deferred "An operation that outlives its
  request, and reattach". Narrows
  [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §10's "the response to `start` says the instruction was accepted and
  nothing more" for a pool agent's start, restart, ensure-running and
  create (§3). Changes what
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  §1's start deadline and §3's call budget bound for those calls: the
  caller's wait, no longer the operation (§5).
- **Date**: 2026-12-12
- **Issue**: [#2446](https://github.com/discobox-ai/discobox/issues/2446)
- **Relates to**: [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md),
  whose abandon seam 853 §4 extends and this ADR does not change;
  [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md)
  (§8); [26-11-15-829](26-11-15-829-a-scheduled-wake-is-kept-until-its-pool-takes-the-start.md)
  (the start epoch, §2);
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md)
  (the handover, §7).

## Context

A server restart cuts off the power operations a pool agent is running.
#2443 is one case: a new archil box's `provision apply --restart-agent` was
killed partway at a server restart, the retry found systemd refusing its
bus, and the box was marked "guest init lost" for good. From the code at
`8cde15bf1`:

- **Every power operation runs under the request's context.**
  `PoolStartSandbox` and `PoolStartAdmittedSandbox`
  (`pool-agent/server/sandbox_handlers.go:195`, `:212`) pass the request's
  `ctx` to `StartSandbox`. `MachineSandboxRuntime.StartSandbox`
  (`pool-agent/sandboxruntime/machinepower.go:44`) takes the power lock and
  runs `startLocked` with it, down to the in-guest apply. `CreateSandbox`
  (`machine.go:647`), `RestartSandbox` and `EnsureSandboxRunning` have the
  same shape. When the server's control-plane channel drops, the context
  ends and the operation is cut off where it stands. #2446's triage
  reproduces it: the apply is killed with `operation was canceled` and the
  box stays `stopped`.
- **A create is more than `CreateSandbox`.** `PoolCreateSandbox`
  (`sandbox_handlers.go:66`) first waits on its plan's snapshot
  (`AwaitSnapshot`, which answers "pending" for the server to ask again),
  then runs `pullSources` beside `CreateSandbox`, both on the request's
  context. Its answer is a `PoolSandboxInstance` with the source deliveries,
  not only success or an error.
- **The handler's comment says the start "answers with acceptance alone"
  (ADR 0017 §§9-10).** It doesn't. It answers once the start has finished,
  with its error if it failed, and the server waits for that answer
  (`server/providers/poolruntime/agent_client.go:634`).
- **The server's callers need the outcome, and the state channel can't
  carry it.** An explicit start returns the pool's refusal to the person
  who asked (`runtimeRefusal`, `server/internal/resources/sandboxes/service.go:1302`).
  A scheduled wake spends itself on an answered failure and keeps itself on
  one not answered (`startNotTaken`, `power_reconcile.go:306`). A create
  records an answered failure as `failed` (`reconciler.go:344`). The state
  report has no error and no `failed` (`PoolSandboxState`).
- **A caller's deadline is shorter than a healthy start.** An explicit
  start's wait gives each attempt a 2-minute stall deadline
  (`attach_wait.go:160`, `:292`), shorter than the provider's 30-minute
  `poolAgentStartDeadline`. The provider sends the shorter one to the agent
  as the call's budget (ADR 26-12-05-248 §3), and the agent answers
  `call-budget-spent` when it runs out, which the server reads as
  `sandbox.ErrPoolNotReachable`. A create has no call deadline and ends only
  with the reconcile's context, which a server restart cancels
  (`reconcile/engine.go:240`).
- **What a retry finds.** A retry today queues on the power lock behind
  the operation it retries, if that is still running, then runs it again
  from the start. A start's retry reruns the apply on a guest the cut apply
  left half done, which is #2443.
- **What identifies an operation today.** The start epoch
  (`Sandbox.WakeEpoch`) fences an explicit start or a scheduled wake: the
  pool agent asks the server, under the power lock, whether it is still the
  sandbox's epoch (`authorizeExplicitStart`, `power.go:1096`). It is a
  fence, not an operation's identity. Every explicit start, stop and
  restart raises it once at admission, and all of that request's retries
  reuse it. A scheduled wake and its retries share the epoch they read, and
  two wakes in a row can share one; what tells them apart is the wake time
  each start carries (`WakeAt`). Restart, ensure-running and create carry
  no epoch (`agent_client.go:660`, `:776`, `:1088`).
- **The boot already outlives its request.** A start's wait for its
  sandbox agent and the runtime-config delivery run detached
  (`finishBoot`, `power.go:873`), recorded per sandbox in `r.booting`
  (`sandboxBoot`), counted in the runtime's background set, and marked on
  disk so that the other agent of a handover sees it. A draining agent waits
  for that set (`AwaitBackground`, `pool-agent/server/server.go:259`) up
  to `handover.DrainBound`, 30 minutes.

ADR 26-12-12-853 (#2444, PR #2447) decides how long a power operation may
run: a progress deadline in the pool agent, an operation ceiling, a
`stalled` outcome for a result that is not known, and a stream of frames
on each power call so the server can tell that the pool still answers. It
leaves "whether an operation outlives its caller's request" to this ADR and
keeps today's rule until then.

## Decision

### 1. A pool agent owns every operation that brings a sandbox up, from the moment it accepts it

A start, an admitted start, a restart, an ensure-running and a create run on
a context of the pool agent's own, made from the request's context with
`context.WithoutCancel`, so it keeps the request's values and loses its end.
The operation holds the power lock as today, and runs its steps to their
end whether or not a caller still waits: the driver calls, the placement,
the in-guest apply, the boot's wait for the sandbox agent, the machine
record and the published state. A create's operation is the whole of what
`PoolCreateSandbox` does after the snapshot wait: `CreateSandbox` and
`pullSources` together, and its outcome is the full answer, the instance
with its source deliveries or the error.

A request is accepted once all of these passed, each on the request's own
context:

- authorization of the project and the pool;
- for a create, the plan snapshot's wait: a create still waiting on it
  answers "pending" as today, and was never accepted;
- the wait for the power lock: a request that gives up while queued was
  never accepted, and nothing of it runs later;
- for an admitted start, the start epoch's authorization, which runs under
  the power lock as today: an operation whose epoch is not confirmed was
  never accepted.

This holds for both runtimes, machine and Docker: the contract is the pool
agent's, in `sandboxCore`, not one runtime's. Out of scope, and unchanged:
a stop, archive or removal, which ADR 26-12-02-430 covers, and a suspend or
a power-down that freezes (Deferred).

### 2. A retry finds the operation in flight by its sandbox, and joins it only when it asks for the same thing

The pool agent keeps one operation record per sandbox, in `sandboxCore`
beside `r.booting`: the operation in flight, if any, and the outcome of the
last one, if it is kept (below). The record holds the operation's kind, its
admission (below), its place in the order the power lock accepted
operations, the boot it began (a `sandboxBoot`, unchanged), and a channel
closed with its outcome. It is the record 853 §6's `powerOperation` reports:
the operation in flight, or the last one that stalled. `sandboxBoot` stays as
it is, since its mark on disk is what crosses a handover. Nothing is added to
the API.

An operation's **admission** says which request it answers:

- an admitted start: its start epoch and its wake time, none for an
  explicit start. Every retry of one explicit start, or of one scheduled
  wake, carries the same pair. A new explicit start has a new epoch, and a
  second wake a new wake time;
- a create: its request body, compared whole. A create resent after a
  repair, an upgrade or a harness change carries a new spec fingerprint, new
  bundle pins or a new `Start`, so its body differs;
- a start without an epoch, a restart and an ensure-running: none.

A request **joins** the operation in flight when all three hold:

- **Nothing was accepted after it.** The operation in flight is the last
  one the sandbox's power lock accepted, and nothing waits on the lock
  behind it. A stop queued behind a start keeps a later start from joining
  the first: the later start queues behind the stop, so operations still
  run in the order the pool accepted them.
- **It asks for what the operation does.**
  - A start, an admitted start or an ensure-running joins a start, an
    admitted start, a restart or an ensure-running: each ends with the
    sandbox running if it succeeds. It never joins a create, which may
    carry `Start=false` or replace a stopped sandbox and leave it stopped.
    It queues behind the create as today.
  - A create joins only a create with the same admission, its body
    identical. A create with another body queues.
  - A restart never joins: it asks for a stop first.
- **Its own fence holds.** A request carrying a start epoch has it
  authorized when it joins, as §1 authorizes it. A request whose epoch is no
  longer current is refused as today (`ErrStartNotAuthorized`).

A joiner waits for the operation's outcome while its own context lives,
and answers it as the operation's own caller would (§3).

**A definite outcome is kept for the retry of the same admission.** When
an operation with an admission ends, the pool agent keeps its outcome on the
record if it is definite, whether or not a caller was waiting for it, since
an answer can be lost on its way back:

- a create's outcome, success or failure, is kept, with its full answer;
- an admitted start's failure is kept. Its success is not: a retry finds
  the sandbox running, or, if it has gone down since (a crash, a guest that
  powered off, neither of which takes the lock), starts it again;
- a stalled outcome (853 §1), and the end of the operation's ceiling (§4),
  are never kept. The outcome is not known, and 853 §6 has the retry run
  the operation again.

Only a request with the same admission reads a kept outcome: an admitted
start with the same epoch and wake time, or a create with an identical body.
It answers it without running anything. A start without an epoch, a restart
and an ensure-running never read one: a use after a failed start starts the
sandbox again, as ADR 0017 §12's auto-start does today. Reading does not
remove the outcome, so a retry whose answer is lost again reads it again.
The outcome is dropped when the power lock accepts another power operation
for the sandbox (a lock taken for housekeeping, `tryLockPower`, does not
count), and when the pool agent exits. A new admission never matches an old
outcome, so a kept outcome needs no expiry of its own. The pool agent keeps
at most one per sandbox.

The key is the sandbox, not an operation ID. The power lock already
serializes every power operation per sandbox, so the sandbox names the one
in flight, and the admission says whether a request is its retry.

### 3. A start answers with its outcome; state stays on the state channel

The answer to a start, admitted start, restart, ensure-running or create is
the outcome of the operation it accepted, joined or read: 853 §5's final
frame on its stream. A joiner's handler writes its own frames from the
shared record's step and last movement, as 853 §5 has every handler write
them, so the server judges a joined call's liveness the same way. This
narrows ADR 0017 §10's "the response to `start` says the instruction was
accepted and nothing more" for these calls. It matches what the pool agent
and the server already do, and the handler's comment changes to say so.
§10's other rule stands: state (`starting`, `running`, `stopped`) is
published only on the state channel, and 853 §6's `powerOperation` is
reported there too.

When a call's budget (ADR 26-12-05-248 §3) runs out after its operation was
accepted, the agent answers with an error type of its own,
`operation-running`, not `call-budget-spent`. The provider maps it to a new
sentinel, `sandbox.ErrPoolOperationRunning`: the pool answered, and the
operation goes on. `call-budget-spent` keeps its meaning for a request that
gave up before it was accepted, which the server reads as the pool not
answering, as today.

Every server caller keeps its rule for an answered failure. For
`ErrPoolOperationRunning` and for no answer, it sends the same request again,
which joins or reads (§2):

- An explicit start's attempt that ends with `ErrPoolOperationRunning` is
  retried with the same epoch. The attach wait reports "starting on the
  pool", not "waiting for the pool to come online", and does not start the
  pool-host ceiling (`sandboxPoolHostWaitCeiling`), which is for a pool that
  does not answer. The wait still ends when its stall deadline does, 2
  minutes after its progress mark last moved. Once 853 §5's frames carry
  when the operation's signals last moved, a movement re-arms that deadline
  as a moved progress mark does.
- A scheduled wake keeps itself on `ErrPoolOperationRunning`, as on a start
  not answered, and its next attempt carries the same epoch and wake time.
- A create's reconcile retries on `ErrPoolOperationRunning`, as on a pool
  that did not answer, and its next create, the same body, joins or reads.
- An ensure-running sent again on the next use joins.

A server restart drops an explicit start's HTTP caller with it. A person who
asks again sends a new explicit start, with a new epoch, which joins a start
in flight when §2 allows, and reads no outcome kept for the old one.

### 4. A detached operation is bounded by a ceiling of its own

The caller's deadline bounds how long the caller waits, never how long the
operation runs. The detached context carries a ceiling:
`context.WithTimeout(context.WithoutCancel(ctx), ceiling)`.

- **Until ADR 26-12-12-853 is implemented,** the ceiling is 30 minutes, a
  pool-agent constant equal to the server's `poolAgentStartDeadline`, which
  is the longest a start's request can live today. Every step that honours
  its context ends at the ceiling, as it ends at the request's end today:
  the wait for an abandoned stop (`awaitAbandoned`,
  `machinedriver.go:103`), the abandon of a restart's hung stop
  (`driveDown`), the in-guest apply, the boot's wait. So no step holds the
  power lock longer than a start's request could hold it today. A driver
  call that ignores its context holds the lock as it does today. 853 §4
  removes that.
- **Once 853 is implemented,** its progress deadline and operation ceiling
  bound the operation, and this constant goes. A stalled step ends as 853
  §4 says: its context is cancelled, a driver call that ignores it is
  abandoned through ADR 26-12-02-430's seam, and the holder lets go of the
  lock. That release, and the abandon it needs, are 853's decisions, not
  this one's.

The operation's outcome when its ceiling ends is the error the step
returned. It is not kept (§2). Under 853 it is `stalled`.

### 5. The server's deadlines become waits, not cuts

ADR 26-12-05-248 §1's 30-minute `poolAgentStartDeadline` and §3's call
budget stay, and now bound one server call's wait for its answer. That keeps
the reconcile slot and the caller from waiting for ever, and an operation
that outlives them goes on, for the next call to join. A wake's or a
create's reconcile slot is held for one attempt at most as long as today,
and freed between attempts. Where 853 §5 replaces these bounds with its
2-minute frame silence and its ceiling, those apply in the same way. The
constants' comments, which say a machine pool stops the machine when the
request ends, change to say this.

### 6. A draining agent waits for its detached operations

Each accepted operation is counted in the runtime's background set, as a
boot is (`r.background.Begin()`), from its acceptance until its outcome. A
draining agent waits for it in `AwaitBackground`, until `handover.DrainBound`
(30 minutes) ends the wait and the agent exits, which cuts what is left. With
§4's 30-minute ceiling, a drain begun after an operation was accepted waits
it out. Under 853's longer ceiling, a drain can cut an operation, which is a
pool agent exit (§8).

### 7. A handover does not carry the operation record

The record of §2 is the pool agent process's memory. During a handover
(ADR 26-11-26-536) the old agent keeps running what it accepted, holding the
power lock file, and drains it (§6). The new agent's requests wait on that
file, as today. A request that reaches the new agent cannot join the old
agent's operation. It waits for the lock and runs its own operation, which
finds the sandbox as the old one left it: running, for a start that
succeeded. An outcome kept in the old agent is not seen by the new one, and
a retry there runs the operation again (Deferred).

### 8. A create cut short by the pool agent's exit is still made again

ADR 26-12-09-772 stands. A server restart no longer cuts a create short: the
create goes on, and the server's resend joins it or reads its outcome. A
create is now cut short only by the pool agent's exit (a crash, a kill, a
host restart, a drain that ran out), which runs no undo. The
`machine-create-begun` mark's rule, made again and not taken over, applies
there as before.

### 9. What the implementation must show

These tests are part of the decision:

- A start whose caller goes away during the apply runs to the end, and the
  box reads running (#2446's triage test).
- After a start's caller went away and its apply then failed, a second
  `StartSandbox` with the same epoch and wake time answers that failure and
  runs no second apply. One with a new epoch runs the start again.
- A start sent while a create is in flight queues behind it, and a create
  with a different body sent while one is in flight queues too.
- A call whose budget runs out after acceptance is answered
  `operation-running`, and one that runs out on the lock
  `call-budget-spent`.
- A draining agent waits for a detached operation.

## Alternatives rejected

- **An operation ID the pool agent returns, which the server sends back on
  retry.** The server would have to store the ID durably to survive its own
  restart, which is the case this is for, and a person's second `discobox
  start` has no ID to send. The power lock already lets only one operation
  per sandbox run, and the admission (§2) says which request a retry is. 853
  noted its stream could carry an ID; this ADR does not need one.
- **Key on the start epoch.** The epoch is not unique per operation (two
  wakes can share one), and restart, ensure-running and create carry none.
  With the wake time it is one part of an admitted start's admission (§2).
- **Answer every start at acceptance and read the outcome from the state
  channel,** as ADR 0017 §10 says. The channel would need an outcome per
  operation with its error, and a server that missed it would need it again
  in the complete sync. 853 §6's `powerOperation` reports an operation in
  flight or stalled, for display. The caller's answer stays on its call.
- **Keep the request's context and only lengthen the server's deadlines.**
  A server restart cancels the context however long the deadline is.
- **Let any later request read a kept outcome,** or keep only the outcome
  no caller received. Rejected in §2: an answer lost on the wire would leave
  nothing kept, and a use or a new admission would be answered with an old
  failure, which turns ADR 0017 §12's auto-start into a stale error.
- **Keep a start's success.** A crash or a guest power-off does not take
  the lock, so a kept success would answer a wake's retry while the box is
  stopped, and the wake would be spent.
- **Let a start join a create, or a create join any create.** Rejected in
  §2: a create may leave the sandbox stopped, and a create with a new spec
  would have the server record the new generation as converged on the old
  build.
- **Run the operation without a ceiling until 853 lands.** A step that
  waits on its context alone would then hold the power lock until the agent
  exits, which is #2319 made permanent.
- **Answer the server `call-budget-spent` for an accepted operation too.**
  The server reads that as the pool not answering, starts the pool-host
  ceiling and tells the person the pool is offline, for a pool that answers.
- **Persist the record and the kept outcome on disk,** so a handover or an
  agent restart carries them. An agent that exits has stopped the operation,
  so a persisted "in flight" would be false, and ADR 26-12-09-772 covers the
  one leftover (a create) that matters. Deferred for the handover (§7).
- **Let a stop cancel a start in flight.** A stop queues behind a start
  today, and §2 keeps that order. Cancelling a start partway leaves the half
  done state this ADR removes.

## Consequences

- A server restart no longer cuts off a start, restart, ensure-running or
  create on a pool. The box ends up running if the operation succeeds,
  whether or not the server came back in time.
- A slow start is no longer cut on the pool at each 2-minute attempt of an
  explicit start: the attempts join it. The person's wait still ends 2
  minutes after the server last saw progress, until 853's frames carry the
  pool's progress, and then says the box is still starting on the pool,
  not that the pool is offline.
- A retry of the same admission after a definite failure reads that
  failure. A new admission, or a use, runs the operation again, so a box
  whose start failed can be started again without anything being cleared.
- A stop or an update sent while a start runs waits for that start to end,
  up to §4's ceiling. On Docker the start now holds the power lock through
  its boot's wait for the sandbox agent (`sandboxAgentReadyTimeout`,
  5 minutes), which today's start does too while its request lives. The
  server's 5-minute teardown deadline reads a stop that waited past it as
  not answered, and retries (ADR 26-11-24-783).
- The pool agent holds at most one operation record per sandbox, in
  memory, for as long as its process lives.
- The pool agent's API gains one error type, `operation-running`, and the
  server one sentinel. No request changes.

## Deferred

- **A freeze cut off** (a suspend, a sleep's power-down). A freeze cut off
  leaves the machine running or paused, and the next operation reads which.
  Revisit when one is seen leaving a machine half frozen.
- **Joining or reading across a handover.** Revisit when a failed start's
  outcome is seen run again after a handover.
