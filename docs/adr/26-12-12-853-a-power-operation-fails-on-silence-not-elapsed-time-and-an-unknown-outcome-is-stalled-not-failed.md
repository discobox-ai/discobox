# 26-12-12-853 — A power operation fails on silence, not elapsed time, and an unknown outcome is stalled, not failed

- **Status**: Proposed, to be accepted together with 26-12-12-825 (#2451).
  Would amend:
  [0034](0034-sandbox-state-and-runtime-state-are-separate-fields.md) §7,
  "a reported error is not recorded", for a power operation's step and
  message on the state report (§6); and
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  §2, where a later holder waits for an abandoned stop or removal while it
  holds the power lock: it answers stalled instead (§4). 430 §1, which
  abandons only a stop or a removal, stands.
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
  a create cut short is made again, which is not changed.
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3 and 4, repair on use, which is not changed.
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md),
  which is not changed.
  [26-11-07-306](26-11-07-306-initial-pool-bootstrap-waits-on-work-evidence.md)
  §2, a pool's bootstrap judged by a silence budget renewed by work
  evidence, with a fixed deadline for an operation that cannot report
  movement, whose shape this takes. PR #2420, the bounds on a start's
  placement, whose apply heartbeat and fixed 25-minute steps this keeps (§3).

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
    `engine.Stop` are single calls the agent cannot see into.
  - `machineStopTimeout`, 1 minute, is how long a stop waits in order
    before it forces the machine off.
  - `sandboxAgentReadyTimeout`, 5 minutes (`power.go:787`), and
    `stopAgentTimeout`, 3 minutes (`machine.go:1867`).
  - Archil's own wait for a machine to stop, 10 minutes, is inside
    disco-vm (ADR 26-12-09-772 §4). Its "did not stop within 10m0s and may
    still be running" is a plain string. Archil's state read folds a
    machine that is not found, and every status but running and paused,
    into stopped (vm `pkg/machine/archil/archil.go:801-816`).
  - `startWait`, `systemdTimeout` (`pool-agent/poolunits/poolunits.go:303`,
    `:343`) and `poolStartTimeout` (`server/providers/discovm/poolmachine.go:39`)
    bound a pool's own bring-up, not a box's power operation.
- **The power lock.** A holder that keeps it past `powerHoldWarnAfter`, 5
  minutes (`pool-agent/sandboxruntime/powerlock.go:125`), is logged every 5
  minutes and cut by nothing. ADR 26-12-02-430 lets a stop or removal whose
  driver hangs be abandoned, and has a later holder wait for the abandoned
  call while it holds the lock.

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
  - a terminal status the provider reports as such: failed, terminated,
    deleted. A machine driver reports none today (Open), so until it does,
    a machine's state read never answers failed;
  - the refusals that answer what the box is, not how it is doing:
    `ErrNoContainer`, `ErrArchived`, an image that is not available, a
    harness fence, a recorded `GuestRepairNeeded`.
- **Stalled.** The outcome is not known. The pool agent answers it for:
  - a step whose deadline ran out (§2), or the operation's ceiling;
  - a call to the provider's API that timed out or failed in transport,
    such as #2319's `archil: GET /api/sandboxes … context deadline exceeded`;
  - a driver call that failed, followed by a state read that is not the
    step's goal. On archil, stopped is not a definite answer, so a start
    whose call failed and which then reads stopped is stalled, not failed.
    The agent reads the state and doesn't match disco-vm's "may still be
    running" string;
  - a guest that stopped answering;
  - an abandoned call of the machine still in flight (§4);
  - `machine.ErrExists`, which ADR 26-12-09-772 §2 answers by removing the
    machine for the next create to make.

Where an error matches both lists, stalled wins, unless it is a known exit
or a refusal.

The pool agent classifies the error where it is made, as the archive's
"not answered" is classified at the call (ADR 26-11-24-783 §2). It answers a
stalled outcome with HTTP 503 and an error type of its own,
`operation-stalled`, on the power routes and on the create served over the
`discobox-create` stream. The provider maps that type to a new sentinel,
`sandbox.ErrPoolOperationStalled`, before it maps any other 503 to
`ErrPoolNotReachable` (`agent_client.go:1425`). An older server maps it to
`ErrPoolNotReachable`, which is "not answered", so it doesn't settle a
stalled create or teardown either. An error that nothing classifies stays
failed, as today. The stalled list is the reviewable part, and a new error
shape joins it on purpose.

The server's own "the pool did not answer" (`ErrPoolNotReachable`) keeps its
handling: `teardownNotAnswered`, `retryPoolComingBack` and its 30-minute cap,
and "try again shortly". This ADR doesn't record it as a stall.

