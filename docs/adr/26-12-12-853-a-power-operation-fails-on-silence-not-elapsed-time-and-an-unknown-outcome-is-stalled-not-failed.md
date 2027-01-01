# 26-12-12-853 — A power operation ends on silence, not elapsed time, and an unknown outcome is stalled, not failed

- **Status**: Accepted.
  Amends [0034](0034-sandbox-state-and-runtime-state-are-separate-fields.md)
  §7, "a reported error is not recorded", for a power operation's step and
  message on the state report (§5).
  §5 amended by [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md):
  what orders the power operation reports is kept in
  `sandbox_state_watermarks`, not in the `sandboxes` row.
- **Date**: 2026-12-12
  Accepted by merging #2447, 2026-12-16
- **Issue**: [#2444](https://github.com/discobox-ai/discobox/issues/2444)
- **Scope**: the rule and the stalled outcome. Which signal each step
  watches on each driver is #2476. How the power lock is released when a step
  stalls is #2477. Both are to be decided in ADRs of their own (owner,
  2026-12-14, on #2444).
- **Relates to**:
  26-12-12-825 (Proposed in #2451, not yet merged), which lets an operation
  outlive the server's wait, has a retry join it, and answers
  `operation-running` to a wait that ends first (§6).
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  and [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md),
  the server's bounds on its calls to a pool, which are not changed.
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  and [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md),
  which are not changed.
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3 and 4, repair on use, which is not changed.
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md),
  which is not changed.
  [26-11-07-306](26-11-07-306-initial-pool-bootstrap-waits-on-work-evidence.md)
  §2, a pool's bootstrap judged by a silence budget renewed by work
  evidence, with a fixed deadline for an operation that cannot report
  movement, whose shape this takes. PR #2420, merged as `3dd31b2bd`, the
  bounds on a start's placement, whose apply and imported-tree copy are this
  rule's first silence windows, with its 2-hour ceiling (§2).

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
  out. An explicit start, a restart and an action's ensure-running also
  carry the attach wait's own deadline (`service.go:1290-1294`; only a stop
  and a suspend skip it), 2 minutes since its progress mark last moved
  (`server/internal/resources/sandboxes/attach_wait.go:42`), which is then
  the budget sent.
- **Inside the pool agent.** `machineStartTimeout`, 10 minutes
  (`pool-agent/sandboxruntime/machinepower.go:29`), is handed to the driver
  as `engine.StartOptions.Timeout`. `sandboxAgentReadyTimeout` is 5 minutes
  (`power.go:787`), `stopAgentTimeout` 3 minutes (`machine.go:1867`), and
  archil's own wait for a machine to stop, 10 minutes, is inside disco-vm
  (ADR 26-12-09-772 §4). Its "did not stop within 10m0s and may still be
  running" is a plain string.
