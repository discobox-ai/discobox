# 26-12-12-853 — A power operation fails on silence, not elapsed time, and an unknown outcome is stalled, not failed

- **Status**: Proposed (would amend [0034](0034-sandbox-state-and-runtime-state-are-separate-fields.md)
  §7's account of `ErrorMessage` and [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md)
  §1's last table row; would supersede [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  §1's fixed bounds for the power calls and its exclusion of the create, keeping
  them for updates, archives and removals; would take up
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)'s
  Deferred "Abandoning a start, resume, freeze or create" and
  [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md)'s
  Deferred "Bounding the dispatched create")
- **Date**: 2026-12-12
- **Issue**: [#2444](https://github.com/discobox-ai/discobox/issues/2444)
- **Relates to**: [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3 and 4, repair on use, which is not changed;
  [26-11-07-306](26-11-07-306-initial-pool-bootstrap-waits-on-work-evidence.md)
  §2, the silence-plus-ceiling rule for a pool's bootstrap, whose shape this
  takes; [26-11-24-336](26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md)
  §§1 and 4, a provisioning step's progress and the box's received bytes,
  which this counts as progress.

## Context

A power operation is a create, start, restart, ensure-running, stop,
suspend or power-down of one box. Each runs in the pool agent under the box's
power lock. Today every one of them is judged by a fixed bound, and when the
bound runs out the outcome is an error like any other. Checked at `8cde15bf1`:

- **Server to pool agent.** `server/providers/poolruntime/provider.go:89`
  (`defaultPoolAgentCallDeadline`, 5 minutes) and `:98`
  (`defaultPoolAgentStartDeadline`, 30 minutes for start, restart and
  ensure-running), from ADR 26-12-05-248 §1. The create's call has no bound
  at all: that ADR excluded it.
- **Inside the pool agent.** `machineStartTimeout`, 10 minutes, and
  `machineStopTimeout`, 1 minute (`pool-agent/sandboxruntime/machinepower.go:29`);
  `sandboxAgentReadyTimeout`, 5 minutes (`power.go:787`); `stopAgentTimeout`,
  3 minutes (`machine.go:1867`); `startWait`, 15 minutes, and
  `systemdTimeout`, 5 minutes (`pool-agent/poolunits/poolunits.go:303`,
  `:343`); `poolStartTimeout`, 10 minutes (`server/providers/discovm/poolmachine.go:39`).
- **The power lock.** A holder that keeps it past `powerHoldWarnAfter`,
  5 minutes (`pool-agent/sandboxruntime/powerlock.go:125`), is logged every 5
  minutes. `watchPowerHold` says so itself: "a holder is never cut short for
  being slow". ADR 26-12-02-430 lets a stop or removal whose driver hangs be
  abandoned. It deferred the same for a start, resume, freeze or create.

Two kinds of harm follow, both seen this week:

- **A slow step, or one whose outcome is unknown, is settled as a permanent
  failure.** In #2441 an archil create restarted a box into moved bundles.
  Its stop was not confirmed within 10 minutes (`did not stop within 10m0s and
  may still be running`), and the server settled the box `failed`. The pool
  agent finished the placement itself 25 seconds later and the box ran, but
  it stayed `failed` for hours: the create's verdict is settled
  (`server/internal/resources/sandboxes/reconciler.go:343-346`, generation
  observed), and no later report is compared with it. In #2443 a single
  refused systemd bus straight after a start set `GuestRepairNeeded`
  (`machine.go:1820`), and every later start refused the box until a manual
  repair.
- **A real hang is noticed only when a large bound runs out, or never.** In
  #2319 a start held the power lock for 15 minutes and more with nothing
  moving, logged every 5 minutes and cut by nothing. Updates to the box
  failed behind it.

Where `failed` is written today matters for the answer. `State` is the
reconciler's (ADR 0034 §1), and only the create path settles it `failed`: a
first create, and the create a repair, an upgrade or a harness change runs.
A start, a wake, an ensure-running or a stop outside a create writes no
lifecycle state (ADR 0017 §9). Its error goes back to its caller and nowhere
else.

The repository already judges one wait by silence. ADR 26-11-07-306 waits on
a pool's first bootstrap by a 2-minute silence budget renewed only by work
evidence, a 15-minute fixed deadline for an operation that cannot report
movement, and no overall ceiling past that. PR #2420, open as this is
written, bounds each guest call of a machine start's placement and judges
the in-guest apply by a heartbeat, with a 2-hour ceiling. Two parts of the
server already keep a create unsettled while its outcome is open:
`retryPoolComingBack` (`reconciler.go:429`), with a per-generation cap from
`PoolWaitSince`, and the `ErrPoolAgentUnsupported` path (`reconciler.go:327`),
which records the error without observing the generation.

## Decision

### 1. A power operation ends in one of three outcomes

- **Succeeded.**
- **Failed.** A definite "no". The pool agent answers it only for:
  - the provider reporting the machine failed, terminated or gone, or a
    container that exited before it was ready;
  - a guest or driver command that ran to its end and exited with a status
    whose meaning is known (an apply's own error, not a kill);
  - the refusals that answer what the box is, not how it is doing:
    `ErrNoContainer`, `ErrArchived`, an image that is not available, a
    harness fence, a recorded `GuestRepairNeeded`.
- **Stalled.** The outcome is not known. The pool agent answers it for:
  - a step whose progress deadline ran out (§2);
  - the operation's ceiling running out;
  - a driver call abandoned because it ignored its context (§4);
  - a stop that reports the machine "may still be running";
  - a guest that stopped answering after the machine was booted (a
    transport error, not an exit status).

The pool agent classifies the error where it is made, as the archive's
"not answered" is classified at the call (ADR 26-11-24-783 §2). An error that
nothing classifies stays failed, as today. The list of stalled outcomes is
the reviewable part, and a new error shape joins it on purpose.

The server's own "the pool did not answer" (`sandbox.ErrPoolNotReachable`,
ADR 26-12-05-248 §2) is already an unknown outcome and is treated as stalled
wherever this ADR records one.

A pool-side verdict that needs a person, `GuestRepairNeeded` above all, is
recorded only from a definite failure, never from a stalled one. How #2443's
bus refusal earns a definite verdict (a fresh boot, then the same refusal) is
that issue's.

### 2. The progress deadline lives in the pool agent

Each step of a power operation names the signals it watches. Its deadline
resets whenever one of them moves. The step is stalled when **none has moved
for its silence window**. The pool agent is the only party that sees these
signals: the guest, the driver, the bytes it copies. The server sees none of
them.

| Bound | Default | Applies to |
| --- | --- | --- |
| Silence window | 5 minutes | A step with at least one signal. |
| Opaque window | 15 minutes, not renewed | A step with nothing to watch: a provider call that returns only when it is done. Its expiry is stalled, never failed. |
| Operation ceiling | 2 hours | The whole operation, however its signals move. It catches a signal that keeps moving without real progress, such as a heartbeat a box can echo. |

The three are constants in the pool agent with an override per pool, since
how slow is normal depends on the provider. The fixed bounds listed under
Context are replaced by these where they bound a power operation's step:
`machineStartTimeout`, `sandboxAgentReadyTimeout`, `stopAgentTimeout`, and
the wait for a forced-off machine to read stopped. `machineStopTimeout`'s 1
minute before a stop is forced stays: it decides when to force, not when to
give up. `startWait`, `systemdTimeout` and `poolStartTimeout` bound a
pool's own bring-up, not a box's power operation, and are not changed here.

What moves a deadline is work evidence, as ADR 26-11-07-306 §2 defines it. A
repeated value is not movement: a heartbeat that names the same step with
the same counters, a log line, a lock wait, a held phase, a retry or a
health probe that answers the same way. A counter that resets does not
count.

### 3. Each step watches what its runtime can see

The machine runtime (`MachineSandboxRuntime`) runs boxes on the archil, boxd
and hcs drivers. The Docker runtime (`DockerSandboxRuntime`) runs them on the
docker, libkrun, vz and wslc pools, whose boxes are containers in the pool.

| Step | Machine runtime signals | Docker runtime signals |
| --- | --- | --- |
| Make the machine or container | the driver's create returning; opaque otherwise | image pull bytes and layers (`pullprogress.go`) |
| Boot or resume | the provider's state changing (`engine.State`); the guest's systemd state and its queued job count once the guest answers | the container's state changing |
| Place: copies | bytes the guest takes (`Place`'s progress writer, PR #2420) | not a step |
| Place: apply | the apply's heartbeat when its step, its provisioning progress (ADR 26-11-24-336 §1) or the guest's CPU and disk counters changed since the last one | the same, from the sandbox agent |
| Wait for the sandbox agent | systemd's job count and state; the box's received bytes (ADR 26-11-24-336 §4) | the same |
| Stop | the provider's state; systemd's job count during shutdown | the container's state |

The guest's CPU and disk counters are the last resort the issue asks for.
They come from the guest (`/proc/stat`, `/proc/diskstats`) inside the
apply's heartbeat, so no driver needs a counter of its own. A box can write
them as it can echo the heartbeat, which is what the ceiling is for.

`engine.State` has four values today: stopped, running, paused and unknown.
A provider status finer than that, such as an archil sandbox moving between
its own states, needs disco-vm to report it. Until then a machine boot's
provider signal is those four values, and the guest's signals carry the
boot once it answers. That is a change in discobox-ai/vm, filed when this is
implemented.

### 4. A stalled step lets go of the power lock

When a step's deadline runs out, the pool agent ends the step:

- it cancels the step's context, which ends a guest command and a Docker
  call;
- a driver call that ignores its context is abandoned through the seam ADR
  26-12-02-430 §1 built for a stop and a removal, now for every driver call a
  power operation makes: start, resume, freeze and create as well.

ADR 26-12-02-430 deferred abandoning a start because "an abandoned start
leaves a machine booting whose placement and record no one makes". That no
longer holds: a start that finds its machine running places what it boots on
(`machinepower.go:545`, "placing what a running sandbox machine boots on,
which its start did not finish"). §2 of that ADR still applies: a later
holder that would drive the machine waits for the abandoned call to return,
or reads it stopped. That wait is itself a step with nothing to watch, under
the opaque window, so it cannot hold the lock indefinitely either.

The holder then reads the machine's state once (`machineStateReadTimeout`),
publishes what it read, records the stall (§6), answers its caller, and lets
go of the lock. `watchPowerHold`'s log stays. With this in place no holder
keeps the lock past its silence window, or past the opaque window for a step
with nothing to watch, plus the time to abandon its call.

Whether an operation outlives its caller's request, which is what cut short
#2443's first start on a server restart, is #2446's decision. This ADR keeps
today's rule: the request ending ends the operation.

### 5. The server waits on the pool answering, not on the operation's length

A power call to a pool agent (create, start, restart, ensure-running, stop,
suspend, power-down) answers with a stream: a frame at least every 30
seconds while the operation runs, naming its step and when its signals last
moved, and a final frame with the outcome. The pool agent writes the frames
from the request's handler, not from the operation, so they show that the
agent and the path to it answer, whatever the operation is doing.

The server judges the call by two bounds:

- **2 minutes without a frame** is the pool not answering:
  `sandbox.ErrPoolNotReachable`, as ADR 26-12-05-248 §2 reads its deadline
  today. This is what freed the slots of #2085, where an edge took requests
  and never answered.
- **The operation ceiling plus a margin** is the call's budget, sent in
  `X-Discobox-Call-Budget-Ms` as ADR 26-12-05-248 §3 sends it now. The pool
  agent's ceiling is shorter, so it answers stalled before the server's
  budget runs out.

This replaces 26-12-05-248's 5 minutes for a stop, suspend and power-down,
its 30 minutes for a start, restart and ensure-running, and the create's
lack of any bound. Archive, remove and update keep that ADR's fixed 5
minutes: they are not power operations, and 26-12-10-861 took proxy pushes
off the power lock.

A pool agent from before the stream answers as today. The server keeps
today's fixed bounds for it, and an unbounded create, until the pool moves
onto the current agent.

### 6. Where a stall is recorded

**A stalled create** leaves its generation unobserved, as
`retryPoolComingBack` does for a pool coming back. The reconciler records
the pool's message as `ErrorMessage` with a new `ErrorReason`, `stalled`,
keeps `State` as it was, and returns the error so the engine retries with
backoff. A retry's create finds whatever the stalled one left and carries on
from it, as a create resumes today. The first create that succeeds
converges the generation and clears the message, as success clears every
recorded failure. In #2441 that is the retry after the pool finished the
placement: the box reads `ready` and `running`, with nothing to repair.

A create whose generation has stalled for 2 hours since its first attempt,
with its box never reported running in that time, is settled `failed` with
the last stall's message. That is the box that never came to life, the one
legitimate dead `failed`. The start of the wait is recorded per generation,
as `PoolWaitSince` is.

**A stalled power operation outside a create** writes no lifecycle state,
as before. The pool agent reports it on the runtime axis: the state report
gains `powerOperation`, the operation in flight or the last one that
stalled, with its kind, its step, when it began, when its signals last moved
and its outcome. `Store.ApplySandboxStateReports` is its only writer, as it
is `runtime_state`'s (ADR 0034 §2). The pool agent sends a change of step or
outcome at once and the time of the last movement at most every 30 seconds.
A stall stays on the row until the next power operation on the box begins.

Neither record changes `runtime_state`. The pool keeps watching the box as it
does now. Its complete sync, and the state read after a stall (§4), report
what the machine is, so a box that came up after its start stalled reads
`running`, and one that went down cleanly reads `stopped`.

The caller of a stalled operation gets the answer it gets today for a pool
that did not answer: an explicit start or restart is told to try again
shortly, a wake keeps its wake, and an action's ensure-running is waited out
by the attach wait. The message says the pool stopped seeing progress and
keeps watching the box.

### 7. A stall is a warning, not an error

`Sandbox.DisplayState()` treats a recorded `ErrorReason` of `stalled` as no
failure. The row composes from the existence and runtime axes as it would
without one: a stalled first create reads `starting`, or `running` once its
box runs. Its message is the warning ADR 26-11-07-519 §2 shows beside a
running box, and the console shows it the same way beside `starting` and
`stopped`. A stalled `powerOperation` is shown the same way, and changes no
display state.

This amends 26-11-07-519 §1's last row, "Any other recorded reconcile
failure: `error`", to exclude `stalled`, and its event snapshot (§3) carries
the stalled `powerOperation`'s message as it carries `errorMessage`.

It amends 0034 §7's account of `ErrorMessage` ("the error from the
generation in `ObservedGeneration`"). The field already holds the error of
an unobserved generation on the `ErrPoolAgentUnsupported` path. It now says
so: while the generation is unobserved, `ErrorMessage` is the reconciler's
latest reason it has not converged, told apart by `ErrorReason`. The
reconciler is still its only writer.

### 8. Repair on use still keys on `failed`

ADR 26-10-12-711 §§3 and 4 is unchanged. A stalled create leaves its generation
unobserved, which that ADR's third case already answers: "a rebuild is
already in flight. Wait." An action on such a box waits under the attach
wait's stall budget, and repairs nothing. A stalled power operation outside
a create records no failure, so it triggers no repair either. Only a box
settled `failed` (§1's definite answers, or §6's 2 hours without coming up)
is repaired on use.

## Alternatives rejected

- **The progress deadline in the server.** The server would need every
  signal of §3 forwarded to it as it moves, which is a report channel per
  step, to make a decision the pool agent can make with what it already
  holds. The server's expiry also cannot cancel a driver call: the agent
  has to act on it anyway.
- **A progress deadline in both.** Two clocks that read different signals
  disagree. The server's would cut an operation the agent sees moving, which
  is the #2441 failure again. The server judges what it can see, the pool
  answering, and leaves progress to the agent.
- **Raise the fixed bounds.** Archil already needs more than 10 minutes for
  some stops (#2441), and #2319 held the lock for 15 minutes with nothing
  moving. A bound long enough for the first holds the second for as long.
  ADR 26-11-07-306 rejected the same for the same reason.
- **`stalled` as a value of `State`.** `State` is existence, and a stall
  outside a create says nothing about existence. 26-11-07-519 rejected a
  `running_with_error` state for the reason that holds here: another value
  every client has to special-case, when a message beside the state says it.
- **Let a report of `running` or `stopped` clear a settled failure**
  (#2441's option a). 26-11-07-519 rejected a second writer of the
  reconciler's verdict, and that holds. Not settling an unknown outcome in
  the first place (#2441's option b) removes the need.
- **Classify every unclassified error as stalled.** A new error shape would
  then be retried with backoff for 2 hours before anyone saw it fail.
  Classifying at the source keeps today's behaviour for errors nobody has
  looked at, and makes the stalled list explicit.
- **The server judges liveness from the control-plane channel's
  heartbeat.** In #2085 the edge answered other requests while particular
  calls hung. Only a frame on the call itself shows that call is answered.
- **Accept the operation and return at once, with the outcome read from
  state reports.** It would free the server's slot sooner. It also changes
  who owns an operation past its request, which is #2446's question, and
  needs an operation ID and reattach. The stream in §5 leaves room for
  both: its frames can carry an ID, and a reattach can answer with the
  same stream.

## Consequences

- A slow step that keeps moving is no longer cut. An archil stop that takes
  12 minutes with its provider state moving succeeds.
- A step with nothing moving lets go of the power lock after 5 minutes, or
  15 for a step with nothing to watch. #2319's start would have stalled at
  about 5 minutes, and the box's updates would have gone through after it.
- A box whose create stalled and then came up reads `ready`/`running` on the
  next retry without a repair. The two boxes of #2441 settled `failed` before
  this change have no `stalled` reason and are not reclassified: they are
  repaired by hand.
- A box that never comes up is `failed` after 2 hours, not after the first
  error. A user waiting on a first `run` against a provider that is down sees
  `starting` with a warning for that long, unless the provider answers a
  definite failure first.
- A `sandboxPower` or `sandbox` reconcile slot is held for as long as an
  operation keeps moving, up to 2 hours, where today it is at most 30
  minutes for a start. A slot held behind a pool that stops answering is
  freed after 2 minutes instead of 5 or 30.
- Each power call's response is a stream. Edges and transports between the
  server and a pool must pass a chunked response through as it is written.

## Open, for implementation

- The frame's encoding, and whether the outcome frame reuses the error
  types the agent answers today (`call-budget-spent`, ADR 26-12-05-248 §3).
- The name and place of the per-pool override of §2's three bounds.
- The step list, which follows `placeStep` if PR #2420 lands first, and
  which signal each existing step can read on each driver. A signal §3 names
  that a driver cannot give is left out for that driver, and the step falls
  back to whichever signals remain, or to the opaque window.
- How the guest's CPU and disk counters reach a heartbeat from an agent
  that predates them. Without them, the heartbeat counts only when its step
  or progress changed.
- The disco-vm change for a finer provider status (§3).

## Deferred

- **An operation that outlives its request, and reattach** (#2446). This ADR
  keeps the request's end as the operation's end. Revisit with #2446.
- **A diagnostic snapshot on a stall** (#2445). `powerOperation` (§6) is
  what it attaches to.
- **Shorter windows.** 5 minutes is long for a Docker pool's steps, which
  take seconds. Revisit per pool once the stalls are measured, using the
  override in §2.
