# 26-12-12-825 — A pool agent owns the power operations it accepts, and a retry joins the one in flight

- **Status**: Accepted. To be implemented with [26-12-12-853](26-12-12-853-a-power-operation-fails-on-silence-not-elapsed-time-and-an-unknown-outcome-is-stalled-not-failed.md)
  (#2444, merged in PR #2447) or after it, never before (§4). 853 decides a power operation's
  outcomes, succeeded, failed or stalled, and bounds each of its steps. This
  ADR lets an operation outlive the server's wait, and answers that wait
  `operation-running`, as 853 §6 relies on (§3). Narrows
  [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §10's "the response to `start` says the instruction was accepted and
  nothing more" for a pool agent's start, restart, ensure-running and create
  (§3). Changes what
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  §1's deadlines and §3's call budget bound for those calls: the caller's
  wait, no longer the operation (§5).
- **Date**: 2026-12-12
  Accepted by merging #2451, 2026-12-16
- **Issue**: [#2446](https://github.com/discobox-ai/discobox/issues/2446)
- **Owner's decisions**: where a create is accepted (§1), what an explicit
  stop behind an accepted start is answered (§3), and what bounds a step that
  only its request bounds today (§4): "go with recommended answers" (owner,
  2026-12-16, on #2446).
- **Relates to**: [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  §2, whose waits for an abandoned call, and a restart's stop, take a fixed
  bound on the detached context inside an accepted operation (§4);
  [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md),
  which is not changed (§8);
  [26-11-15-829](26-11-15-829-a-scheduled-wake-is-kept-until-its-pool-takes-the-start.md)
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
- **A create is more than `CreateSandbox`.** It reaches `PoolCreateSandbox`
  (`sandbox_handlers.go:66`) as an inner request over the
  `discobox-create.v1` WebSocket (`pool-agent/server/create_protocol.go:30`).
  The stream's end closes the inner server (`createprotocol.Serve`), which
  ends the create's context. The handler first waits on its plan's snapshot
  (`AwaitSnapshot`, which answers "pending" for the server to ask again),
  then runs `pullSources` beside `CreateSandbox`. Its answer is a
  `PoolSandboxInstance` with the source deliveries. The server sends a
  create no budget, and its wait ends only with the reconcile's context.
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
- **How a call's budget ends today.** The provider sends the earliest
  deadline on a start call to the agent as its budget (ADR 26-12-05-248 §3).
  For an explicit start that is the attach wait's attempt, a 2-minute stall
  deadline (`attach_wait.go:160`, `:292`), shorter than the 30-minute
  `poolAgentStartDeadline`. The agent ends the request a margin early and
  answers 503 `call-budget-spent`. The provider reads a 503 as
  `sandbox.ErrPoolNotReachable` (`mapPoolClientError`,
  `agent_client.go:1424`). When the budget was the caller's own,
  `expiredCallError` (`provider.go:1434`) waits out the margin and returns
  the caller's context error instead, which the attach wait does not retry.
  So the attempt ends, and with it the operation on the pool.
- **What a retry finds.** A retry queues on the power lock behind the
  operation it retries, if that is still running, then runs it again from
  the start. A start's retry reruns the apply on a guest the cut apply left
  half done, which is #2443.
- **What identifies an operation today.** The start epoch
  (`Sandbox.WakeEpoch`) fences an explicit start or a scheduled wake: the
  pool agent asks the server, under the power lock, whether it is still the
  sandbox's epoch (`authorizeExplicitStart`, `power.go:1096`). It is a
  fence, not an operation's identity. Every explicit start, stop and
  restart raises it once at admission, and all of that request's retries
  reuse it. A scheduled wake and its retries share the epoch they read, and
  two wakes in a row can share one; the wake time each carries (`WakeAt`)
  tells them apart. Restart, ensure-running and create carry no epoch
  (`agent_client.go:660`, `:776`, `:1088`).
- **The boot already outlives its request.** A start's wait for its
  sandbox agent and the runtime-config delivery run detached
  (`finishBoot`, `power.go:873`), recorded per sandbox in `r.booting`
  (`sandboxBoot`), counted in the runtime's background set, and marked on
  disk so that the other agent of a handover sees it. A draining agent waits
  for that set (`AwaitBackground`, `pool-agent/server/server.go:259`) up
  to `handover.DrainBound`, 30 minutes.
- **A create re-delivers credentials after it lands.**
  `ensureSandboxCreated` (`reconciler.go:677-686`) checks, after every
  create, whether the sentinels and grants it carried are still current, and
  marks them for delivery again if not.

ADR 26-12-12-853 (#2444, merged from PR #2447 at `d3685893c`) decides how a power
operation ends and how long each step runs. It ends succeeded, failed (a
definite "no") or stalled (the outcome is not known), and the pool agent
answers a stalled one with 503 and the error type `operation-stalled`, which
the server reads as `sandbox.ErrPoolOperationStalled` (853 §§1, 3). Each step
has a window the pool agent keeps: a silence window that movement renews,
with a 2-hour ceiling, or a fixed window (853 §2). Which signal each step
watches is #2476's, and until then every step keeps today's bound as its
fixed window. What a stalled step does with the power lock is #2477's. 853
reports an operation in flight or stalled in the state report's
`powerOperations` (853 §5), keeps the server's bounds on its calls, and
relies on this ADR to let the operation outlive them (853 §6).

## Decision

### 1. A pool agent owns every operation that brings a sandbox up, from the moment it accepts it

A start, an admitted start, a restart, an ensure-running and a create run on
a context of the pool agent's own, made from the request's context with
`context.WithoutCancel` and bounded as §4 says. It keeps the request's values
and loses its end. The operation holds the power lock as today, and runs its
steps to their end whether or not a caller still waits: the driver calls,
the placement, the in-guest apply, the boot's wait for the sandbox agent,
the machine record and the published state. A create's operation is
`CreateSandbox` and `pullSources` together, and its outcome is the full
answer, the instance with its source deliveries, or the error.

A request is accepted once all of these passed, each on the request's own
context:

- authorization of the project and the pool;
- for a create, the plan snapshot's wait: a create still waiting on it
  answers "pending" as today, and was never accepted;
- the wait for the power lock: a request that gives up while queued was
  never accepted, and nothing of it runs later, as 853 §6 requires;
- for an admitted start, the start epoch's authorization, which runs under
  the power lock as today;
- for a create, the **early** snapshot question asked again once it holds
  the lock (`AwaitSnapshot` in Docker's `CreateSandbox`, and the machine
  create's early check). A create is accepted there, on both runtimes and
  every path, and an `ErrSnapshotPending` from it means it was never
  accepted: its "pending" is answered as today, it is not kept, and it
  drops nothing.

A create asks the snapshot question a second time, **late**, where it
rebuilds (Docker's `deliveredImage`, and a machine create of the same spec
that must remake the machine). Steps with effects run before that late
question: the bundle record, the source adoption and settling, a restart
into moved pins, Docker's base-image resolution, and on a machine
`settleCutShortCreate`'s remove-and-remake (ADR 26-12-09-772) and the
archive marker. They run detached, since a server restart cutting them is
#2441's and #2443's bug on a create. A late "pending" is therefore the
outcome of an accepted operation: answered "pending" as today and never
kept (§2). Its acceptance dropped any kept outcome, as every power
operation's does. What the steps before it did stays done. The
next create redoes or finds it, as each step does today on a retry.

`pullSources` starts beside `CreateSandbox` today, before the lock is held.
It moves inside the accepted operation and starts at acceptance, after the
early question, beside the create's steps as today. A create cut or answered
"pending" before acceptance pulls nothing. One answered a late "pending" may
have pulled its sources, and the next create reuses what they left.

No step of an accepted operation runs on the request's context. Every step
takes the detached context, bounded as §4 says.

This holds for both runtimes, machine and Docker: the contract is the pool
agent's, in `sandboxCore`, not one runtime's. Out of scope, and unchanged: a
stop, archive or removal, which ADR 26-12-02-430 covers and 853 §6 keeps on
its request, and a suspend or a power-down that freezes, which 853 §2 also
leaves out (Deferred).

### 2. A retry finds the operation by its sandbox, and joins or reads it only when it asks for the same thing

The pool agent keeps one operation record per sandbox, in `sandboxCore`
beside `r.booting`. It holds the operation in flight, if any, or the outcome
of the last one, if it is kept (below). The record holds the operation's
kind, every admission it answers (below), its place in the order the power
lock accepted operations, the boot it began (a `sandboxBoot`, unchanged,
since its disk mark is what crosses a handover), and a channel closed with
its outcome. Its operation in flight is what 853 §5's `powerOperations`
reports as `running`, until it ends. A stalled outcome goes to 853 §5's
stall record, which is for display, or for a create to the reconciler's
(853 §4): this record never keeps it, and never answers with it (below). Nothing is added to the API's requests.

A request's **admission** says which request it is a retry of:

- an admitted start: its start epoch and its wake time, none for an
  explicit start. Every retry of one explicit start, or of one scheduled
  wake, carries the same pair. A new explicit start has a new epoch, and a
  second wake a new wake time.
- a create: the fields of its request that decide what is built: the spec
  fingerprint, the bundle and harness pins, the harness change, `Start`,
  the size, and the sources to pull. A create resent after a repair, an
  upgrade or a harness change differs in one of them. The credential and
  egress fields (sentinels and their grants and generations, raw secrets,
  secret metadata, egress policy, gateways) are not part of it: they change
  between attempts with nothing to rebuild, and the server delivers them
  again after the create (the sentinel check in `ensureSandboxCreated`, and
  `updateAfterCreate`'s proxy-policy mark for egress and gateways).
- a start without an epoch, a restart and an ensure-running: none.

The record keeps the admission of the request that began the operation, and
adds the admission of every request that joins it. A request **joins** the
operation in flight when all three hold:

- **Nothing was accepted after it.** The operation in flight is the last
  one the sandbox's power lock accepted, and no power operation waits on the
  lock behind it. A stop queued behind a start keeps a later start from
  joining the first: the later start queues behind the stop, so operations
  still run in the order the pool accepted them.

Today's lock counts no waiters, so the record does. A request for a **power
operation** registers on the record before it waits for the lock, and the
join decision and that registration happen under one per-sandbox mutex, the
record's, so a join and a waiter never pass each other unseen. A waiter's
registration is removed, under the same mutex, on every way it leaves: once
it is accepted, and on every exit before that, when its context ends on the
lock, it reads a kept outcome, it ends "pending", or a fence refuses it (the
start epoch, a harness fence, `ErrArchived`). A registration that outlived
its request would keep every later retry from joining, and that retry would
run the start again, which is #2443. The power
operations are: a start, an admitted start, a restart, an ensure-running, a
create, a stop, an archive, a removal, a suspend, a power-down and a harness
change. They block a join, and their acceptance drops a kept outcome.
Housekeeping that takes the lock does neither, whether it takes it with
`lockPower` or `tryLockPower`: the freeze settle (`machinepower.go:270`),
the resume in the background (`machine.go:2585`), a tree import and a cache
clear.
- **It asks for what the operation does.**
  - A start, an admitted start or an ensure-running joins a start, an
    admitted start, a restart or an ensure-running: each ends with the
    sandbox running if it succeeds. It never joins a create, which may
    carry `Start=false` or replace a stopped sandbox and leave it stopped.
    It queues behind the create.
  - A create joins only a create with the same admission.
  - A restart never joins: it asks for a stop first.
- **Its own fence holds.** A request carrying a start epoch has it
  authorized when it joins, by asking the server whether the epoch is still
  current (`authorizeStart`), not by the rest of `authorizeExplicitStart`:
  its `finishSuspend` needs the power lock, which the joiner doesn't hold. A request whose epoch is no
  longer current is refused as today (`ErrStartNotAuthorized`).

A joiner waits for the operation's outcome while its own context lives,
and answers it as the operation's own caller would (§3).

**A known outcome is kept, for every admission the operation answers.**
When an operation ends succeeded or failed (853 §1), the pool agent keeps
its outcome on the record, whether or not a caller was waiting, since an
answer can be lost on its way back:

- a create's outcome, succeeded or failed, with its full answer;
- a failed outcome, for every epoch-bearing admission the record holds,
  whatever kind of operation began it. An explicit start that joined an
  ensure-running or a restart keeps that operation's failure under its own
  epoch. A start's success is not kept: a retry finds the sandbox running,
  or, if it went down since (a crash, a guest that powered off, neither of
  which takes the lock), starts it again.

Never kept, and dropping nothing:

- "pending" (`ErrSnapshotPending`), which is not an outcome (§1);
- a stalled outcome (853 §1), whatever made it: a step's window, a
  provider call whose outcome is not known, or the end of the operation's
  context (§4). Its retry runs the operation again.

A request whose admission is one of those the record holds reads the kept
outcome and answers it without running anything. So in this order the
second request still reads the failure:

1. An explicit start at epoch 5 is cut by a server restart.
2. The person starts again, at epoch 6, and joins it.
3. That call's wait ends with `operation-running` (§3).
4. The start fails.
5. The retry at epoch 6 reads the failure kept under 5 and 6.

A request checks for a kept outcome under its own admission twice: before
it waits for the power lock, and again once it holds the lock, since the
operation it queued behind may have ended meanwhile. Only a request that
finds none counts as a new power operation. A kept create success is
answered only while the sandbox's machine or container still exists, read
under the lock. If it is gone (a `docker rm`, a machine deleted at its
provider), the outcome is dropped and the create runs.

A start without an epoch, a restart and an ensure-running never read a kept
outcome: a use after a failed start starts the sandbox again, as ADR 0017
§12's auto-start does today. Reading does not remove the outcome, so a retry
whose answer is lost again reads it again. The outcome is dropped when the
power lock accepts another power operation for the sandbox (the list above),
when the pool agent exits, and in the case above. A new admission never matches an old outcome, so a kept
outcome needs no expiry. The pool agent keeps at most one record per
sandbox.

### 3. A start answers with its outcome, or with `operation-running` while it goes on

The answer to a start, admitted start, restart, ensure-running or create is
the outcome of the operation it accepted, joined or read. This narrows ADR
0017 §10's "the response to `start` says the instruction was accepted and
nothing more" for these calls. It matches what the pool agent and the server
already do, and the handler's comment changes to say so. §10's other rule
stands: state (`starting`, `running`, `stopped`) is published only on the
state channel, where 853 §5's `powerOperations` is reported too.

**When a call's budget runs out after its operation was accepted,** the
agent answers 503 with an error type of its own, `operation-running`. It
answers `call-budget-spent` only for a request that gave up before it was
accepted, on the lock or before it.

The provider maps `operation-running` to a new sentinel,
`sandbox.ErrPoolOperationRunning`, before it maps any other 503 to
`ErrPoolNotReachable` (`mapPoolClientError`, `agent_client.go:1424`), and
returns it at once, outside `expiredCallError`'s wait for the caller's
deadline, so the attempt does not read as its caller's own deadline
expiring. It doesn't wrap `ErrPoolNotReachable`, as 853 §3's
`ErrPoolOperationStalled` doesn't: the pool answered, so nothing that waits
for a pool to come back online runs. Only a start, an admitted start, a
restart and an ensure-running are answered it, and each site that handles
their `ErrPoolNotReachable` handles it as stated:

| Site | On `ErrPoolOperationRunning` |
| --- | --- |
| A wake (`startNotTaken`, `power_reconcile.go:302-310`) | keeps its wake, as on a start not answered. Its next attempt carries the same epoch and wake time, and joins or reads |
| An explicit start (`runtimeRefusal`, `service.go:1303`) | retried with the same epoch, inside the attach wait (below), and the retry joins or reads |
| An explicit restart (`runtimeRefusal`) | not sent again: a restart never joins, so a second one would queue and restart the box a second time. The person is told the restart goes on on the pool |
| The attach wait (`attach_wait.go:261`, `:271`), and the gate that decides whether an action's wait goes on (`sandboxCanBecomeReachable`, `attach_wait.go:422-438`) | the gate accepts it, so an explicit start's or an action's ensure-running (exec, attach, port traffic, `attach_wait.go:88-101`, and its 409 at `use.go:64`) wait goes on. An ensure-running carries no epoch, and its retry joins. The attempt is not its deadline expiring. The wait reports "starting on the pool", not "waiting for the pool to come online", and doesn't start the pool-host ceiling (`sandboxPoolHostWaitCeiling`), which is for a pool that does not answer. It still ends when its stall deadline does, 2 minutes after the sandbox's progress mark last moved. Whether `powerOperations`' last movement (853 §5) should also re-arm it is left open |

A create carries no budget, so it is never answered `operation-running`.
Its wait ends only with the reconcile's context, as on a server restart. The
next reconcile's create, with the same admission, joins the create or reads
its outcome. A stop, archive or removal is outside this ADR and never
answered it either.

**A stop behind an accepted operation.** A stop, archive or removal still
runs on its request and queues on the power lock (§1, 853 §6). When its
budget runs out while an accepted operation holds the lock, the agent
answers 503 with an error type of its own, `behind-operation`, naming the
operation's kind, in place of `call-budget-spent`. The provider maps it to a
sentinel, `sandbox.ErrPoolBehindOperation`, which wraps
`ErrPoolNotReachable`. The wrapping 853 §3 rejects for a stall is harmless
here: a stop and a suspend never reach the attach wait
(`service.go:1291-1292`), and every caller but one should keep reading it
as not answered, as it reads `call-budget-spent` today. A teardown stays not
answered and is retried (ADR 26-11-24-783), and a delete retries on any
error. The one caller is an explicit stop, which is one attempt
(`service.go:1291-1292`): `runtimeRefusal` checks for the narrower sentinel
first, and tells the person a start is still running on the pool and the
stop wasn't done, so they stop again once it ends. Nothing retries it. A
server from before this ADR reads it as any 503, "the pool's agent is not
answering", as today.

Compatibility, both ways:

- A server from before this ADR maps every 503 to `ErrPoolNotReachable`.
  `operation-running` isn't `call-budget-spent`, so its `expiredCallError`
  doesn't wait out the margin (`provider.go:1445-1447`). An explicit start
  or an action retries at once and joins, while it reports "waiting for the
  pool to come online" and starts the pool-host ceiling
  (`attach_wait.go:271-277`). A wake keeps itself. That is benign: the retry
  joins rather than reruns.
- A server with this ADR facing an agent from before it is never answered
  `operation-running`. The agent cuts the operation at the budget, and the
  server behaves as today.

A server restart drops an explicit start's HTTP caller with it. A person who
asks again sends a new explicit start, with a new epoch, which joins a start
in flight when §2 allows.

### 4. A detached operation is bounded by 853's windows, and is implemented with 853 or after it

The caller's deadline bounds how long the caller waits, never how long the
operation runs. This ADR is implemented with ADR 26-12-12-853 or after it,
never before. Each step of a detached operation is bounded by its window
(853 §2), and this ADR adds no ceiling of its own. Until #2476, a step keeps
today's bound as its fixed window, and a create and a Docker pull keep no
bound of their own, as today (`provider.go:704`), so a slow image pull or
placement is never cut at a length this ADR picks.

**A step that only its request bounds today** keeps that bound. Its fixed
window (853 §2) is the budget of the request that began the operation,
counted from that request's start, on the detached context: none for a
create, 30 minutes for a wake's start (`poolAgentStartDeadline`), and the
attempt's budget for an explicit start, a restart or an action's
ensure-running. A joiner's budget doesn't lengthen it. That is exactly
today's bound, so no step is cut sooner or later than today, and no
constant is added. These steps are:

- ADR 26-12-02-430 §2's wait for an abandoned call of the machine
  (`awaitAbandoned`, `machinedriver.go:106`), wherever an accepted
  operation meets one: a start's first step, a start's restart onto a moved
  placement (`machinepower.go:642`), and a create's remove-and-remake
  (`machine.go:405`, `:1398`).
- The driver stop or removal inside an accepted operation (`driveDown`,
  `machinedriver.go:64`): a restart's stop, a create's restart into moved
  pins, and the remove-and-remake. It runs on the detached context, so a
  server restart no longer cuts a restart's ordinary stop. If the driver
  ignores the context, the call is abandoned as 26-12-02-430 §1 says once
  the window ends.
- Docker's `startLocked` before its boot: `finishSuspend`, `powerTarget`,
  `retireContainerWithoutRuntimeConfig`, `placeAgent` and `ContainerStart`,
  so a wedged daemon call holds the lock no longer than today.
- Any other step of an accepted operation that has no bound but its
  request's, on either runtime. The implementation lists them.

Steps with a window of their own keep it: the apply and the imported tree's
copy (853 §2), the machine start's `machineStartTimeout`, the boot's wait
for the sandbox agent. #2476's windows replace these fixed ones as it gives
each step its own (owner, 2026-12-16: "go with recommended answers").

**An accepted operation that ends because its context ended** is stalled
(853 §1): its outcome is not known. It answers 503 `operation-stalled`,
never a 500, and its outcome is not kept (§2). Its context ends when one of
these ends: a window or ceiling of 853 §2, including the fixed windows
above, the drain's bound (§6), or the agent's own exit (§6). The server reads it as `ErrPoolOperationStalled`, site by site as 853
§3 says: a create's generation is left unsettled, its stall recorded, and
the create retried with backoff (853 §4); a wake spends its wake, and the
box's next use starts it. A server from before 853 reads it as the pool not
answering, and settles a stalled create `failed`, as 853 §3 also has it. The
boot's wait for the sandbox agent is outside all of these: `finishBoot`
already runs it detached (`power.go:877`), bounded by `agentReadyBound`,
and a sandbox agent that never answers within it is failed (853 §1).

### 5. The server's deadlines become waits, not cuts

ADR 26-12-05-248 §1's deadlines and §3's call budget stay, as 853 §6 keeps
them. They now bound one server call's wait for its answer, which keeps the
reconcile slot and the caller from waiting for ever, and an operation that
outlives them goes on for the next call to join. A wake's reconcile slot is
held for one attempt no longer than today, and freed between attempts. The
constants' comments, which say a machine pool stops the machine when the
request ends, change to say this.

### 6. A draining agent waits for its detached operations

Each accepted operation is counted in the runtime's background set, as a
boot is (`r.background.Begin()`), from its acceptance until its outcome.
Today `drain` (`pool-agent/server/server.go:251-272`) runs `AwaitBackground`
alongside the connection drain, and the wait returns at once when nothing is
counted. A request still queued on the lock then could be accepted
afterwards, and the exit would kill it partway, which `pool-agent/REVIEW.md`
forbids. So the drain waits for the background set again once the
connections have drained, and nothing accepted during the drain is missed.
Both waits are within `handover.DrainBound` (30 minutes). When it ends, the
drain cancels the detached context of every operation still running, which
is stalled (§4) and answered so if a caller still waits, and the agent
exits. A step's silence window can run to 853 §2's 2-hour ceiling, past
`DrainBound`, so a drain can cut an operation (§8).

**An exit outside a handover** (`ctx.Done` in `pool-agent/server/server.go`:
a 5-second shutdown, `stopFetches`, then exit) stops the detached operations
too, never leaving them for the exit to kill, as `pool-agent/REVIEW.md`
requires of work that outlives its request. Beside `stopFetches`, it cancels
every detached context and waits, within the same 5-second shutdown, for
each operation to end stalled (§4), answer a caller that still waits, and
write its stall record to the host (853 §5), which the next agent reads
back. An operation that hasn't ended by then is cut by the exit, as today,
and a create cut so is made again (§8).

### 7. A handover does not carry the operation record

The record of §2 is the pool agent process's memory. During a handover
(ADR 26-11-26-536) the old agent keeps running what it accepted, holding the
power lock file, and drains it (§6). The new agent's requests wait on that
file, as today. A request that reaches the new agent cannot join the old
agent's operation or read its kept outcome. It waits for the lock and runs
its own operation, which finds the sandbox as the old one left it: running,
for a start that succeeded. A failure there is run again (Deferred). Only
the active agent reports, so the old agent's operations are not in
`powerOperations` while it finishes them, and a stall it hits is reported
when an agent next starts and reads it back (853 §5, "Across a handover",
whose Deferred item is the same).

### 8. A create cut short by the pool agent's exit is still made again

A server restart no longer cuts a create short: the create goes on, and the
server's next create joins it or reads its outcome. A create is now cut short
only by the pool agent's exit (a crash, a kill, a host restart, a drain that
ran out), which runs no undo and keeps no answer. ADR 26-12-09-772's rule,
made again and not taken over, applies there unchanged, as it does to a
stalled create's retry where the stall left a `machine-create-begun` mark
(853 §4). What happens to a driver create abandoned while it still runs is
#2477's, as 853 §2 leaves it.

### 9. What the implementation must show

These tests are part of the decision:

- A start whose caller goes away during the apply runs to the end, and the
  box reads running (#2446's triage test).
- After a start's caller went away and its apply then failed, a second
  `StartSandbox` with the same epoch and wake time answers that failure and
  runs no second apply. One with a new epoch runs the start again.
- A start with a new epoch that joined a start, and whose own call ended
  with `operation-running`, reads the failure of the start it joined on its
  retry (§2's example).
- A create resent with the same admission while the first runs joins it,
  and one sent after it ended reads its full answer. One that differs only
  in a sentinel grant joins too. One with another spec fingerprint queues.
  A kept create success whose container was removed is not answered.
- A start sent while a create is in flight queues behind it.
- A call whose budget runs out after acceptance is answered 503
  `operation-running`, and one that runs out on the lock `call-budget-spent`.
  The provider maps the first to `ErrPoolOperationRunning`, which is not
  `ErrPoolNotReachable`, at once and without waiting out the caller's
  deadline. A wake answered it keeps its wake.
- An explicit restart answered `operation-running` is not sent again. A
  restart whose caller goes away during its stop runs the stop and the start
  to the end.
- An action's ensure-running answered `operation-running` is retried and
  reports "starting on the pool", without the pool-host ceiling.
- A create answered `ErrSnapshotPending` at the early question under the
  lock is answered "pending", keeps nothing, drops nothing and pulls no
  sources. Its retry after the snapshot is built runs the create.
- A create answered `ErrSnapshotPending` at the late question is answered
  "pending" and keeps nothing. A server restart during its moved-pins
  restart, before the late question, doesn't cut that restart.
- A request that gives up on the lock, reads a kept outcome, ends "pending"
  or is refused by a fence leaves no registration: a later retry of a start
  that is still running joins it rather than queuing.
- A stop whose budget runs out behind an accepted start is answered
  `behind-operation`. The provider maps it to `ErrPoolBehindOperation`,
  which `errors.Is` `ErrPoolNotReachable`, and an explicit stop tells the
  person a start is still running. A teardown reads it as not answered.
- A wake's start that meets an abandoned machine call waits for it up to
  the wake's 30 minutes. A create's restart stop has no bound but its
  steps'. An explicit start's has its attempt's budget.
- An agent exit outside a handover cancels a detached start, which ends
  stalled and writes its stall record before the agent exits.
- An accepted create whose context ends is answered 503
  `operation-stalled`, keeps nothing, and its reconcile records the stall
  and retries rather than settling `failed`. So does one cut when
  `DrainBound` ends.
- An explicit start that joined an ensure-running which then failed reads
  that failure on its retry with its own epoch.
- A housekeeping lock taker (a freeze settle) queued behind a start neither
  blocks a join nor drops a kept failure. A stop does both.
- A draining agent waits for a detached operation, including one accepted
  after its connection drain began.

## Alternatives rejected

- **An operation ID the pool agent returns, which the server sends back on
  retry.** The server would have to store the ID durably to survive its own
  restart, which is the case this is for, and a person's second `discobox
  start` has no ID to send. The power lock already lets only one operation
  per sandbox run, and the admission (§2) says which request a retry is.
- **Key on the start epoch.** The epoch is not unique per operation (two
  wakes can share one), and restart, ensure-running and create carry none.
  With the wake time it is one part of an admitted start's admission.
- **Answer every start at acceptance and read the outcome from the state
  channel,** as ADR 0017 §10 says. The channel would need an outcome per
  operation with its error, and a server that missed it would need it again
  in the complete sync. 853 §5's `powerOperations` reports an operation in
  flight or stalled, for display. The caller's answer stays on its call.
- **Answer an accepted call whose budget ran out as `call-budget-spent`,**
  as a call queued on the lock is. The server then starts the pool-host
  ceiling and tells the person the pool is offline, for a pool that answers.
- **`ErrPoolOperationRunning` wrapping `ErrPoolNotReachable`** (an earlier
  draft). Every site would handle it with no change, but the attach wait
  would say the pool is coming online and start the pool-host ceiling, for
  a pool that answered. 853 rejects the same wrapping for
  `ErrPoolOperationStalled`, and both give each site its own row.
- **Answer `operation-running` with a status other than 503,** such as 202.
  A server from before this ADR would read it as the call's success or a
  refusal: a wake spent, or a start reported failed, while the operation goes
  on.
- **Keep the request's context and only lengthen the server's deadlines.**
  A server restart cancels the context however long the deadline is.
- **Keep an outcome only for the admission that began the operation,** or
  let any later request read it. The first leaves a joiner's retry with
  nothing to read, which reruns the apply (§2's example). The second turns
  ADR 0017 §12's auto-start into a stale error.
- **Keep a start's success.** A crash or a guest power-off does not take the
  lock, so a kept success would answer a wake's retry while the box is
  stopped, and the wake would be spent.
- **Compare a create's whole request body.** A grant approved or rotated
  between attempts would keep a retry from joining, and it would run the
  create again on what the first left.
- **Let a start join a create, or a create join a create that builds
  something else.** A create may leave the sandbox stopped, and a create with
  a new spec would have the server record the new generation as converged on
  the old build.
- **Implement this before 853 with an interim ceiling of its own.** A
  30-minute ceiling would cut a create, which has no bound today, and settle
  it `failed`. Any length this ADR picked would be a second bound beside
  853's windows to keep in step.
- **Run 26-12-02-430 §2's waits, or a restart's stop, on the request's
  context.** A server restart would still cut a restart's ordinary stop and
  leave the box stopped, which is this ADR's bug. Run under the operation's
  whole ceiling instead, a start behind a hung stop would hold the lock with
  no caller, and every stop and update behind it would be cut at its 5-minute
  deadline, as in #2319. The first request's budget keeps today's length.
- **A fixed 5-minute bound for those waits** (an earlier draft). It would
  cut a wake's start, which today waits 30 minutes, and spend the wake (853
  §3), and it would give a create's stop, which today has no bound and on
  archil can take 10 minutes, a 5-minute one.
- **Accept a create at the late snapshot question**, or keep the steps
  before it on the request's context. A server restart would still cut the
  moved-pins restart and 772's remake, which is this ADR's bug on a create.
  Moving the late question ahead of every side effect would reorder both
  runtimes' create paths, and the late question needs what those steps
  settle.
- **Retry an explicit stop behind a start**, or answer it as today's "pool
  not answering". The first holds the person's request for as long as the
  start's windows allow, up to 2 hours. The second tells them the pool is
  down when it answered.
- **Persist the record and the kept outcome on disk,** so a handover or an
  agent restart carries them. An agent that exits has stopped the operation,
  so a persisted "in flight" would be false.
- **Let a stop cancel a start in flight.** A stop queues behind a start
  today, and §2 keeps that order. Cancelling a start partway leaves the half
  done state this ADR removes.

## Consequences

- A server restart no longer cuts off a start, restart, ensure-running or
  create on a pool. The box ends up running if the operation succeeds,
  whether or not the server came back in time. The pool agent's own exit
  still ends them (§§6, 8).
- A slow start is no longer cut on the pool at each 2-minute attempt of an
  explicit start: the attempts join it. The person's wait still ends 2
  minutes after the server last saw the progress mark move, and then says
  the box is still starting on the pool, not that the pool is offline.
- A retry of an admission the operation answered reads its known
  outcome. A new admission, or a use, runs the operation again, so a box
  whose start failed can be started again without anything being cleared.
- A stop sent while a start runs waits on the power lock for that start to
  end, for as long as its steps' windows allow (853 §2): until #2476, each
  step's bound today, and up to 2 hours for an apply that keeps writing
  output. Today the start is cut at the explicit start's 2-minute attempt,
  and the stop then runs. That is the price of not cutting a start partway,
  and "a stop cancels a start" stays rejected. What a stalled step does with
  the power lock is #2477's. On Docker the start holds the power lock
  through its boot's wait for the sandbox agent (`sandboxAgentReadyTimeout`,
  5 minutes), as today's start does while its request lives.
- An explicit stop is one attempt. Behind a start that outlasts its 5-minute
  budget it is answered `behind-operation` (§3): the person is told a start
  is still running and the stop wasn't done, and the box comes up running.
  They stop it again once the start ends. Where today the same stop
  succeeds after about 2 minutes, this is a regression, accepted (owner,
  2026-12-16). A reconciler's teardown behind it is not answered and
  retried (ADR 26-11-24-783), and a delete retries.
- Credential and egress updates never wait on the power lock
  (`redeliverRuntimeConfig` only tries it, ADR 26-12-10-861), so a long
  start doesn't hold them up. A harness change's reservation
  (`reserveHarnessChange`) does wait, and behind a long start its request is
  answered as waiting on the pool (`waitingOnPool`) and the reconcile
  retries it.
- The pool agent holds at most one operation record per sandbox, in memory,
  for as long as its process lives.
- The pool agent's API gains two error types, `operation-running` and
  `behind-operation`, and the server two sentinels,
  `ErrPoolOperationRunning` and `ErrPoolBehindOperation`. A detached
  operation's stall uses 853's `operation-stalled`. No request changes.

## Open, for implementation

- The exact fields of `PoolSandboxCreateRequest` in a create's admission,
  by §2's rule: what decides what is built is in it, and credentials and
  egress are not.
- Whether the last movement on 853 §5's `powerOperations` re-arms an
  explicit start's attach wait.

## Deferred

- **A freeze cut off** (a suspend, a sleep's power-down). It leaves the
  machine running or paused, and the next operation reads which. Revisit
  when one is seen leaving a machine half frozen.
- **Joining or reading across a handover**, and reporting the draining
  agent's operations, which 853 defers with it ("An operation's outcome
  across a handover"). Revisit when a failed start's outcome is seen run
  again after a handover, or when 853's deferral is taken up.