A pool-side verdict that needs a person, `GuestRepairNeeded` above all, is
recorded only from a failed outcome, never from a stalled one. Which apply
exits mean the init is lost is #2443's decision.

### 2. The progress deadline lives in the pool agent

Each step of a power operation names the signals it watches. Its deadline
resets whenever one of them moves, and the step is stalled when **none has
moved for its silence window**. The pool agent is the only party that sees
these signals: the guest, the driver and the bytes it copies.

| Bound | Default | Applies to |
| --- | --- | --- |
| Silence window | 5 minutes | A step with at least one signal. |
| Opaque window | 15 minutes, not renewed; 25 minutes for the steps PR #2420 gives that | A step with nothing to watch, and the bound on every driver call of a start, resume or create (below). Its expiry is stalled, never failed. |
| Operation ceiling | 2 hours | The whole operation, however its signals move. It catches a signal that keeps moving without real progress, such as a heartbeat a box can echo. |

The three are constants in the pool agent, with an override per pool, since
how slow is normal depends on the provider.

**A driver call** the agent cannot see into (`engine.Start`, the resume's
`engine.Start`, the driver's create, `engine.Stop`) is watched from beside
it. The agent polls the machine's state every 30 seconds while the call runs
(`engine.State`, bounded by `machineStateReadTimeout`) and, once the guest
answers, the guest's signals (§3). A change between two reads that both
answered renews the silence window. A read that fails, or answers unknown,
is never movement. When the silence window runs out, the agent cancels the
call's context.

A start's, resume's or create's driver call is also given the step's opaque
window as its own bound (`engine.StartOptions.Timeout`, and the same for the
create), replacing `machineStartTimeout`. So polled movement can end the
call sooner, never later. A driver that ignores both its context and its
bound is a disco-vm bug, as ADR 26-12-02-430's were. A stop keeps
`machineStopTimeout`'s 1 minute before it forces: that decides when to
force, not when to give up. Archil's 10-minute stop wait in disco-vm should
take its bound from the caller (Open).

`sandboxAgentReadyTimeout` and `stopAgentTimeout` are replaced by the
silence window of their steps.

What moves a deadline is work evidence, as ADR 26-11-07-306 §2 defines it. A
repeated value is not movement: a log line, a held phase, a retry, or a
health probe that answers the same way. A counter that resets does not count.
The apply's heartbeat is the exception (§3).

Suspend, and the freeze inside a power-down, keep `machineFreezeTimeout` as
today, and are not under this ADR (Deferred).

### 3. Each step watches what its runtime can see

The machine runtime (`MachineSandboxRuntime`) runs boxes on the archil, boxd
and hcs drivers. The Docker runtime (`DockerSandboxRuntime`) runs them on the
docker, libkrun, vz and wslc pools, whose boxes are containers in the pool.

| Step | Machine runtime signals | Docker runtime signals |
| --- | --- | --- |
| Make the machine or container | `engine.State` polled beside the driver's create; opaque where the machine can't be read before the create returns | image pull bytes and layers (`pullprogress.go`) |
| Boot or resume | `engine.State` polled beside the call; the guest's systemd state and queued job count once the guest answers | the container's state |
| Place: copies | bytes the guest takes (`Place`'s progress writer, PR #2420) | not a step |
| Place: apply | the apply's heartbeat (PR #2420); 25 minutes opaque for an agent without one | the same, from the sandbox agent |
| Place: the import's flush | opaque, 25 minutes (PR #2420) | not a step |
| Wait for the sandbox agent | the guest's systemd state and queued job count | the container's state and health |
| Stop | `engine.State` polled beside the call; systemd's job count during shutdown | the container's state |

The apply's heartbeat counts as movement each time it arrives, as PR #2420
counts it: it shows the apply process is alive and working. A box can echo
it, and the operation ceiling is there for that. The other signals count
only when their value changes.

`engine.State` has four values: stopped, running, paused and unknown.
Archil's stopped covers a machine still creating or booting. A finer status,
and a terminal one (§1), needs disco-vm to report it (Open). Until then a
machine's provider signal is those four values, and the guest carries the
boot once it answers. Boxd's and hcs's state mappings are checked in the
implementation.

### 4. A stalled step lets go of the power lock

When a step's deadline runs out, the pool agent ends the step:

- It cancels the step's context, which ends a Docker call and a guest
  command. Ending a guest command ends its process in the guest. Where the
  driver's exec doesn't, the agent kills it with a second exec before it
  answers.
- A start's, resume's or create's driver call is never abandoned. It ends at
  its context, or at the opaque window it was given (§2), and the holder
  waits for it. These calls stay out of ADR 26-12-02-430 §1's seam: an
  abandoned start or create could land a running machine under a later stop
  or archive that read the machine stopped, and on archil "stopped" includes
  a machine still being made. So the lock is held for at most the opaque
  window after the silence window runs out.
- A stop's or removal's driver call that ignores its context is abandoned
  through 430 §1's seam, as today.

Then the holder reads the machine's state once (`machineStateReadTimeout`),
publishes what it read, records the stall (§6), answers stalled, and lets go
of the lock. `watchPowerHold`'s log stays.

**A holder that finds an abandoned stop or removal of its machine in flight
answers stalled at once, without driving the machine and without waiting for
it.** The one exception is 430 §2's first case: a stop, or the stop of an
archive, that reads the machine stopped finishes its own steps. That is safe
because only a stop or a removal is ever abandoned, and either one ends with
the machine off or gone. This replaces 430 §2's waits for the abandoned call
while the lock is held, and keeps its rule that a machine is never driven
while an earlier call of it may still land. A retry while the call hangs
costs a lock acquire and a state read, not the lock for as long as the
driver hangs.

### 5. A stall is kept on the row with a clock of its own

The reconciler records a stall in three new columns:
- `stall_generation`, the generation it was recorded for;
- `stalled_since`, the first stalled answer in that generation, which no
  later stall moves;
- `stall_error`, the latest stalled answer's message.

They are added and backfilled empty, with no renames, so two servers on one
database can be upgraded one at a time. The write is guarded like
`RecordSandboxPoolWait`'s: keyed on the generation, not on whether it has
been observed. So a rebuild of a lost machine on an observed generation
(`reconciler.go:284-286`) records it too. A create that lands clears the
three, as it clears the pool wait (`reconciler.go:352-363`).

`RuntimeMessage` serves `stall_error` while `stall_generation` is the
sandbox's generation, after a teardown error and before `ErrorMessage`. That
is how the box says why it is still `starting`, `archiving` or `repairing`.
`DisplayState` doesn't read it, so a first create reads `starting` and an
archive asked for meanwhile reads `archiving`.

### 6. What each kind of operation does with a stall

**A stalled create** leaves its generation unobserved, or for an observed
generation's rebuild, unsettled. It records the stall (§5), keeps `State` and
`ErrorMessage` as they were, and returns the error, so the engine retries with
backoff. The retry runs a fresh create. Where the stall left a
`machine-create-begun` mark, the retry removes and remakes the machine (ADR
26-12-09-772), which is safe since no call of the old create is left running
(§4). The first create that succeeds converges the generation.

**A stalled teardown** (the stop of a repair or an archive) is read as not
answered, through `teardownNotAnswered`, and records the stall the same way.
The box stays `repairing` or `archiving`, and the engine retries. A delete
retries on any error, as today, and records the stall's message as its
`DeleteError`.

**The 2-hour settle.** A create or teardown whose generation still stalls 2
hours after `stalled_since` is settled as an answered error would be: a
create or repair `failed`, an archive `failed`, with the last stall's
message. That is the box that never came to life, and the teardown that never
took. "Came up" means the generation's create succeeded. A runtime report
doesn't count: a rebuild's old machine can run throughout, and a machine
reads `running` before its placement is done. The pool-wait clock
(`createPoolWaitCap`, 30 minutes, for a pool that is coming back) and this
clock are separate. Neither resets the other, and whichever runs out first
settles the generation.

**A stalled power operation outside those** writes no lifecycle state. The
pool agent reports it on the runtime axis: the state report gains
`powerOperation`, the operation in flight or the last one that stalled, with
its kind, its step, when it began, when its signals last moved, its outcome
and its message. It is stored in a new column, `power_operation`.
`Store.ApplySandboxStateReports` is its only writer, as it is
`runtime_state`'s (0034 §2).

- **Sending.** The agent sends a change of step or outcome at once, and the
  time of the last movement at most every 30 seconds.
- **Clearing.** A stall stays on the row until the next power operation on
  the box begins. A complete sync that carries no `powerOperation`, which is
  what follows an agent restart or handover, clears an in-flight one and
  keeps a stall.
- **Reading.** `RuntimeMessage` serves a stall's message after every other
  message (§5), so the box shows it with its display state unchanged.
- **Events.** A change of step or outcome is projected into the sandbox event
  stream. The last-movement time is not, and is left out of the comparison
  that decides whether a report makes an event.
- **The box's words.** A step's detail that comes from the box, such as the
  apply's heartbeat naming its step, is bounded to 256 bytes and escaped, and
  shown as the box's word, as ADR 26-11-24-336 §6 has it for `progress`.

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
the operation. That operation is bounded by this ADR's deadlines. A call
queued on the power lock ends with its request, as today, so nothing it would
have done runs later and lands out of order.

A stop is outside 825. Its call keeps the 5-minute budget, and the request's
end still ends it: a stop whose steps keep moving past 5 minutes is cut,
abandoned (430 §1) and retried, and the retry finishes once the machine reads
stopped (§4).

Until 825 is implemented, the request's end ends every operation. An
explicit start and an action's ensure-running are then cut at the attach
wait's deadline, which is shorter than the silence window. A wake's start
and a restart are cut at 30 minutes. In those cases this ADR changes only how
the cut is recorded, not when it happens. The create carries no budget, so
its bound is this ADR's ceiling.

The caller of a stalled operation outside a create gets the answer it gets
today for a pool that did not answer. An explicit start or restart is told
to try again shortly, a wake keeps its wake, and an action's ensure-running
is waited out by the attach wait. The message says the pool stopped seeing
progress and keeps watching the box.

### 8. Repair on use still keys on `failed`

ADR 26-10-12-711 §§3 and 4 are unchanged. A stalled create leaves its
generation unobserved, which that ADR's third case already answers: "a
rebuild is already in flight. Wait." An action on such a box waits under the
attach wait's stall budget and repairs nothing. A stalled power operation
outside a create records no failure, so it triggers no repair either. Only a
box settled `failed` is repaired on use: a failed outcome (§1), or the
2-hour settle (§6).

## Alternatives rejected

- **The progress deadline in the server.** The server would need every
  signal of §3 forwarded as it moves, a report channel per step, to decide
  what the pool agent can decide with what it holds. The server can't
  cancel a driver call either, so the agent would have to act on it anyway.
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
  spec, and keeping the create's snapshot hold. Worse, it made 430 §2's
  "a stop that reads stopped finishes" unsafe: on archil an abandoned create
  or start reads stopped and later lands a running machine under a finished
  archive. Bounding the driver call by the opaque window costs at most that
  window of the lock, and keeps 772 as it is.
- **Raise the fixed bounds.** Archil already needs more than 10 minutes for
  some stops (#2441), and #2319 held the lock for 15 minutes with nothing
  moving. A bound long enough for the first lets the second hang as long.
  ADR 26-11-07-306 rejected the same for the same reason.
- **`stalled` as a value of `State`, or in `ErrorMessage` with a reason.**
  `State` is existence, and a stall says nothing about existence.
  26-11-07-519 rejected a `running_with_error` state for the reason that
  holds here. In `ErrorMessage`, every reader of it (display and archive
  precedence, repair) would have to learn an exception.
- **Reuse `TeardownError` for a stalled create** (the second draft). It
  writes nothing for an observed generation, and renaming its column breaks
  the older server in a rolling upgrade. Columns of its own avoid both.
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

- A slow step that keeps moving isn't cut by the pool agent. With 825, a
  slow start or create runs past the server's wait and the retry joins it.
  A stop keeps the server's 5 minutes per attempt.
- A step with nothing moving lets go of the power lock after its silence
  window, plus at most the opaque window for a driver call that has to
  return. #2319's placement would have stalled at about 5 minutes, and the
  box's updates would have gone through after it.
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
- An operation that keeps moving holds the box's power lock for up to 2
  hours, and the box takes no other power operation meanwhile.
- Each running operation on a machine pool polls its provider every 30
  seconds while it waits on a driver call.

## Open, for implementation

- The name and place of the per-pool override of §2's three bounds.
- The step list, which follows `placeStep` if PR #2420 lands first, and
  which signal each step can read on each driver. A signal §3 names that a
  driver can't give is left out for that driver, and the step falls back to
  the signals left, or to the opaque window.
- Whether each driver's exec ends the command's process in the guest when
  its context ends (§4).
- Three discobox-ai/vm changes: a finer provider status than `engine.State`,
  with a terminal status (§§1 and 3); archil's stop wait taking its bound
  from the caller (§2), wanted since ADR 26-12-09-772 §4; and confirming
  that archil's and boxd's create and start honour their context and bound
  (§2).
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
- **Shorter windows.** 5 minutes is long for a Docker pool's steps, which
  take seconds. Revisit per pool once the stalls are measured, using §2's
  override.
