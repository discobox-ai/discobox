# 26-12-12-853 — A power operation fails on silence, not elapsed time, and an unknown outcome is stalled, not failed

- **Status**: Proposed, to be accepted together with 26-12-12-825 (#2451).
  Would amend:
  [0034](0034-sandbox-state-and-runtime-state-are-separate-fields.md) §7,
  "a reported error is not recorded", for a power operation's step and
  message on the state report (§6);
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  §1, whose stop or removal is also abandoned when its step's window ends
  while the request lives (§4), and §2, where a later start, resume,
  create, stop or removal waits for an abandoned stop or removal while it
  holds the power lock: it answers stalled instead (§4). A freeze keeps
  430 §2's wait. 430 §1's rule that only a stop or a removal is abandoned
  stands.
- **Date**: 2026-12-12
- **Issue**: [#2444](https://github.com/discobox-ai/discobox/issues/2444)
- **Relates to**:
  26-12-12-825 (Proposed in #2451, not yet merged), which lets an operation
  outlive the server's wait, has a retry join it, and answers
  `operation-running` to a wait that ends first (§7).
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  and [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md),
  the server's bounds on its calls to a pool, which are not changed.
  [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md),
  a create cut short is made again, and
  [26-11-03-986](26-11-03-986-a-machine-pool-snapshots-a-plan-by-committing-a-vm-it-provisioned-and-shut-down.md)
  §6, a snapshot blamed for an agent that never comes up, neither changed.
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3 and 4, repair on use, which is not changed.
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md),
  which is not changed.
  [26-11-07-306](26-11-07-306-initial-pool-bootstrap-waits-on-work-evidence.md)
  §2, a pool's bootstrap judged by a silence budget renewed by work
  evidence, with a fixed deadline for an operation that cannot report
  movement, whose shape this takes. PR #2420, the bounds on a start's
  placement, whose per-step bounds and apply heartbeat this keeps (§3).

## Context

A power operation is a create, start, restart or ensure-running of one box,
or a stop of it, including the stop inside an archive, a removal or a
restart. Each runs in the pool agent under the box's power lock. Today each
is judged by fixed bounds, and when one runs out the outcome is an error like
any other. Checked at `8cde15bf1`:

- **Server to pool agent.** `server/providers/poolruntime/provider.go:89`
  (`defaultPoolAgentCallDeadline`, 5 minutes) and `:98`
  (`defaultPoolAgentStartDeadline`, 30 minutes for a start, restart and
  ensure-running), from ADR 26-12-05-248 §1. The create's call has no bound.
  A call's budget reaches the agent in `X-Discobox-Call-Budget-Ms` (248 §3),
  and the agent ends the request, and with it the operation, when it runs
  out. An explicit start and an action's ensure-running also carry the
  attach wait's own deadline, 2 minutes since its progress mark last moved
  (`server/internal/resources/sandboxes/attach_wait.go:42`), which is then
  the budget sent.
- **Inside the pool agent.**
  - `machineStartTimeout`, 10 minutes (`pool-agent/sandboxruntime/machinepower.go:29`),
    is handed to the driver as `engine.StartOptions.Timeout`
    (`machine.go:1416`, `machinepower.go:736`). `engine.Start` and
    `engine.Stop` are single calls the agent cannot see into. The resume
    runs `engine.Start` detached (`machinepower.go:733-736`), because the
    engine kills a resumed guest when its context ends, which loses the
    paused memory.
  - `machineStopTimeout`, 1 minute, is how long a stop waits in order
    before it forces the machine off.
  - `sandboxAgentReadyTimeout`, 5 minutes (`power.go:787`). Its expiry,
    `errAgentNeverUp`, on a first start from a snapshot blames the snapshot
    and remakes the machine fresh (`machinepower.go:672-678`, ADR
    26-11-03-986 §6). `stopAgentTimeout`, 3 minutes (`machine.go:1867`).
  - Archil's own wait for a machine to stop, 10 minutes, is inside
    disco-vm (ADR 26-12-09-772 §4). Its "did not stop within 10m0s and may
    still be running" is a plain string. Archil's state read folds a
    machine that is not found, and every status but running and paused,
    into stopped (vm `pkg/machine/archil/archil.go:801-816`), so a machine
    still being made or booted reads stopped.
  - `startWait`, `systemdTimeout` (`pool-agent/poolunits/poolunits.go:303`,
    `:343`) and `poolStartTimeout` (`server/providers/discovm/poolmachine.go:39`)
    bound a pool's own bring-up, not a box's power operation.
- **The power lock.** A holder that keeps it past `powerHoldWarnAfter`, 5
  minutes (`pool-agent/sandboxruntime/powerlock.go:125`), is logged every 5
  minutes and cut by nothing. ADR 26-12-02-430 lets a stop or removal whose
  driver hangs be abandoned when its request ends, and has a later holder
  wait for the abandoned call while it holds the lock.

Two kinds of harm follow, both seen this week:

- **A slow step, or one whose outcome is unknown, is settled as a permanent
  failure.** In #2441 an archil create restarted a box into moved bundles.
  Its stop was not confirmed within archil's 10 minutes, and the server
  settled the box `failed` (`server/internal/resources/sandboxes/reconciler.go:343-346`,
  generation observed). The pool agent finished the placement itself 25
  seconds later and the box ran, but it stayed `failed` for hours: nothing
  compares a later report with a settled verdict. In #2443 a single refused
  systemd bus straight after a start set `GuestRepairNeeded`
  (`machine.go:1820`), and every later start refused the box until a manual
  repair.
- **A real hang is noticed only when a large bound runs out, or never.** In
  #2319 a start held the power lock for 15 minutes and more with nothing
  moving. Updates to the box failed behind it.

Where `failed` is written matters for the answer. `State` is the
reconciler's (ADR 0034 §1). It settles `failed` when a create fails, and when
the teardown of a repair or an archive is answered with an error
(`reconciler.go:307-317`, `archive.go`). A teardown the pool did not answer
is not settled: `teardownNotAnswered` leaves the generation unobserved and
records why in `TeardownError`. A delete never settles `failed`: it records
`DeleteError` and retries on any error (`reconciler.go:491-505`). A start, a
wake, an ensure-running or a stop outside those writes no lifecycle state
(ADR 0017 §9). Its error goes back to its caller.

## Decision

### 1. A power operation ends in one of three outcomes

- **Succeeded.**
- **Failed.** A definite "no". The pool agent answers it only for:
  - a guest or driver command that ran to its end and exited with a status
    whose meaning is known: an apply's own error, not a kill;
  - a container that exited before it was ready;
  - a sandbox agent that never answered within its window (§3), as
    `errAgentNeverUp` is today, once 986 §6's fresh remake has been tried
    where it applies;
  - a terminal status the provider reports as such: failed, terminated,
    deleted. A machine driver reports none today (Open), so until it does,
    a machine's state read never answers failed;
  - the refusals that answer what the box is, not how it is doing:
    `ErrNoContainer`, `ErrArchived`, an image that is not available, a
    harness fence, a recorded `GuestRepairNeeded`.
- **Stalled.** The outcome is not known. The pool agent answers it for:
  - a step whose window ran out (§2), or the operation's ceiling, other
    than the sandbox agent's wait above;
  - a call to the provider's API that timed out or failed in transport,
    such as #2319's `archil: GET /api/sandboxes … context deadline exceeded`;
  - a driver call whose outcome is not known: its context or its bound
    ended, or a stop whose machine then reads anything other than stopped.
    The agent reads the state and doesn't match disco-vm's "may still be
    running" string. Any other driver error is failed: a refusal such as
    `machine.ErrUnsupported`, a provider's 4xx, a bad snapshot. On archil a
    start cut at its bound reads stopped while it boots, so it is stalled by
    this rule, not failed by its state;
  - a guest that stopped answering;
  - an abandoned call of the machine still in flight (§4);
  - `machine.ErrExists`, which ADR 26-12-09-772 §2 answers by removing the
    machine for the next create to make;
  - an operation its request's end actually cut (§6): a stop or removal
    abandoned under 430 §1, and, until ADR 825 is implemented, any other
    operation but the resume, which already runs on past its request. Its
    caller has gone and reads no answer. Under 825 an operation that
    outlives its caller's wait is not cut, and has no outcome until it
    ends.

Where an error matches both lists, stalled wins, unless it is a known exit,
the agent's wait or a refusal.

The pool agent classifies the error where it is made, as the archive's
"not answered" is classified at the call (ADR 26-11-24-783 §2). It answers a
stalled outcome with HTTP 503 and an error type of its own,
`operation-stalled`, on the power routes and on the create served over the
`discobox-create` stream. An error that nothing classifies stays failed, as
today. The stalled list is the reviewable part, and a new error shape joins
it on purpose.

A pool-side verdict that needs a person, `GuestRepairNeeded` above all, is
recorded only from a failed outcome, never from a stalled one. Which apply
exits mean the init is lost is #2443's decision.

### 2. The deadline lives in the pool agent, and moves only on a signal that can move

Each step of a power operation has a window. A step with a signal that moves
while it works has a **silence window**, which every movement renews. A step
with no such signal has a **fixed window**, which nothing renews. The whole
operation has a **ceiling**.

| Bound | Default | Applies to |
| --- | --- | --- |
| Silence window | 5 minutes | A step with a signal in §3. |
| Fixed window | the bound §3 gives the step, which is today's where the step has one | Every other step. |
| Operation ceiling | 2 hours | The whole operation, however its signals move. It catches a signal that keeps moving without real progress, such as a heartbeat a box can echo. |

Each window, and the ceiling, can be overridden per pool, since how slow is
normal depends on the provider. The pool agent alone sees the signals, the
guest's and the bytes it copies, so it alone keeps these deadlines.

A driver call the agent can't see into (`engine.Start`, the driver's create,
`engine.Stop`, the machine's removal) is a fixed-window step. The agent doesn't poll the machine's
state to renew it. On archil the state read can't move before the machine
runs, since a machine still being made or booted reads stopped, and it costs
a provider call per read. A driver that reports a finer status (Open) can
make such a step a silence-window step later. A start's or create's driver
call is given its window as its own bound (`engine.StartOptions.Timeout`,
and the same for the create), as `machineStartTimeout` is today.

**A teardown's step under a call budget ends inside it.** Where the request
of a stop, an archive, a removal or a delete carries a budget (248 §3), the
operations whose request's end still ends them under 825, a step's window
ends no later than that budget, less 248
§3's margin, less 30 seconds for §4's own steps. So a teardown's stop, whose
5-minute window starts after the ordered stop and the archive's earlier
steps, is answered `operation-stalled` before the budget makes the answer
`call-budget-spent`. Without this a teardown's stall would never be
recorded, and the 2-hour settle (§6) would never start. A start, restart,
ensure-running or create is not clamped: its steps keep their windows, and
the sandbox agent's wait keeps running detached past the request, as today.

What moves a silence window is work evidence, as ADR 26-11-07-306 §2 defines
it: a value that changed, counted once. A repeated value is not movement: a
log line, a held phase, a retry, or a health probe that answers the same way.
The apply's heartbeat is the exception (§3).

Suspend, and the freeze inside a power-down, keep `machineFreezeTimeout` as
today, and are not under this ADR (Deferred).

### 3. Each step's signal or fixed window

The machine runtime (`MachineSandboxRuntime`) runs boxes on the archil, boxd
and hcs drivers. The Docker runtime (`DockerSandboxRuntime`) runs them on the
docker, libkrun, vz and wslc pools, whose boxes are containers in the pool.

| Step | Machine runtime | Docker runtime |
| --- | --- | --- |
| Make the machine or container | fixed, 10 minutes (`machineStartTimeout`) | silence: image pull bytes and layers (`pullprogress.go`); fixed, 5 minutes, for the container's create |
| Boot | fixed, 10 minutes (`machineStartTimeout`) | fixed, 5 minutes |
| Resume a paused machine | fixed, 10 minutes, detached as today | fixed, 5 minutes |
| Each quick guest step of placement: reach the guest, check for systemd, copy the bootstrap, the agent layer and the units, ask whether the agent wires in place | fixed, 5 minutes each (#2420's `placeStepTimeout`) | not a step |
| Stop the placed agent | fixed, 3 minutes (`stopAgentTimeout`) | not a step |
| Copy the imported tree | silence: bytes the guest takes (`Place`'s progress writer, #2420) | not a step |
| The import's flush | fixed, 25 minutes (#2420) | not a step |
| Apply | silence: the apply's heartbeat (#2420); fixed, 25 minutes, for an agent without one | not a step: the Docker runtime runs no apply |
| Wait for the sandbox agent | fixed, 5 minutes (`sandboxAgentReadyTimeout`), its expiry `errAgentNeverUp` as today | the same |
| Stop | fixed, 5 minutes, after `machineStopTimeout`'s 1 minute in order before it forces | fixed, 5 minutes |
| Remove the machine or container, including the removal a create makes where 772's mark stands | fixed, 5 minutes, then abandoned (430 §1) | fixed, 5 minutes |

The apply's heartbeat counts as movement each time it arrives, as #2420
counts it: it shows the apply process is alive and working. A box can echo
it, and the ceiling is there for that.

The sandbox agent's wait keeps today's 5 minutes and its expiry. Systemd's
state and job count are not its signal: any unit with `Restart=`, the agent's
own included, keeps them moving, so a crash-looping agent would hold the lock
to the ceiling. Its expiry keeps ADR 26-11-03-986 §6's blame of the snapshot,
and is failed after that (§1).

In the machine runtime this ADR changes few windows' lengths: each is the
bound the step has today. In the Docker runtime the fixed windows are new.
Its create, start, resume, stop and removal are bounded today only by their
request, since the Docker client honours its context; 5 minutes is far over
what each takes. For every step, the ADR changes what an expiry means
(stalled, §1), adds the ceiling to the steps that renew, lets a pool override
any of them, and lets go of the lock (§4).

### 4. A stalled step lets go of the power lock

When a step's window runs out, the pool agent ends the step, then the
operation:

1. It cancels the step's context, which ends a Docker call and a guest
   command. Ending a guest command ends its process in the guest. Where the
   driver's exec doesn't, the agent sends a kill by a second exec, bounded
   by `machineStateReadTimeout`. If that fails, the guest isn't answering,
   and the next step stops the machine.
2. It waits for a start's, resume's or create's driver call to return. Such
   a call is never abandoned: an abandoned start or create could land a
   running machine under a later stop that read the machine stopped, and
   on archil "stopped" includes a machine still being made. The resume's
   detached call keeps its own window.
3. It does what a failed start does today (`machinepower.go:571-594`): it
   stops a machine that reads running, through 430 §1's seam. A start that
   stalled while placing doesn't leave its machine running for the next
   start to place onto, which is where #2319 hung. A boot cut at its window
   on archil can't be stopped this way: archil goes on booting it after the
   wait ends, and it reads stopped meanwhile. That hazard is today's, under
   today's 10 minutes, and stays (Consequences, Open).
4. It reads the machine's state once (`machineStateReadTimeout`), publishes
   what it read, records the stall (§6), answers stalled, and lets go of the
   lock.

A stop's or removal's driver call that ignores its context is abandoned
through 430 §1's seam, when its step's window ends as well as when its
request does. That widens 430 §1's trigger, not its scope.

How long the lock is held: for a driver that honours its context, the
step's window plus the stop and the state read. A driver call of a start,
resume or create that ignores both its context and its bound holds the lock
for as long as it hangs, as today. That is a disco-vm bug, as ADR
26-12-02-430's were.

**A holder that finds an abandoned stop or removal of its machine in flight
answers stalled at once, from the abandoned call's record, without driving
the machine, reading its state or waiting.** The one exception is 430 §2's
first case: a stop, or the stop of an archive, finishes its own steps if the
machine reads stopped. That stays safe because only a stop or a removal is
ever abandoned, and either one ends with the machine off or gone. The stall
is recorded and published once per abandoned call, not once per holder. This
replaces 430 §2's waits for the abandoned call while the lock is held, for a
start, resume, create, stop and removal, and keeps its rule that a machine is
never driven while an earlier call of it may still land. A freeze (a suspend,
or the freeze inside a power-down) keeps 430 §2's wait, bounded by its
request, as it is not under this ADR (§2).

### 5. The server reads a stall as its own sentinel

The provider maps `operation-stalled` to a new sentinel,
`sandbox.ErrPoolOperationStalled`, before it maps any other 503 to
`ErrPoolNotReachable` (`server/providers/poolruntime/agent_client.go:1425`).
It doesn't wrap `ErrPoolNotReachable`: the pool answered, and the
pool-host ceiling must not start. Each site that handles
`ErrPoolNotReachable` handles it as stated:

| Site | On `ErrPoolOperationStalled` |
| --- | --- |
| A create (`reconciler.go:341-346`) | §6: unsettled, recorded, retried with backoff |
| A teardown (`teardownNotAnswered`, `archive.go:165`) | not answered, as for a pool that didn't answer, and recorded (§6) |
| A wake (`power_reconcile.go:308`) | keeps its wake, with backoff |
| Start on use (`use.go:64`) and an explicit start or restart (`service.go:1170`, `:1322`) | "try again shortly", with the stall's message |
| The attach wait (`attach_wait.go:261`, `:271`), and the gate that decides whether an action's wait goes on (`sandboxCanBecomeReachable`, `attach_wait.go:422-438`) | the gate accepts it, as it accepts `ErrPoolNotReachable`, so an action's wait goes on. The wait reports the stall's message, not "waiting for the pool to come online", and asks again no sooner than every 10 seconds. The pool's answer isn't progress, so the wait's own stall budget runs |

A server from before this ADR maps `operation-stalled` to
`ErrPoolNotReachable`. It then treats a stalled teardown as not answered,
which is right. It settles a stalled create `failed`, as it settles any
answered create error today. A server replaces its pools' agents with its
own version, so this lasts as long as a pool runs a newer agent than its
server.

### 6. Where a stall is recorded

**On the row, by the reconciler.** Three new columns:

- `stall_generation`, the generation it was recorded for;
- `stalled_since`, the first stalled answer in that generation, which no
  later stall moves;
- `stall_error`, the latest stalled answer's message.

They are added and backfilled empty, with no renames, so two servers on one
database can be upgraded one at a time. The write is guarded like
`RecordSandboxPoolWait`'s: keyed on the generation, not on whether it has
been observed. So a rebuild of a lost machine on an observed generation
(`reconciler.go:284-286`) records it too. The three are cleared whenever the
reconciler converges or settles the generation, and when a create lands. A
repair's teardown and its create run on one generation
(`reconciler.go:306-320`) and share one clock: a retry runs the teardown
again, so its landing doesn't clear the clock.

`RuntimeMessage` serves `stall_error` only when the row itself says the
stall is current: `stall_generation` is the sandbox's generation,
`ErrorMessage` is empty, and the generation is unconverged or, for an
observed generation's rebuild, the box doesn't run. It comes after a teardown
error. It doesn't rely on every writer clearing the columns: a server from
before this ADR settles and converges rows without touching them, and two
servers share one database through a rolling upgrade. So a settled failure is
never hidden behind an older stall, and a box another server converged
doesn't show one while it runs. `DisplayState`
doesn't read them, so a first create reads `starting`, and an archive asked
for meanwhile reads `archiving`. The columns join `sandboxEventColumns` and
`sandboxOmittedColumns` (`server/internal/store/sandbox_events.go:164-168`,
`sandboxes.go:571`), and their writers note the sandbox, so a stall's message
appearing or clearing makes a `sandbox.updated` event.

**A stalled create** leaves its generation unobserved, or for an observed
generation's rebuild, unsettled. It records the stall, keeps `State` and
`ErrorMessage` as they were, and returns the error, so the engine retries with
backoff. The retry runs a fresh create. Where the stall left a
`machine-create-begun` mark, the retry removes and remakes the machine (ADR
26-12-09-772), which is safe since no call of the old create is left running
(§4). The first create that succeeds converges the generation.

**A stalled teardown** (the stop of a repair or an archive) is read as not
answered and records the stall the same way. The box stays `repairing` or
`archiving`, and the engine retries. A delete retries on any error, as today,
and records the stall's message as its `DeleteError`.

**The 2-hour settle.** A create or teardown whose generation still stalls 2
hours after `stalled_since`, the pool's operation ceiling (§2), is settled as an answered error would be: a
create or repair `failed`, an archive `failed`, with the last stall's
message. That is the box that never came to life, and the teardown that never
took. "Came up" means the generation's create succeeded. A runtime report
doesn't count: a rebuild's old machine can run throughout, and a machine
reads `running` before its placement is done. The pool-wait clock
(`createPoolWaitCap`, 30 minutes, for a pool that is coming back) and this
clock are separate. Neither resets the other, and whichever runs out first
settles the generation.

**On the runtime axis, by the pool.** A power operation in flight or stalled,
create included, is reported on the state report as `powerOperation`: its
kind, its step, when it began, when its signals last moved, its outcome
(`running` or `stalled`) and its message. An operation its request's end
cut (§1) is reported `stalled`, with a message naming the step it was cut
at. Under 825, one that outlives its caller's wait stays `running` until it
ends. It is stored in a new column, `power_operation`.
`Store.ApplySandboxStateReports` is its only writer, as it is
`runtime_state`'s (0034 §2).

- **Sending.** The agent sends a change of step or outcome at once, and the
  time of the last movement at most every 30 seconds.
- **Clearing.** An operation's end clears its in-flight record in the next
  report, delta or complete: a succeeded or failed operation leaves none. A
  stall stays until the next power operation on the box begins, or until the
  pool reports the box in the state the stalled operation was for (running
  for a start, stopped for a stop). The second means the stall resolved
  itself; a box that came up after a stalled start doesn't carry the
  warning while it runs. A complete sync that carries no `powerOperation`,
  which is what follows an agent restart or handover, clears an in-flight
  one and keeps a stall.
- **Reading.** `RuntimeMessage` serves a stall's message after every other
  message, so the box shows it with its display state unchanged. It isn't
  served, nor carried in an event, once the box is archived or deleted, as
  no other observation is past that point (`store/REVIEW.md`).
- **Events.** A change of step or outcome is projected into the sandbox event
  stream. The last-movement time is not, and is left out of the comparison
  that decides whether a report makes an event.
- **The box's words.** A step's detail that comes from the box, such as the
  apply's heartbeat naming its step, is bounded to 256 bytes and escaped, and
  shown as the box's word, as ADR 26-11-24-336 §6 has it for `progress`.
- **Compatibility.** `PoolSandboxState` admits no unknown field
  (`api/openapi/server.yaml:8132-8133`), so a server from before this ADR
  refuses a report that carries one. The server accepts `powerOperation` one
  release before pool agents send it. The two land as separate changes, the
  agent's in the release after the server's.

This amends 0034 §7, which removed `PoolSandboxState.error` and decided that
a reported error is not recorded. That error claimed to say why a sandbox
failed, which a pool agent could not know. `powerOperation`'s message says
only why the pool stopped waiting on a step, which only the pool agent
knows. It doesn't write `ErrorMessage`, `State` or `ErrorReason`, and it
settles nothing.

None of these records changes `runtime_state`. The pool keeps watching the
box as it does now. Its complete sync, and the state read after a stall
(§4), report what the machine is, so a box that came up after its start
stalled reads `running`, and one that went down cleanly reads `stopped`.

### 7. The server's bounds stay; ADR 26-12-12-825 lets the operation outlive them

The server's bounds on its calls to a pool agent (26-12-05-248 §1: 5 minutes,
30 minutes for a call that can start, none for the create), the attach
wait's deadline, and the budget sent (248 §3) are not changed. Under ADR
26-12-12-825 they bound how long a call waits, not how long a start,
restart, ensure-running or create runs. A call whose wait ends while the
operation runs is answered `operation-running` (825 §3), and its retry joins
the operation. That operation is bounded by this ADR's windows and ceiling.
A call queued on the power lock ends with its request, as today, so nothing
it would have done runs later and lands out of order.

A stop is outside 825. Its call keeps the 5-minute budget, and the request's
end still ends it. Its step's window ends inside that budget (§2), so a
stalled stop is answered as a stall, not as `call-budget-spent`.

Until 825 is implemented, the request's end ends every operation but the
resume. An explicit start and an action's ensure-running are then cut at the
attach wait's deadline, a wake's start and a restart at 30 minutes. From the
release whose agents send `powerOperation` (§6), such a cut is reported there
as stalled, and the row records nothing else. Before that release a cut is
recorded nowhere, as today. The create carries no budget, so its bound is this ADR's windows and
ceiling.

### 8. Repair on use still keys on `failed`

ADR 26-10-12-711 §§3 and 4 are unchanged. A stalled create leaves its
generation unobserved, which that ADR's third case already answers: "a
rebuild is already in flight. Wait." An action on such a box waits under the
attach wait's stall budget and repairs nothing. A stalled power operation
outside a create records no failure, so it triggers no repair either. Only a
box settled `failed` is repaired on use: a failed outcome (§1), or the
2-hour settle (§6).

## Alternatives rejected

- **The deadline in the server.** The server would need every signal of §3
  forwarded as it moves, a report channel per step, to decide what the pool
  agent can decide with what it holds. The server can't cancel a driver call
  either, so the agent would have to act on it anyway.
- **A stream of frames to the server**, with the call's budget stretched to
  the operation ceiling (the first draft). On a transport that drops the
  cancel (the archil edge, #2085), a call the server gave up on kept a
  2-hour budget and could land after a later stop. The server couldn't
  tell whether an agent streams. The create runs over its own revisioned
  stream. ADR 825's join covers an operation that outlives the server's
  wait without any of that.
- **Abandon a start, resume or create's driver call, and adopt a machine an
  abandoned create returns late** (the second draft). It needed a durable
  kept answer, rules for each kind of holder, a match against the create's
  spec, and keeping the create's snapshot hold. It also made 430 §2's "a
  stop that reads stopped finishes" unsafe, since on archil an abandoned
  create or start reads stopped and later lands a running machine.
- **Renew a driver call's window by polling the machine's state** (the third
  draft). On archil the state can't move before the machine runs, so a
  5-minute silence window cut every create or boot slower than 5 minutes,
  half of today's 10, and a cancelled archil create is undone and starts
  over on every retry. Each poll is also a provider call, against the API
  that timed out in #2319.
- **Systemd's state and job count as the sandbox agent's signal** (the third
  draft). Any restarting unit moves them, so a crash-looping agent held the
  lock, and the box's credential updates behind it, to the 2-hour ceiling,
  and 986 §6's blame of a bad snapshot never fired.
- **One 15-minute window for every step without a signal.** #2420's quick
  guest steps are bounded at 5 minutes because a guest that doesn't answer
  one of them is #2319's hang. 15 minutes would hold the lock three times as
  long.
- **Raise the fixed bounds.** Archil already needs more than 10 minutes for
  some stops (#2441), and #2319 held the lock for 15 minutes with nothing
  moving. A bound long enough for the first lets the second hang as long.
  The per-pool override is where a slow provider gets more.
- **`stalled` as a value of `State`, or in `ErrorMessage` with a reason.**
  `State` is existence, and a stall says nothing about existence.
  26-11-07-519 rejected a `running_with_error` state for the reason that
  holds here. In `ErrorMessage`, every reader of it (display and archive
  precedence, repair) would have to learn an exception.
- **Reuse `TeardownError` for a stalled create** (the second draft). It
  writes nothing for an observed generation, and renaming its column breaks
  the older server in a rolling upgrade.
- **`ErrPoolOperationStalled` wrapping `ErrPoolNotReachable`.** Every site
  would handle it with no change, but the attach wait would say the pool is
  coming online and start the pool-host ceiling, for a pool that answered.
- **Let a report of `running` or `stopped` clear a settled failure**
  (#2441's option a). 26-11-07-519 rejected a second writer of the
  reconciler's verdict. Not settling an unknown outcome in the first place
  (#2441's option b) removes the need.
- **Retry a stalled teardown for ever**, as an unreachable pool's is. Today
  an archil stop that fails settles a repair or archive `failed`. Without
  the 2-hour settle, the same box would read `archiving` for ever.
- **Classify every unclassified error as stalled.** A new error shape would
  be retried for 2 hours before anyone saw it fail. Classifying at the
  source keeps today's behaviour for errors nobody has looked at.
- **Count the guest's CPU and disk counters as movement.** The issue names
  them as a last resort. The apply's heartbeat already shows the apply is
  alive, and #2420 judges by it. Deferred until a step is seen stalling
  while its guest works.

## Consequences

- A step with a signal that keeps moving isn't cut by the pool agent. With
  825, a slow start or create runs past the server's wait and the retry
  joins it.
- A step without one is cut when today's bound for it runs out, but its cut
  is a stall, not a failure, and the box is retried, not settled. A pool
  whose provider is slower than those bounds raises them per pool.
- A stalled step lets go of the power lock after its window, plus a stop and
  a state read. #2319's placement would have stalled at 5 minutes, on its
  first quick guest step that didn't answer, and the box's updates would have
  gone through after it.
- A box whose create stalled and then came up converges on the next retry
  without a repair. That is #2441's case. The two boxes of #2441 already
  settled `failed` have no stall recorded and are not reclassified here.
- A box that never comes up settles `failed` at the earliest 2 hours after
  its first stall, which can be up to 2 hours after its create began. Until
  then it reads `starting`, with the stall's message. The same holds for an
  archive or repair whose stop keeps stalling.
- A create's reconcile slot is held for as long as its create keeps moving,
  up to 2 hours per attempt, since the create has no server bound. With
  825 a retry joins it rather than running it again. One slow pool can fill
  the `sandbox` slots for that long (248's Deferred per-pool cap).
- An operation whose apply keeps heartbeating holds the box's power lock for
  up to 2 hours. Credential and policy updates that still take the lock wait
  behind it for that long, and a box that echoes the heartbeat can cause
  that.
- A box behind an abandoned stop that hangs answers every use and wake
  stalled, from memory, until the stop returns or the agent restarts, as
  under 430 it waited.
- On archil a boot cut at its 10 minutes can still come up after a later
  stop or archive read the machine stopped, as it can today. Closing that
  needs disco-vm to report a pending machine (Open).
- A create on archil that stalls while it makes the machine is retried, with
  the engine's backoff, and each retry removes and makes the machine again
  (772), for up to 2 hours. Today it settles `failed` after one attempt. A
  pool whose provider is down for longer than its creates can wait lowers
  the ceiling, and with it the settle, through §2's override.

## Open, for implementation

- The name and place of the per-pool override of §2's windows and ceiling.
- The step list, which follows `placeStep` if PR #2420 lands first.
- Whether each driver's exec ends the command's process in the guest when
  its context ends (§4).
- Three discobox-ai/vm changes: a finer provider status than `engine.State`,
  with a terminal status and a pending one (§§1, 2 and 4); archil's stop wait taking its bound
  from the caller, wanted since ADR 26-12-09-772 §4; and confirming that
  archil's, boxd's and hcs's create and start honour their context and
  bound (§4).
- Whether a draining agent waits for an abandoned stop or removal. Today it
  doesn't, which is unchanged here.

## Deferred

- **Suspend and the freeze in a power-down.** They keep
  `machineFreezeTimeout`. ADR 825 leaves them out too. Revisit when one is
  seen hanging past it.
- **An operation's outcome across a handover.** 825 §7 defers it.
- **A diagnostic snapshot on a stall** (#2445). `powerOperation` (§6) is
  what it attaches to.
- **The guest's CPU and disk counters as movement.** See Alternatives.
- **Silence windows for driver calls.** Revisit once disco-vm reports a
  status that moves while a machine is made, booted or stopped.
- **Shorter windows for a Docker pool**, whose steps take seconds. Revisit
  once the stalls are measured, using §2's override.
