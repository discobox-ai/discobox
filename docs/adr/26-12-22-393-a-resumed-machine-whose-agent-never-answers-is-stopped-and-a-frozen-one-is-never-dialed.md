# 26-12-22-393 — A resumed machine whose agent never answers is stopped, and a frozen one is never dialed

- **Status**: Proposed
- **Date**: 2026-12-22
- **Issue**: [#2777](https://github.com/discobox-ai/discobox/issues/2777)
- **Narrows**: [26-12-07-469](26-12-07-469-a-running-box-can-have-an-unreachable-agent.md),
  which leaves every repair of a box with an unreachable agent to a person.
  The pool now stops or restarts a machine by itself in one case: the
  machine resumed from a pause and its agent has not answered since. Every
  other unreachable agent keeps that ADR's rule.
- **Amends**: [26-11-21-395](26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)
  §§3 to 5, on when a freeze has succeeded, how a frozen machine that runs
  again is reported, and what happens when its agent is silent.
  [26-12-19-095](26-12-19-095-a-start-for-a-machine-the-pool-powered-down-hands-over-its-wakes-whatever-state-it-finds.md)
  §§1 and 3: the state poll no longer resumes a paused machine that the pool
  powered down, and a confirmed power-down no longer returns an error.
  [26-12-12-853](26-12-12-853-a-power-operation-fails-on-silence-not-elapsed-time-and-an-unknown-outcome-is-stalled-not-failed.md)
  §1: a confirmed power-down whose stop has an unknown outcome is not answered
  as stalled, because the pool finishes it.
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
Archil abandons a pause. The pool agent pins `9428a393aaf6`, which is older.
The new pin is not enough by itself. A pause can still be `pausing` when the
60 seconds end, and the state read would still accept it.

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

### 1. The pool records where a paused or resumed box should end up

The pool keeps a record on disk for each box whose machine it is pausing,
resuming, or taking down. This ADR calls it the target record. It holds one
value, `down` or `up`, and it stays until the pool knows the outcome. It does
not depend on what a state read says in between.

| When | The pool writes |
|---|---|
| Before a power-down or a suspend asks for the pause or the stop | `down` |
| Before any start resumes or boots a machine that has a target record, or resumes one its provider paused | `up` |
| Before the state poll resumes a machine its provider paused, with no target record | `up`, because the box was in use |
| After a suspend whose pause failed | `up`, because a failed suspend changes nothing |

Only three things remove the record:

- The box's agent answers, as §2 defines.
- A state read proves the machine is off. The pool already lists the drivers
  whose reads prove it (`stoppedReadProves`), and archil is not one of them.
  Archil reads as stopped while a sandbox is pending or resuming. The record
  therefore stays on a stopped Archil machine, where it changes nothing unless
  the machine runs again.
- A fresh boot ends, whether or not its agent came up. A failed boot is
  handled as it is today, so a box that can't boot is not booted in a loop.

A freeze record written by an older pool agent counts as `down`.

The state poll acts on what it finds:

| Machine | Record `down` | Record `up` |
|---|---|---|
| Running | Waits for the agent (§2) | Waits for the agent (§2) |
| Paused | Leaves it paused. The next start resumes it | Resumes it |
| Stopped | Leaves it stopped | Boots it, because an operation ended before its boot |

A paused machine marked `down` is no longer resumed by the state poll, even
if the pool's pause request failed. That is the case #2585 reports.

### 2. A resumed machine has two minutes to answer

When a machine with a target record runs, the pool asks its agent's
`/healthz` until it answers with a 2xx status or two minutes pass. A boot
already requires the same answer. Any other status doesn't count, because
Archil's edge can answer 502, 503, or 504 itself when the agent is gone. The
pool holds the box's power lock while it waits. Starts, uses, and the state
poll all follow this rule.

If the agent answers, the pool does what it does today. It sends the
runtime-config document, and the news that the box resumed where that is owed.
It then removes the record.

If the agent doesn't answer, the pool reads the machine's state from the
provider. If that read fails, the pool can't tell a silent guest from a network
fault. It then stops nothing and keeps the record, a start returns an error,
and the state poll tries again. If the machine reads running, the pool stops
it. The record then decides what follows:

- **`down`.** The box stays stopped. Its wake's start or its next use boots it.
- **`up`.** The same operation boots the machine. If the pool agent restarts
  between the stop and the boot, the state poll boots it from the record.

The pool stops and boots a box this way once per operation. It never pauses or
resumes the silent guest again.

**When the stop fails,** the record stays. A stop of a paused machine resumes
it first, and on Archil that resume can fail and leave the machine running.
The pool then asks for the stop once more, because a stop of a running machine
can force it off. If the machine still isn't off, the state poll repeats this
section no more often than every five minutes, which is the interval it
already uses for a failed resume.

A box with no target record is outside this rule. If its agent stops answering,
26-12-07-469 and 26-12-09-943 apply.

### 3. What the box reports

A box with a target record is never reported `running`.

- **`down`.** The box reads `suspended` while the machine is paused and during
  the two minutes, and `stopped` once the machine is off. After a stop fails,
  it reads `stopping`, because the machine may still be up and billed.
- **`up`.** The box reads `starting`. If a stop or start had an unknown
  outcome, it also shows the message that 26-12-12-853 §5 already reports.

Reads that never start a box are refused in these states, as they are today. A
use such as `exec` waits for the power lock and then starts the box, so it ends
with a working box or an error.

These states also keep the control plane's record of why the box went down. It
drops that record when a box is reported `starting` or `running`, and an answer
to a blocked box's request then no longer wakes it.

The pool logs a warning when a machine marked `down` runs again, saying that
the pool did not ask for the resume. It logs another when it stops a machine
under §2. Each names the box.

### 4. A freeze is done only when the driver's pause succeeds

The pool treats a freeze as done only when `engine.Pause` returns no error.
After an error, the pool doesn't accept a state read of paused as success.

- **A sleep or blocked power-down** stops the machine. If the stop fails, §2
  retries it. If the provider finishes the pause instead, the machine stays
  paused, because the record says `down`.
- **A suspend** returns the error and never becomes a stop, as 26-11-21-395 §3
  says. If the provider finishes the pause later, the state poll resumes the
  machine, because the record says `up`.

**A confirmed power-down always returns its wake.** Today a failed stop makes
the call fail, and the control plane then never learns the wake that the agent
named. Once the agent has confirmed, or the pool goes ahead without
confirmation under 26-12-09-943, the pool answers with success and the wake
before the call's time runs out. It does so even if the machine is not off yet.
The target record makes the pool responsible for finishing.

The limit on a freeze stays at one minute. The server allows five minutes for
the whole power-down (26-12-05-248), and the stop needs the rest.

The implementation moves the disco-vm pin past `525aa4f`. The rule doesn't
read the error's text, so it needs no new error type from disco-vm.

### 5. Nothing in the pool connects to a box that has a target record

While the record is set, `SandboxDialer` refuses to connect.

- **The check runs for every connection.** Checking only when a caller asks
  for a dialer would miss callers that already hold one, such as the status
  wait.
- **A freeze closes what is already open.** After writing the record and
  before asking for the pause, the pool cancels connection attempts in
  progress and closes its open connections to that agent. No request can then
  reach the provider after the pause.
- **One caller is allowed through.** The operation that holds the power lock
  and has just read the machine as running may connect, for the wait in §2 and
  the calls that follow it.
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
- **Report `degraded` or a new state during the wait.** `degraded` means a
  running box, so requests would be proxied to the silent agent and hang. A
  new state would need every client to learn it.
- **Keep trusting a state read after a failed pause.** Until disco-vm tells
  `pausing` from paused, this records abandoned pauses as freezes.
- **Match the driver's message that the pause was abandoned.** It would miss a
  pause that is abandoned after the limit, and it would break when the message
  changes.
- **Check the record only in the callers.** The dialer has callers in the
  status poll, the status wait, the inventory poll, the proxy, source delivery,
  and runtime config. One missed caller wakes the box.

## Consequences

- A box in the state #2777 describes is stopped about two minutes after the
  pool sees it running, plus the time the stop takes. A stop that fails is
  retried until the machine is off. An `exec` into the box waits for a fresh
  boot, or returns an error.
- When the pool itself resumes a machine on Archil, the driver first waits up
  to two minutes for the guest to run a command. A silent guest can therefore
  take about four minutes to detect.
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
  `stopping` until it is off.
- If the connection to the server is lost before a power-down's answer
  arrives, the server still doesn't learn the wake. The box stays down until
  its next use, and that boot hands over the wakes that are due.
- A suspend that fails after §5 closes the connections has disconnected any
  attached client. The client can attach again.
- The machine may still resume without the pool asking, if Archil does it for
  a reason of its own. The pool then logs it. If the agent answers, the box
  stays up until it goes idle, as today.
- A box that was already stuck when this ships has no record left, so this rule
  doesn't reach it. A person restarts it.
- The server and its API don't change. Docker pools don't change.
- The rules can be tested on the fake driver, which shows that the pool behaves
  as decided. Only a live Archil pool can show that an Archil machine stays
  paused. The implementation reports the two results separately.

## Deferred

- **Putting a healthy box back to sleep after a resume nobody asked for.** The
  sponsor's rule is that a box should not wake by itself. §§4 and 5 remove the
  two suspected causes inside the pool. Freezing the box again could repeat
  without end if Archil keeps resuming it. Revisit if the warning in §3 shows
  that machines still resume.
- **Accepting a pause that finishes after the limit as a freeze.** Revisit when
  disco-vm's state read tells a pause in progress from a finished one.
  `engine.Pause` has the same gap: it returns success when the state read says
  paused. If such a pause is abandoned, §2 handles the machine that runs again.
- **The wake dropped after a resume nobody asked for.** #2618 decides what a
  guest that answers is told when its wake is not due yet.

## Open, for implementation

- The record's name and form, and whether it replaces the freeze record or sits
  beside it.
- How the operation that holds the power lock is let through §5's check.
- How a freeze closes connections held by an older pool agent that is still
  draining after a handover (26-11-26-536). The record is on disk, so that
  process can refuse new connections by the same check.
- The time limit on a stop that the state poll makes, which has no caller to
  end it.
- Whether a box stopped under §2 also shows the reason to its user, beyond the
  pool's log.
- Why the guest was silent after it ran again. This needs a live Archil
  machine in that state, and nothing here depends on the answer.