- **The power lock.** A holder that keeps it past `powerHoldWarnAfter`, 5
  minutes (`pool-agent/sandboxruntime/powerlock.go:125`), is logged every 5
  minutes and cut by nothing.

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
  - a sandbox agent that never answered within its window, as
    `errAgentNeverUp` is today, once ADR 26-11-03-986 §6's fresh remake has
    been tried where it applies;
  - a terminal status the provider reports as such: failed, terminated,
    deleted. A machine driver reports none today, so until one does, a
    machine's state read never answers failed;
  - a driver error that refuses the request: `machine.ErrUnsupported`, a
    provider's 4xx other than 408 and 429, once a driver reports its
    status (#2476), a bad snapshot. Archil exposes no status for any 4xx
    today (vm `archil/api.go:53-72`);
  - the refusals that answer what the box is, not how it is doing:
    `ErrNoContainer`, `ErrArchived`, an image that is not available, a
    harness fence, a recorded `GuestRepairNeeded`.
- **Stalled.** The outcome is not known. The pool agent answers it for:
  - a step whose window or ceiling ran out (§2), other
    than the sandbox agent's wait above;
  - a call to the provider's API that timed out or failed in transport,
    such as #2319's `archil: GET /api/sandboxes … context deadline exceeded`,
    and the driver errors whose outcome disco-vm says is not known:
    `machine.ErrUnavailable` (HTTP 502, 503 and 504, "may have been done in
    part"), boxd's gRPC `Unavailable` and `DeadlineExceeded`, read through
    the sentinels as the server already reads them
    (`server/providers/discovm/poolmachine.go:1158-1183`), and
    `machine.ErrUnreachable` for a guest operation (vm
    `pkg/machine/machine.go:104`), which that reading doesn't cover;
  - a provider's 408 or 429, once a driver reports them apart. A
    rate-limited request wasn't done, but it is not refused either:
    stalled's handling, a retry with backoff, is the right one, and failed
    would settle a create at once. Today archil returns them as an
    unexported error with no sentinel (vm `archil/api.go:53-80`), which the
    agent can read only from its string, and it doesn't match strings. The
    disco-vm sentinel this needs, and what boxd's gRPC codes map to, are on
    #2476's list. Until then a 408 or 429 is a 4xx that nothing classifies,
    and stays failed;
  - a stop whose driver call failed, unless the error is one of the
    refusals above, whatever a state read then says. Archil folds a sandbox
    stuck in `stopping`, and every status but running and paused, into
    stopped (vm `archil.go:801-816`), so on archil a read
    of stopped proves nothing. boxd and hcs are treated the same until #2476
    names a driver whose read reports stopped only for a stopped machine. On
    such a driver, and for a Docker container, whose state is the daemon's,
    a failed stop whose machine then reads stopped succeeded. The agent
    doesn't match disco-vm's "may still be running" string;
  - a guest that stopped answering;
  - `machine.ErrExists`, which ADR 26-12-09-772 §2 answers by removing the
    machine for the next create to make;
  - an operation its request's end actually cut: a stop or removal
    abandoned under 430 §1, and, until ADR 825 is implemented, any other
    operation but a create, whose stall is the reconciler's (§4), and not the parts that already run on past their request:
    the resume, and a start's wait for its sandbox agent and the delivery of
    its config after the boot (`finishBoot`, `pool-agent/sandboxruntime/power.go:873-906`).
    A request that ends during those cuts nothing. Its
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
with no such signal has a **fixed window**, which nothing renews. A step
with a silence window also has a **ceiling**.

| Bound | Default | Applies to |
| --- | --- | --- |
| Silence window | 5 minutes | A step with a signal that moves. |
| Fixed window | the step's bound today | Every other step. |
| Ceiling | 2 hours | A step with a silence window, however its signal moves. It catches a signal that keeps moving without real progress, such as a heartbeat a box can echo. A step with a fixed window needs none, and no operation gets an overall cut it doesn't have today: a create and a Docker pull keep no bound of their own until #2476 gives their steps one, as ADR 825 §4 also has it. |

Each window, and the ceiling, can be overridden per pool, since how slow is
normal depends on the provider. The pool agent alone sees the signals, the
guest's and the bytes it copies, so it alone keeps these deadlines.

What moves a silence window is work evidence, as ADR 26-11-07-306 §2 defines
it: a value that changed, counted once. A repeated value is not movement: a
log line, a held phase, a retry, or a health probe that answers the same way.
A counter that resets does not count. A failed or unknown state read is never
movement.

**Which step watches which signal, on which driver, is #2476's.** Until that
ADR is accepted, every step keeps the bound it has today as its fixed
window, and the only silence windows are the ones PR #2420 (merged as
`3dd31b2bd`) already has, with its 2-hour ceiling (`placeApplyCeiling`): the
apply, and the imported tree's copy, counted in bytes. The apply's window is
renewed by any output, which the rule above wouldn't count. That is the
interim exception, until #2476 decides the apply's signal. So this ADR
changes what an expiry means (stalled, §1), not when one happens, and adds
no bound.

**What a stalled step does with the power lock is #2477's.** Until that ADR
is accepted, a stalled step returns as a failed one does today, and lets go
of the lock when it returns, and ADR 26-12-02-430 applies unchanged.

Suspend, and the freeze inside a power-down, keep `machineFreezeTimeout` as
today, and are not under this ADR.

### 3. The server reads a stall as its own sentinel

The provider maps `operation-stalled` to a new sentinel,
`sandbox.ErrPoolOperationStalled`, before it maps any other 503 to
`ErrPoolNotReachable` (`server/providers/poolruntime/agent_client.go:1425`).
It doesn't wrap `ErrPoolNotReachable`: the pool answered, so nothing that
waits for a pool to come back online runs. Each site that handles
`ErrPoolNotReachable` handles it as stated:

| Site | On `ErrPoolOperationStalled` |
| --- | --- |
| A create (`reconciler.go:341-346`) | §4: unsettled, recorded, retried with backoff |
| A teardown (`teardownNotAnswered`, `archive.go:165`) | not answered, as for a pool that didn't answer, and recorded (§4) |
| A wake (`power_reconcile.go:281-310`) | spends its wake, as ADR 26-11-15-829 §1 spends it on any start the pool answered. The stall is on `powerOperations` (§5), and the box's next use starts it. Keeping the wake would retry a start that stalls every time, for ever |
| Start on use (`use.go:64`) and an explicit start or restart (`runtimeRefusal`, `service.go:1322`) | "try again shortly", with the stall's message |
| A request-run repair or harness change (`waitingOnPool`, `service.go:1161-1180`) | 409, saying it goes on in the background, with the stall's message |
| The attach wait (`attach_wait.go:261`, `:271`), and the gate that decides whether an action's wait goes on (`sandboxCanBecomeReachable`, `attach_wait.go:422-438`) | the gate accepts it, as it accepts `ErrPoolNotReachable`, so an action's wait goes on, for at most `sandboxPoolHostWaitCeiling` (5 minutes) from its first stalled answer, a clock of its own that no answer or progress renews, then ends with the stall's message. Each pass's start publishes a phase (`publishSandboxPhase`, `pool-agent/sandboxruntime/machinepower.go:614`) that moves the progress the stall budget reads, so the budget can't bound this wait, for the reason `sandboxPoolHostWaitCeiling` gives (`attach_wait.go:52-62`). The wait reports the stall's message, not "waiting for the pool to come online", and asks again no sooner than every 10 seconds |

A server from before this ADR maps `operation-stalled` to
`ErrPoolNotReachable`. It then treats a stalled teardown as not answered,
which is right. It settles a stalled create `failed`, as it settles any
answered create error today. A server replaces its pools' agents with its
own version, so this lasts as long as a pool runs a newer agent than its
server.

### 4. Where the reconciler records a stall

Three new columns:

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
servers share one database through a rolling upgrade. `DisplayState` doesn't
read the columns, so a first create reads `starting`, and an archive asked
for meanwhile reads `archiving`. The columns join `sandboxEventColumns` and
`sandboxOmittedColumns` (`server/internal/store/sandbox_events.go:164-168`,
`sandboxes.go:571`), and their writers note the sandbox, so a stall's message
appearing or clearing makes a `sandbox.updated` event.

**A stalled create** leaves its generation unobserved, or for an observed
generation's rebuild, unsettled. It records the stall, keeps `State` and
`ErrorMessage` as they were, and returns the error, so the engine retries with
backoff. The retry runs a fresh create, and where the stall left a
`machine-create-begun` mark, ADR 26-12-09-772 applies. The first create that
succeeds converges the generation.

**A stalled teardown** (the stop of a repair or an archive) is read as not
answered and records the stall the same way. The box stays `repairing` or
`archiving`, and the engine retries. A delete retries on any error, as today,
and records the stall's message as its `DeleteError`.

**The 2-hour settle.** A create or teardown whose generation still stalls 2
hours after `stalled_since`, the length of the pool's ceiling (§2), is settled
as an answered error would be: a create or repair `failed`, an archive
`failed`, with the last stall's message. That is the box that never came to
life, and the teardown that never took. "Came up" means the generation's
create succeeded. A runtime report doesn't count: a rebuild's old machine can
run throughout, and a machine reads `running` before its placement is done.
The pool-wait clock (`createPoolWaitCap`, 30 minutes, for a pool that is
coming back) and this clock are separate. Neither resets the other, and
whichever runs out first settles the generation.

### 5. Where the pool reports a power operation

A power operation in flight or stalled is reported on the state report
batch, in a new list of its own, `powerOperations`, one record per sandbox:
its kind, its step, when it began, when its signals last
moved, its outcome (`running` or `stalled`) and its message. The message is
set only for a stalled outcome; a running operation's step is in its step
field. A create is reported while it is in flight. Its record clears when it
ends, stalled or not, and its request's end doesn't make it stalled, since a
create's stall is the reconciler's (§4). Any other operation its request's
end cut (§1) is reported `stalled`, with a message naming the step it was
cut at. Under 825, one that outlives its caller's wait
stays `running` until it ends. It is stored in a new column,
`power_operation`. `Store.ApplySandboxStateReports` is its only writer, as it
is `runtime_state`'s (0034 §2).

- **Its own carrier.** `powerOperations` sits on
  `ReportPoolSandboxStatesBody` beside `states` and `unread`, keyed by
  sandbox, and carries no runtime state. `PoolSandboxState` requires a
  state (`api/openapi/server.yaml:8154-8156`), and the store writes
  `runtime_state` and its side effects from every state it accepts
  (`sandbox_state_reports.go:163-221`), so a record can't ride on it. From
  `powerOperations` the store writes `power_operation` and nothing else.
  The pool agent holds at most one record per sandbox. On a complete sync
  the list is every record the agent holds, whatever `states` and `unread`
  say of the box, so a sandbox absent from it holds none and the store
  clears its column. The agent leaves the list out when it holds no
  record, as it does `unread`, and a complete sync without it means none.
  A box left out of `states` is not gone from this list, and an `Unread`
  box's record is set and cleared like any other: a record
  is the agent's own, not an observation of the machine. A create in
  flight before its container or machine is listed (a Docker create still
  pulling, a machine create whose instance doesn't exist yet,
  `machine.go:614-617`) is reported here all the same.
  A delta carries the records that changed, a dropped one as an entry with
  no operation.
- **A lost delta.** A state delta is best-effort and a failed post is
  dropped (`statereport.go:103-105`). A record is not. Each sandbox's
  record has a change count, which every change to it raises. The agent
  keeps a re-send set of sandboxes, each with the count it must see
  accepted. A sandbox leaves the set only when a post that carried its
  record at that count or a later one is accepted. A post built before the
  change, a progress post, or a delta of `states` alone takes nothing out
  of it, as `pool-agent/REVIEW.md` "A tick's list does not undo a newer
  start or stop" has it for the state list. Every 10 seconds, on a ticker
  of its own that reads nothing from the provider, the agent sends the
  set's current records again, as a delta, until each is accepted. Both
  runtimes gain that ticker. Neither sends the set from a loop that lists
  the provider first: the machine runtime's state poll starts each pass
  with `readSandboxes` (`machine.go:2623`), which a hung provider holds
  for minutes, and the Docker runtime has only its 60-second sync and its
  event stream (`statereport.go:291`). Neither waits for the
  complete sync, which neither runtime sends while its listing fails
  (`machine.go:2623-2627`, `statereport.go:298-305`), and a provider
  outage is when stalls come.
- **Ordering.** `power_operation` has a watermark of its own, in three new
  columns, `power_operation_report_boot`, `power_operation_report_seq` and
  `power_operation_reported_at`, compared by `acceptSandboxStateReport`'s
  rule: sequence within one boot, time across boots. Every accepted batch
  that covers the sandbox stamps it, whether or not the record changed, as
  every accepted report stamps `runtime_state`'s
  (`sandbox_state_reports.go:167-171`). A complete sync covers every
  sandbox of the pool, and a delta covers the sandboxes in its
  `powerOperations`. A batch that clears the record stamps it too, so a
  delayed delta can't bring back a record a later batch dropped or left
  unchanged. It is apart from `runtime_state`'s, since a delta can carry
  either list alone.
- **The store's pass.** A delta's rows are the union of the sandboxes in
  `states` and in `powerOperations`, read and locked together in one ID
  order (`listSandboxesForStateReport`). The list's pass skips a box whose
  desired state is archived, as the states pass does
  (`sandbox_state_reports.go:120-139`). Only the archived put-down below
  clears such a box's record, so the batch's result doesn't depend on
  which pass runs first.
- **Sending.** The agent sends a change of step or outcome at once, and the
  time of the last movement at most every 30 seconds, each as a delta that
  carries only `powerOperations`.
- **Clearing.** An operation's end drops its in-flight record: a succeeded
  or failed operation leaves none. A stall stays until the next power
  operation on the box ends, or until the agent, which keeps watching the
  box, sees what the stalled operation was for, and drops it. For a start,
  restart, ensure-running or resume, that is the sandbox agent answering the
  pool's status poll, not `running`, which a machine reads before its
  placement is done. For a stop, it is the machine read stopped, on a driver
  whose read can say so (§1). No outcome clears: dropping the record is the
  clearing, and the next report carries its absence.
- **Across a restart.** The agent keeps a stall record on the pool host,
  beside its other per-sandbox records, and a restarted agent reads it back
  and reports it, so a stall outlives the restart that every server upgrade
  makes. An in-flight record isn't kept: on a restart the operation ended
  with the agent. The re-send set is in memory and a restart loses it, so
  a restarted agent seeds it with every sandbox whose tree is on the host,
  each with its read-back stall or with no operation. That is a local
  read, with no provider call, so a restart during a provider outage
  reports the read-back stalls, and clears the dead process's `running`
  records, without waiting for a complete sync.
- **Across a handover.** Only the active agent reports (`pool-agent/DESIGN.md`
  "Handing Over"). A draining agent's state loop ends with `untilDrained`
  (`pool-agent/agent.go:723`), but it finishes the operations it accepted,
  for up to `DrainBound`. Those operations are not reported: the active
  agent's first complete sync lists no record for them, so the column is
  cleared while one may still run. A stall the draining agent hits is
  written to the host and reported by the next agent that starts and reads
  it back. Reporting them is deferred (Deferred, "An operation's outcome
  across a handover"); it hits every archil agent upgrade made while an
  operation is in flight.
- **Reading.** `RuntimeMessage` serves a stall's message after every other
  message, so the box shows it with its display state unchanged. Past the
  archive intent it isn't served, and the event's `errorMessage`, which is
  `RuntimeMessage` (`sandbox_events.go:464`), doesn't carry it either, as no
  other observation is past that point (`store/REVIEW.md`). The complete
  sync's put-down of an archived box (`sandbox_state_reports.go:120-138`)
  clears `power_operation` with `runtime_state`, and its gate, today
  `sandbox.RuntimeState != ""` (`:121`), widens to a box that holds only a
  record, so an unarchive doesn't bring an old stall back.
- **Events.** `power_operation` joins `sandboxEventColumns`. It and its
  three watermark columns join `observedSandboxColumns`
  (`server/internal/store/sandboxes.go:485-490`), and with them
  `sandboxOmittedColumns`, so a slow load-modify-save never writes an
  older record or watermark back. The event gains
  `powerOperation` with its kind, outcome and message only, so a change of
  step or of the last-movement time changes nothing the event compares and
  makes no event, as a provisioning phase makes none today. A change of
  kind, outcome or message makes a `sandbox.updated` event, so a second
  stall with its own message makes one. The field is dropped past the
  archive intent, as `store/REVIEW.md` requires of every observation.
- **A stall held while a new operation runs.** The stalled record stands
  whole, every field the old operation's, until the new operation ends.
  Then the new operation's end decides it: none if it succeeded or failed,
  its own stalled record if it stalled, unless it is a create, which leaves
  none (its stall is the reconciler's, §4). If the agent drops the stall by
  observation first, the new operation's `running` record takes its place.
  So an action wait that asks again every 10 seconds doesn't flip the
  outcome between `running` and `stalled`, and the box reads the earlier
  stall while a retry runs, even under 825, where that retry's own outcome
  stays `running` until it ends.
- **The box's words.** A step's detail that comes from the box, such as the
  apply's heartbeat naming its step, is bounded to 256 bytes and escaped, and
  shown as the box's word, as ADR 26-11-24-336 §6 has it for `progress`.
- **Compatibility.** `ReportPoolSandboxStatesBody` admits no unknown field
  (`api/openapi/server.yaml:7750-7751`), so a server from before this ADR
  refuses a batch that carries the list, and the agent drops a refused batch.
  Since the list is left out when the agent holds no record, only a batch
  that carries one is refused. That is not brief: a stall record lasts
  until the box's next operation ends and outlives restarts, and every
  complete sync carries it, so one refused record refuses the pool's
  complete syncs, and its runtime state stops healing, for as long as the
  record is held. The owner kept records on the complete sync (2026-12-14,
  on #2447), so a record must not be refused for its values:
  - `kind` and `step` are plain strings, not enums. The server stores and
    shows them and never branches on them, so #2476's new steps and a new
    kind need no staging.
  - `outcome` is a closed enum, `running` or `stalled`. A new value, such
    as one #2477 may add, goes through the same staging as the field: the
    server accepts it one release before agents send it.
  - `kind`, `step` and `message` each have a `maxLength` in the schema,
    and the agent truncates each to it before it sends, as it bounds the
    box's words above.
  The server accepts `powerOperations` one release before pool agents send
  it, the agent's change landing in the release after the server's. A
  rolling upgrade or rollback across the two must pass through the accepting
  release, since a server from before it refuses the sending agents' whole
  batch and that pool's reports stop until its agent is replaced:
  `server/DESIGN.md` "Several Servers on One Database", which allows one
  between any two releases that both lease, says so in the implementing
  change. That change also updates the body's `complete` description
  (`server.yaml:7768`), which names only the reports and `unread`, and
  `progress`'s "describes `states` only" (`:7787`).

This amends 0034 §7, which removed `PoolSandboxState.error` and decided that
a reported error is not recorded. That error claimed to say why a sandbox
failed, which a pool agent could not know. A `powerOperations` record's
message says only why the pool stopped waiting on a step, which only the pool agent
knows. It doesn't write `ErrorMessage`, `State` or `ErrorReason`, and it
settles nothing.

None of these records changes `runtime_state`: they come on their own list,
which the store reads for `power_operation` alone. The pool keeps watching the
box as it does now. Its complete sync reports what the machine is, so a box
that came up after its start stalled reads `running`, and one that went down
cleanly reads `stopped`.

### 6. The server's bounds stay; ADR 26-12-12-825 lets the operation outlive them

The server's bounds on its calls to a pool agent (26-12-05-248 §1: 5 minutes,
30 minutes for a call that can start, none for the create), the attach
wait's deadline, and the budget sent (248 §3) are not changed. Under ADR
26-12-12-825 they bound how long a call waits, not how long a start,
restart, ensure-running or create runs. A call whose wait ends while the
operation runs is answered `operation-running` (825 §3), and its retry joins
the operation. That operation is bounded by its steps' windows (§2).
A call queued on the power lock ends with its request, as today, so nothing
it would have done runs later and lands out of order.

A stop is outside 825. Its call keeps the 5-minute budget, and the request's
end still ends it. Whether a teardown's stop window ends inside that budget,
so that its stall is answered as a stall and not as `call-budget-spent`, is
#2476's. Until then a teardown cut at its budget is not answered, as today,
and records no stall.

Until 825 is implemented, the request's end ends every operation but the
parts §1 names that run on past it. An explicit start, a restart and an
action's ensure-running are then cut at the attach wait's deadline, and only
a wake's start runs to 30 minutes. From the
release whose agents send `powerOperations` (§5), such a cut is reported there
as stalled, and the row records nothing else, except while a start's
detached parts run on (§1). Before that release a cut is recorded nowhere, as
today. The create carries no budget, so its bound is its steps' windows.

### 7. Repair on use still keys on `failed`

ADR 26-10-12-711 §§3 and 4 are unchanged. A stalled create leaves its
generation unobserved, which that ADR's third case already answers: "a
rebuild is already in flight. Wait." An action on such a box waits under the
attach wait's stall budget and repairs nothing. A stalled power operation
outside a create records no failure, so it triggers no repair either. Only a
box settled `failed` is repaired on use: a failed outcome (§1), or the
2-hour settle (§4).

## Alternatives rejected

- **The deadline in the server.** The server would need every signal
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
- **Decide the signals and the lock release here.** Four review rounds on
  #2447 showed each needs its own reasoning per driver: archil's state read
  can't move before a machine runs, systemd's job count moves for a
  crash-looping agent, an abandoned start can land under a finished archive.
  The owner split them out (2026-12-14) so the rule and the outcome can land
  for #2448 and #2451. What the rounds found is recorded in #2476 and #2477.
- **Raise the fixed bounds.** Archil already needs more than 10 minutes for
  some stops (#2441), and #2319 held the lock for 15 minutes with nothing
  moving. A bound long enough for the first lets the second hang as long.
  The per-pool override is where a slow provider gets more.
- **`stalled` as a value of `State`, or in `ErrorMessage` with a reason.**
  `State` is existence, and a stall says nothing about existence.
  26-11-07-519 rejected a `running_with_error` state for the reason that
  holds here. In `ErrorMessage`, every reader of it (display and archive
  precedence, repair) would have to learn an exception.
- **Reuse `TeardownError` for a stalled create.** It writes nothing for an
  observed generation, and renaming its column breaks the older server in a
  rolling upgrade.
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
- **Records in a post of their own, with their own `complete` flag**, as
  progress is (`pool-agent/agent.go:796-810`). A refused list would then
  lose only records, never states. But it is a second sync with its own
  ordering against the states batch, and §5's Compatibility keeps a record
  from being refused for its values. The owner kept records on the
  complete sync (2026-12-14, on #2447).
- **Classify every unclassified error as stalled.** A new error shape would
  be retried for 2 hours before anyone saw it fail. Classifying at the
  source keeps today's behaviour for errors nobody has looked at.

## Consequences

- A step's expiry, and an error whose outcome is unknown, no longer settle a
  box `failed`. A box whose create stalled and then came up converges on the
  next retry without a repair. That is #2441's case. The two boxes of #2441
  already settled `failed` have no stall recorded and are not reclassified
  here.
- When a step expires doesn't change until #2476: every step keeps today's
  bound. Nor does how long a stalled step holds the power lock until #2477.
  #2319's hang is therefore not shortened by this ADR alone.
- A box that never comes up settles `failed` at the earliest 2 hours after
  its first stall, which can be up to 2 hours after its create began. Until
  then it reads `starting`, with the stall's message. The same holds for an
  archive or repair whose stop keeps stalling.
- A create on archil that stalls while it makes the machine is retried, with
  the engine's backoff, and each retry removes and makes the machine again
  (772), for up to 2 hours. Today it settles `failed` after one attempt. A
  pool whose provider is down for longer than its creates can wait lowers
  the ceiling, and with it the settle, through §2's override.
- A create's reconcile slot is held for as long as its create runs, as
  today, since the create has no server bound and this ADR adds none. With
  825 a retry joins it rather than running it again. One slow pool can fill
  the `sandbox` slots for that long (248's Deferred per-pool cap).
- An apply that keeps writing output can run for up to 2 hours, as it can
  since #2420.
  Credential and policy updates that still take the power lock wait behind
  it for that long, and a box that echoes the heartbeat can cause that.

## Open, for implementation

- The name and place of the per-pool override of §2's windows and ceiling.
- Whether a draining agent waits for an abandoned stop or removal. Today it
  doesn't, which is unchanged here.

## Deferred

- **Which signal or fixed window each step uses, per driver** (#2476),
  including a teardown's step under its call budget, the Docker runtime's
  windows, and the disco-vm changes they need.
- **Releasing the power lock when a step stalls** (#2477), including which
  calls may be abandoned and what a later holder does while one is in
  flight.
- **Suspend and the freeze in a power-down.** They keep
  `machineFreezeTimeout`. ADR 825 leaves them out too. Revisit when one is
  seen hanging past it.
- **An operation's outcome across a handover.** 825 §7 defers it. Here,
  the draining agent's records are not reported (§5, "Across a
  handover"). Building each complete sync's list from the records on the
  host, written under the box's power lock with an in-flight mark, would
  report them. Revisit when 825 §7's deferral is taken up, or when a
  handover's hidden stall is seen (owner, 2026-12-14, on #2447).
- **A diagnostic snapshot on a stall** (#2445). `powerOperations` (§5) is
  what it attaches to.
