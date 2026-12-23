# 26-12-22-393 — A resumed machine whose agent never answers is stopped, and a frozen one is never dialed

- **Status**: Proposed
- **Date**: 2026-12-22
- **Issue**: [#2777](https://github.com/discobox-ai/discobox/issues/2777)
- **Narrows**: [26-12-07-469](26-12-07-469-a-running-box-can-have-an-unreachable-agent.md),
  which leaves every repair of a box with an unreachable agent to a person.
  The pool now stops or restarts a machine by itself when the machine runs
  after the pool or its provider paused it, or after a pause that failed, and
  its agent has not answered since. Every other unreachable agent keeps that
  ADR's rule.
- **Amends**: [26-11-21-395](26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)
  §§3 to 5, on when a freeze has succeeded, how a frozen machine that runs
  again is reported, and what happens when its agent is silent.
  [26-12-19-095](26-12-19-095-a-start-for-a-machine-the-pool-powered-down-hands-over-its-wakes-whatever-state-it-finds.md)
  §§1 and 3: the state poll no longer resumes a paused machine that the pool
  powered down, and a confirmed power-down no longer returns an error.
  [26-12-12-853](26-12-12-853-a-power-operation-fails-on-silence-not-elapsed-time-and-an-unknown-outcome-is-stalled-not-failed.md)
  §1: a confirmed power-down whose stop fails is answered as done, not as
  stalled or failed, because the pool finishes it.
- **Preserves**: [26-12-09-943](26-12-09-943-a-box-that-asked-to-power-down-is-put-down-without-its-agent.md),
  and the rest of 26-12-19-095, which decides what a start hands over.

## Context

On 2026-12-22 a box on an Archil pool asked to sleep, with no wake. The pool
asked Archil to pause its machine. The request ended with an error at the
pool's 60 second limit. The pool then read the machine's state, which said
paused, and recorded the machine as frozen. Seventy-four seconds later the
machine was running again, and its sandbox agent never answered. The box read
`degraded` from then on, and `discobox exec` into it hung.

The code at `8355821e9` allows this in four places.

**Nothing acts on a silent agent after a resume.** The state poll finds the
machine running and calls `settleFrozen`
(`pool-agent/sandboxruntime/machinepower.go`). That function reports the box
`running`, sends the agent its runtime-config document and the news that it
resumed, and clears the freeze record even when both calls fail. After that,
the box looks like any running box:

- The status poll reports the agent unreachable, and does nothing else.
- Requests are proxied to the silent agent, because the pool last saw the
  machine running (`answersRunning`).
- The pool refuses to power the box down without its agent's confirmation,
  because 26-12-09-943 §2 requires a run the pool thawed to answer once first.

**A failed pause can be recorded as a freeze.** When `engine.Pause` returns an
error, `freezeLocked` reads the machine's state and accepts `paused` as a
finished freeze. The archil driver reports Archil's `pausing` status as paused
too (`State`, `pkg/machine/archil/archil.go` in discobox-ai/vm). Archil can
abandon a pause, which takes the sandbox from `pausing` back to `running`.
The driver's documentation records this from 2026-12-19. So the state read
can't tell a finished pause from one Archil is about to abandon. #2618 records
another box with the same log line, whose machine ran again 34 seconds later.

disco-vm commit `525aa4f` (discobox-ai/vm#389) makes `Pause` fail as soon as
Archil abandons a pause. The pool agent at `8355821e9` pins `9428a393aaf6`,
which is older. A newer pin is not enough by itself. A pause can still be
`pausing` when the 60 seconds end, and the state read would still accept it.

**The pool can wake a machine it froze.** Archil resumes a paused sandbox for
any request that carries its port token. `SandboxDialer`
(`pool-agent/sandboxruntime/machine.go`) adds that token to each request and
never reads the freeze record. The triage tests on #2777 connect to a frozen
machine with a dialer taken before the freeze and with one taken after it.

**The freeze record can be gone when the machine runs again.** `settleFrozen`
clears it when the machine reads stopped, and archil reads a pending or
resuming sandbox as stopped. A provider's own pause never writes one.

We don't know what woke the box. An abandoned pause fits the log best, and no
caller was found that would dial 74 seconds after a freeze. This ADR closes
both of those paths. It also covers a resume by Archil for a reason the pool
never learns.

## Decision

### 1. The pool records where it is taking a box

The pool keeps a record on disk of where its last power operation was taking a
box. This ADR calls it the target record. It has three values:

- **`suspended`.** The pool asked for a pause.
- **`stopped`.** The pool asked for a stop.
- **`up`.** Something wants the box running, and its resumed machine has not
  been shown to work yet.

An operation writes the value for the state it means to leave the box in. It
writes it just before it asks the driver to act, so an operation that is
refused earlier changes nothing.

| Operation | The pool writes |
|---|---|
| A suspend, or a power-down that freezes | `suspended`, before the pause |
| A suspend whose pause failed | `up`, because a failed suspend changes nothing |
| A power-down that stops, including one whose pause failed | `stopped`, before the stop |
| A person's stop, or the stop that ends a failed start | `stopped`, before the stop. The record stays afterwards |
| An archive | `stopped`, before the stop. The record stays while the box is archived |
| An unarchive | Nothing. The record still says `stopped` until a start boots the box |
| A delete | Nothing. The record is removed with the box |
| A restart, or any other operation that stops a machine to boot it again | `up`, before the stop |
| A start that finds the machine paused, or finds it running with a record | `up`, before the resume |
| A start that finds the machine stopped | `up`, until its fresh boot begins |
| The state poll's resume of a machine its provider paused, with no record | `up`, because the box was in use |

Each write replaces the value before it. A person's stop therefore always
replaces an `up`, and the state poll can't undo that stop.

The record ends in one of these ways:

- **The agent answers** after a resume (§2).
- **A fresh boot begins.** The pool removes the record just before it asks the
  driver to boot the machine, or to create a new one, which some drivers leave
  running. An ordinary boot is outside this ADR. It keeps its own
  five-minute wait for the agent and its own handling of failure.
- **The box is deleted.**

A record of `suspended` or `stopped` stays on a box that is down. A state read
of stopped doesn't remove it, because archil reads a sandbox that is pending or
resuming as stopped.

The state poll compares the machine with the record. It does this under the
power lock, reads both again first, and skips archived boxes and boots in
progress.

| Machine | `suspended` | `stopped` | `up` |
|---|---|---|---|
| Running | Waits for the agent (§2) | Stops it, without asking the agent | Waits for the agent (§2) |
| Paused | Leaves it | Leaves it | Resumes it, then waits (§2) |
| Stopped | Leaves it | Leaves it | Starts it once, because an operation ended before its boot |

That single start removes the record first. If the start is refused or fails,
the box stays as that start left it, and the state poll doesn't try again.

The state poll no longer resumes a paused machine that the pool powered down,
even if the pause request failed. That is the case #2585 reports.

A box with no target record may have a freeze or power-down record from an
older pool agent. The pool converts it once, to `suspended`.

**A stale `stopped` must never stop a box that is in use.** An older pool agent
doesn't know the target record. After a rollback, it can start a box and leave
an old `stopped` in place. When the newer agent takes over again, it must
recognize that the record is older than that start, and must not act on it.

### 2. A resumed machine has two minutes to answer

This applies to a machine that runs with a record of `suspended` or `up`. The
pool asks the agent's `/healthz` until it answers with a 2xx status or two
minutes pass. Any other status doesn't count, because Archil's edge can answer
502, 503, or 504 itself when the agent is gone. The pool holds the box's power
lock while it waits. A start waits like this before it places anything in the
machine.

If the agent answers, the pool removes the record and goes on as it does today.
It sends the runtime-config document. It tells the agent that the box resumed
only where an earlier ADR has it do so. 26-12-19-095 covers a box the pool
powered down, and 26-11-21-395 §5 covers a box a person suspended. A box whose
suspend failed is not told.

If the agent doesn't answer, the pool reads the machine's state from the
provider:

- **The read fails.** The pool can't tell a silent guest from a network fault.
  It stops nothing and keeps the record. A start returns an error, and the
  state poll tries again.
- **The machine is no longer running.** The pool treats it by the state it is
  in now. A start resumes or boots it, once.
- **The machine is running.** The pool stops it. With a record of `suspended`,
  the pool writes `stopped` first, and the box stays down until its wake's
  start or its next use. With a record of `up`, the same operation then boots
  the machine. If the operation ends before that boot, because the pool agent
  restarts or the time limit below passes, the state poll starts it.

The pool stops and boots a box this way once per operation. It never pauses or
resumes the silent guest again.

**Each operation has one limit of 10 minutes,** counted from when it takes the
power lock. The limit covers every operation on a machine with a target record,
including the state poll's. Two operations are ordinary boots and keep the
limits they have today: a start that finds the machine stopped, and a restart
of a machine that had no record.

- No step starts after the limit, and every wait ends with it.
- A driver call that the limit cuts short may still force the machine off.
  That forced stop is the only thing that may run past the limit. On Archil it
  takes up to 11 minutes.
- A start removes the record when the agent answers or a fresh boot begins. If
  the start then fails at the limit and still has to stop the machine, it
  writes `stopped`, and the state poll makes that stop.
- If the limit ends the wait for a freshly booted agent, the pool does what it
  does today when that wait's own five minutes run out.

**When a stop fails or the limit passes,** the operation keeps any record
that is set, releases the lock, and returns the error. It doesn't ask for the
stop again. The state poll then acts on the record as §1 says, no more often
than every five minutes. That is the interval it already uses for a failed
resume. A stop of a paused machine resumes it first, and on Archil that resume
can fail and leave the machine running. The state poll's stop then finds a
running machine, which it can force off.

With a record of `stopped`, those later stops don't ask the agent. The box was
asked to go down, so a healthy agent is no reason to leave it up. The pool
also doesn't tell the guest that it resumed, because it may never have paused.
A start or a use that arrives first writes `up`, which cancels the stop. That
start then hands over the wakes as 26-12-19-095 §2 says.

A box with no target record is outside this rule. If its agent stops answering,
26-12-07-469 and 26-12-09-943 apply.

### 3. What the box reports

A box with a target record is never reported `running`.

- **`suspended`.** The box reads `suspended`, including during the two minutes,
  or `stopped` if the machine reads stopped.
- **`stopped`.** The box reads `stopping` while the machine may still be up. It
  reads `stopped` once the driver's stop succeeds, or `suspended` if the
  provider paused the machine instead.
- **`up`.** The box reads `starting`. If a stop or start had an unknown
  outcome, it also shows the message that 26-12-12-853 §5 already reports.

Reads that never start a box are refused in these states, as they are today. A
use such as `exec` waits for the power lock and then starts the box, so it ends
with a working box or an error.

The first two values also keep the control plane's record of why the box went
down. It drops that record when a box is reported `starting` or `running`, and
an answer to a blocked box's request then no longer wakes it.

The pool logs a warning when a machine runs again with a record of `suspended`
or `stopped`, saying that the pool did not ask for it. For `suspended`, it also
logs whether the agent answered, so the log shows how often Archil wakes a
healthy box. It logs another warning when it stops a machine under §2. Each
names the box.

### 4. A freeze is done only when the driver's pause succeeds

The pool treats a freeze as done only when `engine.Pause` returns no error.
After an error, the pool doesn't accept a state read of paused as success.

- **A sleep or blocked power-down** writes `stopped` and stops the machine. If
  the stop fails, the state poll finishes it. If the provider finishes the
  pause instead, the machine stays paused, because the box is down either way.
- **A suspend** writes `up`, returns the error, and never becomes a stop, as
  26-11-21-395 §3 says. If the provider finishes the pause later, the state
  poll resumes the machine.

**A confirmed power-down always returns its wake.** Today a failed stop makes
the call fail, and the control plane then never learns the wake that the agent
named. Once the agent has confirmed, or the pool goes ahead without
confirmation under 26-12-09-943, the pool answers with success and the wake
before the call's time runs out. It does so even if the machine is not off yet.
Confirming uses up the box's request, so nobody would ask again. The record of
`stopped` is what makes the pool finish.

The limit on a freeze stays at one minute. The server allows five minutes for
the whole power-down (26-12-05-248), and the stop needs the rest.

The rule doesn't read the error's text, so it needs no new error type from
disco-vm.

### 5. Nothing in the pool connects to a box that has a target record

While the record is set, `SandboxDialer` refuses to connect.

- **The check runs for every connection.** Checking only when a caller asks
  for a dialer would miss callers that already hold one, such as the status
  wait.
- **A freeze closes what is already open.** After writing the record and
  before asking for the pause, the pool cancels connection attempts in
  progress and closes its open connections to that agent. No request can then
  reach the provider after the pause.
- **The wait in §2 is allowed through.** It holds the power lock and has just
  read the machine as running. Everything after it runs with the record
  removed.
- **A fresh boot is not blocked.** Its record is gone before the machine boots,
  so its wait for the agent connects as it does today, with or without the
  power lock.
- **A refusal is not evidence that the agent is unreachable.** It doesn't
  count toward the three failed probes of 26-12-07-469.

The rule applies to every driver the machine runtime uses. Archil is the one
known to resume a machine for a request, but no driver has a reason to be
dialed while its box is down.

## Alternatives rejected

- **Leave the repair to a person, as 26-12-07-469 does.** That ADR's reason is
  that a failed probe can be a network partition, and a restart would then
  interrupt a healthy box. The same risk exists here, for the two minutes after
  a resume. The pool accepts it because the other outcome is a box that is
  billed, can't be used, and can't sleep until someone notices.
- **Restart any box whose agent is unreachable for long enough.** This would
  also cover agents that die in normal use. A partition would then restart
  every box on the pool, not only those that resumed during it.
- **Use the status poll's rule of three failures over 30 seconds.** That rule
  decides what to display, and a wrong answer costs little. Here a wrong
  answer discards the box's memory, so the pool waits longer. The five minutes
  a boot gets is too long, because a resumed guest has nothing to boot and a
  person's `exec` may be waiting.
- **Skip the stop when other boxes on the pool are unreachable too.** This
  would recognize some network faults. A pool with one running box has nothing
  to compare with, and several boxes can fail at once for a reason a restart
  does fix.
- **Always restart the machine.** The issue asks for a restart. A box that
  asked to sleep, and that nobody has started, would come back up with a newly
  launched harness and be billed until it went idle. Its intended state is
  down.
- **Rely on the freeze record that exists today.** A provider's pause never
  writes it. A stopped read clears it while Archil is still resuming the
  sandbox. A failed freeze clears it before the stop has worked. In each case
  the machine can run again with nothing left to say it needs checking.
- **Keep one value for every box that should be down.** After a failed stop, the
  pool would ask a healthy agent, get an answer, and leave the box up, although
  its sleep was confirmed and nobody would ask again. After a pause, going
  straight to a stop would discard the memory of a box whose agent is healthy.
- **Keep the record through a fresh boot.** The state poll could then finish a
  boot that the pool agent's restart cut short. It would also put every
  ordinary boot under the two-minute limit and the connection block.
- **Report `degraded` or a new state during the wait.** `degraded` means a
  running box, so requests would be proxied to the silent agent and hang. A
  new state would need every client to learn it.
- **Keep trusting a state read after a failed pause.** Until disco-vm tells
  `pausing` from paused, this records abandoned pauses as freezes.
- **Match the driver's message that the pause was abandoned.** It would miss a
  pause that is abandoned after the limit, and it would break when the message
  changes.
- **Finish every step in one operation.** An operation that stops the machine a
  second time and lets each step run to its own limit could hold the box's
  power lock for about 73 minutes on Archil. The record is on disk and the
  state poll already acts on it, so the state poll can finish what is left.
- **Check the record only in the callers.** The dialer has callers in the
  status poll, the status wait, the inventory poll, the proxy, source delivery,
  and runtime config. One missed caller wakes the box.

## Consequences

- A box in the state #2777 describes is stopped about two minutes after the
  pool sees it running, plus the time the stop takes. A stop that fails is
  retried until it succeeds, the provider pauses the machine, or something
  starts the box. An `exec` into the box waits for a fresh boot, or returns an
  error.
- When the pool itself resumes a machine on Archil, the driver first waits up
  to two minutes for the guest to run a command. A silent guest can therefore
  take about four minutes to detect.
- One operation under §2 can hold a box's power lock for about 21 minutes on
  Archil:

  | Part of the operation | Limit |
  |---|---|
  | Every step: resume, wait for the agent, stop, place files, and boot | 10 minutes together |
  | A forced stop that is under way when the 10 minutes end | 11 minutes |

  When the state poll finds a machine already running with a record of
  `suspended`, it holds the lock for up to 14 minutes, because it neither
  resumes nor boots. That is 2 minutes for the agent, 1 minute for the machine
  to stop in order, and 11 minutes to force it off. Ordinary boots hold the
  lock as long as they do today.
- A person's `exec`, start, or stop waits for that lock. The server gives up on
  a start or an `exec` after 30 minutes and on a stop after 5 (26-12-05-248).
  One operation therefore fits inside a start's 30 minutes. A start that first
  waits for another slow operation can still run out of time, and so can a
  stop. Other boxes are not affected, because each box has its own lock.
- A start that reaches the limit returns an error, although the state poll may
  bring the box up afterwards.
- Stopping the machine loses what the pause kept in memory: the harness, its
  terminals, and `/run`. The disk is kept. This can happen to a box a person
  suspended, and to a box that was in use when its provider paused it.
- A network fault that lasts the whole two minutes stops or restarts every
  healthy box that resumed during it, if the pool can still read their state
  from the provider. After an abandoned pause, such a box may have done work
  since the pause was asked for, and that work's memory is lost too.
- A sleep whose pause takes longer than a minute usually ends in a stop. The
  box then boots at its next start instead of continuing where it was.
- A power-down can return success while the machine is still up. The box reads
  `stopping` until it is off. Its guest may keep working until then, and a
  later stop ends that work without asking.
- A person's stop that fails still returns its error, and the pool now keeps
  trying to stop the machine.
- A machine that someone starts from the provider's own console, while its box
  is stopped, is stopped again. Boxes are started through discobox.
- If the connection to the server is lost before a power-down's answer
  arrives, the server still doesn't learn the wake. The box stays down until
  its next use, and that boot hands over the wakes that are due.
- A suspend that fails after §5 closes the connections has disconnected any
  attached client. The client can attach again.
- The machine may still resume without the pool asking, if Archil does it for
  a reason of its own. The pool then logs it. If the agent answers, the box
  stays up until it goes idle, as today. This applies to a suspended box. A
  stopped box that runs again is stopped.
- A pool agent that restarts after a fresh boot has begun leaves the box as it
  does today, because the record is already gone.
- A box that was already stuck when this ships has no record left, so this rule
  doesn't reach it. A person restarts it.
- The server and its API don't change. Docker pools don't change.
- The rules can be tested on the fake driver, which shows that the pool behaves
  as decided. Only a live Archil pool can show that an Archil machine stays
  paused. The implementation reports the two results separately.

## Deferred

- **Putting a healthy suspended box back to sleep after a resume nobody asked
  for.** The sponsor's rule is that a box should not wake by itself. §§4 and 5
  remove the two suspected causes inside the pool. Freezing the box again could
  repeat without end if Archil keeps resuming it. Revisit if the warning in §3
  shows that machines still resume.
- **Accepting a pause that finishes after the limit as a freeze.** Revisit when
  disco-vm's state read tells a pause in progress from a finished one.
  `engine.Pause` has the same gap: it returns success when the state read says
  paused. If such a pause is abandoned, §2 handles the machine that runs again.
- **The wake dropped after a resume nobody asked for.** #2618 decides what a
  guest that answers is told when its wake is not due yet.

## Open, for implementation

- The record's name and form, and whether it replaces the freeze record or sits
  beside it.
- How §2's wait is let through §5's check.
- How the pool recognizes a stale `stopped`, which §1 says it must not act on.
- How the pool remembers that it really froze a machine once a start has
  replaced `suspended` with `up`. The guest is told that it resumed only if it
  was paused.
- How a start handles an Archil sandbox that is pending or resuming. Archil's
  driver reads it as stopped today, so the start would treat it as a fresh boot
  and remove the record. discobox-ai/vm#400 makes the driver wait up to a minute
  for a pending sandbox and then return `machine.ErrUnavailable`.
- How a freeze closes connections held by an older pool agent that is still
  draining after a handover (26-11-26-536). The record is on disk, so that
  process can refuse new connections by the same check.
- Whether a box stopped under §2 also shows the reason to its user, beyond the
  pool's log.
- Why the guest was silent after it ran again. This needs a live Archil
  machine in that state, and nothing here depends on the answer.
