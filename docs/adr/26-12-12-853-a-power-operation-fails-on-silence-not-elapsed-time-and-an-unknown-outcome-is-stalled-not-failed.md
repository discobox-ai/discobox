# 26-12-12-853 — A power operation fails on silence, not elapsed time, and an unknown outcome is stalled, not failed

- **Status**: Proposed. Would amend:
  [0034](0034-sandbox-state-and-runtime-state-are-separate-fields.md) §7,
  "a reported error is not recorded", for a stalled power operation's
  message on the state report (§6);
  [26-11-24-336](26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md)
  §6, "progress decides nothing", since a change of `progress` renews a
  step's deadline (§3); [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  §1, "only these two calls are abandoned", and §2, a later holder waiting
  for an abandoned call while it holds the lock (§4); and
  [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md)
  §§2 and 3, for a create whose abandoned driver call returned a machine
  (§5). Would take up 26-12-02-430's Deferred "Abandoning a start, resume,
  freeze or create" for start, resume and create.
- **Date**: 2026-12-12
- **Issue**: [#2444](https://github.com/discobox-ai/discobox/issues/2444)
- **Relates to**:
  26-12-12-825 (Proposed in #2451, not yet merged), which lets an operation outlive the server's wait and
  has a retry join it. This ADR relies on it for that (§7).
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  and [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md),
  the server's bounds on its calls to a pool, which are not changed.
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3 and 4, repair on use, which is not changed.
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md),
  which is not changed.
  [26-11-07-306](26-11-07-306-initial-pool-bootstrap-waits-on-work-evidence.md)
  §2, a pool's bootstrap judged by a silence budget renewed by work
  evidence, with a fixed deadline for an operation that cannot report
  movement, whose shape this takes.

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
  out.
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
    still be running" is a plain string.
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
the teardown of a repair, an archive or a delete is answered with an error
(`reconciler.go:307-317`, `archive.go`). A teardown the pool did not answer
is not settled: `teardownNotAnswered` leaves the generation unobserved and
records why in `TeardownError` and `TeardownErrorGeneration`, which
`RuntimeMessage` serves while the generation is unobserved
(`server/internal/model/model.go:1771`). A start, a wake, an ensure-running
or a stop outside those writes no lifecycle state (ADR 0017 §9). Its error
goes back to its caller.

A machine create is marked begun before the driver is asked, and a later
create or start that finds the mark removes the machine and makes it again
(ADR 26-12-09-772, `machine.go:1396-1401`). So a create cut short is never
taken over.

## Decision

### 1. A power operation ends in one of three outcomes

- **Succeeded.**
- **Failed.** A definite "no". The pool agent answers it only for:
  - the provider reporting the machine stopped, terminated or gone when
    the step needed it running, or a container that exited before it was
    ready;
  - a guest or driver command that ran to its end and exited with a status
    whose meaning is known: an apply's own error, not a kill;
  - the refusals that answer what the box is, not how it is doing:
    `ErrNoContainer`, `ErrArchived`, an image that is not available, a
    harness fence, a recorded `GuestRepairNeeded`.
- **Stalled.** The outcome is not known. The pool agent answers it for:
  - a step whose deadline ran out (§2), or the operation's ceiling;
  - a call to the provider's API that timed out or failed in transport,
    such as #2319's `archil: GET /api/sandboxes … context deadline exceeded`;
  - a stop whose driver call failed and whose machine then reads anything
    other than stopped. The agent reads the state rather than matching
    disco-vm's "may still be running" string;
  - a guest that stopped answering while the provider still reports its
    machine running. If the provider reports it stopped or gone, that is
    failed, so a guest that dies on every boot is not retried as a stall;
  - an abandoned call still in flight for the machine (§4);
  - `machine.ErrExists` while an abandoned create of the machine may still
    land.

The pool agent classifies the error where it is made, as the archive's
"not answered" is classified at the call (ADR 26-11-24-783 §2). It answers a
stalled outcome as an error with a type of its own, `operation-stalled`, on
the power routes and on the create served over the `discobox-create` stream.
An error that nothing classifies stays failed, as today. The stalled list is
the reviewable part, and a new error shape joins it on purpose.

The server's own "the pool did not answer" (`sandbox.ErrPoolNotReachable`)
keeps its handling: `teardownNotAnswered`, `retryPoolComingBack` and its
30-minute cap, and "try again shortly". This ADR doesn't record it as a stall.

A pool-side verdict that needs a person, `GuestRepairNeeded` above all, is
recorded only from a failed outcome, never from a stalled one. Which apply
exits mean the init is lost is #2443's decision. Today one bus refusal does,
and #2443 proposes the same refusal again after a fresh boot.

### 2. The progress deadline lives in the pool agent

Each step of a power operation names the signals it watches. Its deadline
resets whenever one of them moves, and the step is stalled when **none has
moved for its silence window**. The pool agent is the only party that sees
these signals: the guest, the driver and the bytes it copies.

| Bound | Default | Applies to |
| --- | --- | --- |
| Silence window | 5 minutes | A step with at least one signal. |
| Opaque window | 15 minutes, not renewed | A step with nothing to watch. Its expiry is stalled, never failed. |
| Operation ceiling | 2 hours | The whole operation, however its signals move. It catches a signal that keeps moving without real progress, such as a heartbeat a box can echo. |

The three are constants in the pool agent, with an override per pool, since
how slow is normal depends on the provider.

A driver call the agent cannot see into (`engine.Start`, `engine.Stop`, the
driver's create) is watched from beside it. While the call runs, the agent
polls the machine's state (`engine.State`, bounded by
`machineStateReadTimeout`) and, once the guest answers, the guest's signals
(§3). A change in either renews the step's silence window. A step with
nothing to poll falls under the opaque window. The driver's own timeout
becomes the operation ceiling: `engine.StartOptions.Timeout` is passed the
time left of it, so the agent's deadline, not the driver's 10 minutes, ends
a boot. `sandboxAgentReadyTimeout` and `stopAgentTimeout` are replaced by the
silence window of their steps. `machineStopTimeout`'s 1 minute stays: it
decides when to force, not when to give up. Archil's 10-minute stop wait in
disco-vm needs to take its bound from the caller, which is a discobox-ai/vm
change (Open).

What moves a deadline is work evidence, as ADR 26-11-07-306 §2 defines it. A
repeated value is not movement: a heartbeat with the same step and counters,
a log line, a held phase, a retry, or a health probe that answers the same
way. A counter that resets does not count.

Suspend, and the freeze inside a power-down, keep `machineFreezeTimeout` as
today, and are not under this ADR (Deferred).

### 3. Each step watches what its runtime can see

The machine runtime (`MachineSandboxRuntime`) runs boxes on the archil, boxd
and hcs drivers. The Docker runtime (`DockerSandboxRuntime`) runs them on the
docker, libkrun, vz and wslc pools, whose boxes are containers in the pool.

| Step | Machine runtime signals | Docker runtime signals |
| --- | --- | --- |
| Make the machine or container | `engine.State` polled beside the driver's create; opaque where the machine cannot be read before the create returns | image pull bytes and layers (`pullprogress.go`) |
| Boot or resume | `engine.State` polled beside the call; the guest's systemd state and queued job count once the guest answers | the container's state |
| Place: copies | bytes the guest takes (`Place`'s progress writer, PR #2420) | not a step |
| Place: apply | the apply's heartbeat, counted only when its step, its provisioning `progress` (ADR 26-11-24-336 §1) or the guest's CPU and disk counters changed since the last one | the same, from the sandbox agent |
| Wait for the sandbox agent | the guest's systemd state and queued job count | the container's state and health |
| Stop | `engine.State` polled beside the call; systemd's job count during shutdown | the container's state |

The guest's CPU and disk counters are the last resort the issue asks for.
They come from the guest (`/proc/stat`, `/proc/diskstats`) in the apply's
heartbeat, so no driver needs a counter of its own. A box can write them, as
it can echo the heartbeat, and the operation ceiling is there for that.

Counting `progress` as movement amends 26-11-24-336 §6, "decides nothing".
The rest of that section stands: `progress` is bounded and escaped, and it is
never shown as more than the box's word.

`engine.State` has four values today: stopped, running, paused and unknown.
A finer provider status, such as an archil sandbox moving between its own
states, needs disco-vm to report it (Open). Until then a machine's provider
signal is those four values, and the guest carries the boot once it answers.

### 4. A stalled step lets go of the power lock, and nobody waits on an abandoned call while holding it

When a step's deadline runs out, the pool agent ends the step:

- it cancels the step's context, which ends a Docker call and a guest
  command. Ending a guest command ends its process in the guest. Where the
  guest's exec can't, the command is treated as an abandoned call, below;
- a driver call that ignores its context is abandoned through the seam ADR
  26-12-02-430 §1 built for a stop and a removal, now also for a start, a
  resume and a create. The resume that runs `engine.Start` under
  `context.WithoutCancel` (`machinepower.go:736`) to keep its paused memory
  is not cancelled. It is abandoned instead.

Then the holder reads the machine's state once (`machineStateReadTimeout`),
publishes what it read, records the stall (§6), answers stalled, and lets go
of the lock. `watchPowerHold`'s log stays.

**A holder that finds an abandoned call of its machine in flight answers
stalled at once, without driving the machine and without waiting for it.**
The one exception is 26-12-02-430 §2's first case: a stop, or the stop of an
archive, that reads the machine stopped finishes its own steps. This
replaces that section's waits for the abandoned call while the lock is held,
for a stop, a removal, a start, a resume and a create alike. It keeps the
rule that a machine is never driven while an earlier call of it may still
land. A retry while the call hangs then costs a lock acquire and a state
read, not 15 minutes of the lock.

ADR 26-12-02-430 deferred abandoning a start because "an abandoned start
leaves a machine booting whose placement and record no one makes". That no
longer holds: a start that finds its machine running places what it boots
on (`machinepower.go:545`). A create is covered by §5.

So no holder keeps the lock longer than its step's window, plus a state
read, unless its signals keep moving. Then it can keep it up to the
operation ceiling.

### 5. A create whose abandoned driver call returns a machine keeps it

Under ADR 26-12-09-772 a retry that finds `machine-create-begun` removes the
machine and makes it again. With §4 alone, a driver create that takes longer
than its window would be abandoned, and a retry would destroy what it made,
again and again.

So when an abandoned driver create returns a machine, the pool agent keeps
its answer beside the abandoned call's mark: the machine's name and ID. The
next holder of the sandbox's power lock reads it first. It writes the machine
record naming that machine and removes the begun mark, as `endCreate` does
for a create that returned in time, and then goes on as for a machine its own
create made. An abandoned create that returns an error leaves the mark
standing, and 772's rule applies.

This narrows 772 §§2 and 3, and 26-12-02-430 §1's "nothing acts on it", for
this case alone. 772 refused to take over what a create left because the pool
agent never saw that create finish. Here it did: the driver returned the
machine to this pool agent. A create cut short by the pool agent's own exit
has no answer to keep, and is made again as before.

### 6. Where a stall is recorded

**A stalled create** leaves its generation unobserved and settles nothing,
as an unanswered teardown does. The reconciler records the pool's message in
the field pair the teardown uses, `TeardownError` and
`TeardownErrorGeneration` (renamed in the implementation for what they now
hold). It keeps `State` and `ErrorMessage` as they were, and returns the
error, so the engine retries with backoff. `RuntimeMessage` serves the
message while the generation is unobserved, so the box shows why it is still
`starting` and `DisplayState` is unchanged. A first create reads `starting`
whatever the runtime reports, and an archive asked for meanwhile reads
`archiving`, since `ErrorMessage` is empty. The first create that succeeds
converges the generation, and the message stops being served.

A stalled create settles `failed` when its generation has not converged 2
hours after its first stalled answer. The reconciler records that moment
durably, per generation, the first time a create of the generation answers
stalled, as `PoolWaitSince` and `PoolWaitGeneration` record a pool wait. A
later stall doesn't move it. "Came up" is the generation's create
succeeding. A runtime report doesn't count: a rebuild's old machine can run
throughout, and a machine reads `running` before its placement is done. The
pool-wait clock (`createPoolWaitCap`, 30 minutes, for a pool that is coming
back) and this clock are separate. Neither resets the other, and whichever
runs out first settles the generation.

**A stalled teardown** (a stop inside a repair, an archive or a delete that
answers stalled) is read as not answered, through `teardownNotAnswered`. The
box stays `archiving` or `repairing` and the engine retries, as for a pool
that did not answer. Before this, such a stop error settled the box `failed`.

**A stalled power operation outside those** writes no lifecycle state. The
pool agent reports it on the runtime axis: the state report gains
`powerOperation`, the operation in flight or the last one that stalled, with
its kind, its step, when it began, when its signals last moved, its outcome
and its message. `Store.ApplySandboxStateReports` is its only writer, as it
is `runtime_state`'s (0034 §2). The agent sends a change of step or outcome
at once, and the time of the last movement at most every 30 seconds. A stall
stays on the row until the next power operation on the box begins.

This amends 0034 §7, which removed `PoolSandboxState.error` and decided
that a reported error is not recorded. That error claimed to say why a
sandbox failed, which a pool agent could not know. `powerOperation`'s message
says only why the pool stopped waiting on a step, which only the pool agent
knows. It doesn't write `ErrorMessage`, `State` or `ErrorReason`, and it
settles nothing.

None of these records changes `runtime_state`. The pool keeps watching the
box as it does now. Its complete sync, and the state read after a stall
(§4), report what the machine is, so a box that came up after its start
stalled reads `running`, and one that went down cleanly reads `stopped`.

### 7. The server's bounds stay; the operation outlives them through ADR 26-12-12-825

The server's bounds on its calls to a pool agent (26-12-05-248 §1: 5 minutes,
30 minutes for a call that can start, none for the create) and the budget it
sends (248 §3) are not changed. Under ADR 26-12-12-825 they bound how long a
call waits, not how long the operation runs. A call whose wait ends reads as
the pool not answering, and its retry joins the operation in flight. The
operation is bounded by this ADR's deadlines alone. A call queued on the
power lock ends with its request, as today, so nothing it would have done
runs later and lands out of order.

Until 825 is implemented, the request's end still ends the operation. A
start, restart or ensure-running is then cut at the server's 30 minutes
before this ADR's 2-hour ceiling, and a per-pool override above that has no
effect on them. The create carries no budget, so its ceiling is this ADR's.

The caller of a stalled operation outside a create gets the answer it gets
today for a pool that did not answer. An explicit start or restart is told
to try again shortly, a wake keeps its wake, and an action's ensure-running
is waited out by the attach wait. The message says the pool stopped seeing
progress and keeps watching the box. A server from before this ADR reads
`operation-stalled` as any error, as it does today.

### 8. Repair on use still keys on `failed`

ADR 26-10-12-711 §§3 and 4 are unchanged. A stalled create leaves its
generation unobserved, which that ADR's third case already answers: "a
rebuild is already in flight. Wait." An action on such a box waits under the
attach wait's stall budget and repairs nothing. A stalled power operation
outside a create records no failure, so it triggers no repair either. Only a
box settled `failed` is repaired on use: a failed outcome (§1), or a create
that stalled for 2 hours (§6).

## Alternatives rejected

- **The progress deadline in the server.** The server would need every
  signal of §3 forwarded as it moves, a report channel per step, to decide
  what the pool agent can decide with what it holds. The server can't
  cancel a driver call either, so the agent would have to act on it anyway.
- **A deadline in both, or a stream of frames to the server.** A first draft
  had the agent stream frames on each power call, so that the server judged
  liveness, and stretched the call's budget to the operation ceiling. Review
  found three problems:
  - On a transport that drops the cancel (the archil edge, #2085), a call
    the server gave up on would keep a 2-hour budget and could land after a
    later stop, which is the reorder 248 §3 exists to prevent.
  - The server can't tell whether an agent streams, so an old agent's long
    calls would read as unreachable.
  - The create runs over its own revisioned stream.

  ADR 825 handles operations that outlive the server's wait with a join, and
  the server's existing bounds stay correct.
- **Raise the fixed bounds.** Archil already needs more than 10 minutes for
  some stops (#2441), and #2319 held the lock for 15 minutes with nothing
  moving. A bound long enough for the first lets the second hang as long.
  ADR 26-11-07-306 rejected the same for the same reason.
- **`stalled` as a value of `State`, or as an `ErrorReason`.** `State` is
  existence, and a stall says nothing about existence. 26-11-07-519
  rejected a `running_with_error` state for the reason that holds here.
  Recording a stalled create in `ErrorMessage` with a reason would make
  every reader of `ErrorMessage` (display precedence, archive precedence,
  repair) learn an exception. The unanswered teardown's field pair already
  means "not converged yet, and why".
- **Let a report of `running` or `stopped` clear a settled failure**
  (#2441's option a). 26-11-07-519 rejected a second writer of the
  reconciler's verdict. Not settling an unknown outcome in the first place
  (#2441's option b) removes the need.
- **Size the create's window per driver instead of keeping a late machine**
  (§5). A window long enough for archil's slowest healthy create holds the
  lock that long when the driver hangs. A window a little too short loops
  forever. Keeping what the driver returned needs neither guess.
- **Classify every unclassified error as stalled.** A new error shape would
  be retried for 2 hours before anyone saw it fail. Classifying at the
  source keeps today's behaviour for errors nobody has looked at.

## Consequences

- A slow step that keeps moving isn't cut. An archil stop that takes 12
  minutes with its machine state or the guest's shutdown jobs moving
  succeeds, once disco-vm takes its stop bound from the caller.
- A step with nothing moving lets go of the power lock after 5 minutes, or
  15 for a step with nothing to watch. #2319's start would have stalled at
  about 5 minutes, and the box's updates would have gone through after it.
- A box whose create stalled and then came up converges on the next retry
  without a repair. That is #2441's case. The two boxes of #2441 already
  settled `failed` have no stall recorded and are not reclassified here.
- A box that never comes up settles `failed` at the earliest 2 hours after
  its first stall, which can be up to 2 hours after its create began. Until
  then it reads `starting`, with the stall's message.
- An operation that keeps moving holds the box's power lock for up to 2
  hours, and the box takes no other power operation meanwhile. With 825, a
  server reconcile slot waits for it no longer than 248's bounds. One slow
  pool can still fill the `sandbox` or `sandboxPower` slots for that long
  in a cycle of retries that join (248's Deferred per-pool cap).

## Open, for implementation

- The name and place of the per-pool override of §2's three bounds.
- The step list, which follows `placeStep` if PR #2420 lands first, and
  which signal each step can read on each driver. A signal §3 names that a
  driver can't give is left out for that driver, and the step falls back to
  the signals left, or to the opaque window.
- Whether a guest's exec ends the command's process in the guest when its
  context ends, per driver (§4).
- How the guest's CPU and disk counters reach the heartbeat. An agent
  without them counts a heartbeat only when its step or progress changed.
- Two discobox-ai/vm changes: a finer provider status than `engine.State`
  (§3), and archil's stop wait taking its bound from the caller (§2). The
  second has been wanted since ADR 26-12-09-772 §4.
- The new names of the `TeardownError` pair (§6).

## Deferred

- **Suspend and the freeze in a power-down.** They keep
  `machineFreezeTimeout`. ADR 825 leaves them out too. Revisit when one is
  seen hanging past it.
- **An operation's outcome across a handover.** 825 §7 defers it.
- **A diagnostic snapshot on a stall** (#2445). `powerOperation` (§6) is
  what it attaches to.
- **Shorter windows.** 5 minutes is long for a Docker pool's steps, which
  take seconds. Revisit per pool once the stalls are measured, using §2's
  override.
