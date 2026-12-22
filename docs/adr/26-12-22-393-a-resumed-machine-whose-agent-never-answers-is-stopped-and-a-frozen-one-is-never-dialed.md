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
- **Preserves**: [26-12-09-943](26-12-09-943-a-box-that-asked-to-power-down-is-put-down-without-its-agent.md)
  and [26-12-19-095](26-12-19-095-a-start-for-a-machine-the-pool-powered-down-hands-over-its-wakes-whatever-state-it-finds.md).

## Context

On 2026-12-22 a box on an Archil pool asked to sleep, with no wake. The pool
asked Archil to pause its machine. The request ended with an error at the
pool's 60 second limit. The pool then read the machine's state, which said
paused, and recorded the machine as frozen. Seventy-four seconds later the
machine was running again, and its sandbox agent never answered. The box read
`degraded` from then on, and `discobox exec` into it hung.

The code at `8355821e9` allows this in three places.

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

We don't know which of these woke the box. An abandoned pause fits the log
best, and no caller was found that would dial 74 seconds after a freeze. This
ADR closes both paths. It also covers a resume by Archil for a reason the pool
never learns.

## Decision

### 1. A resumed machine has two minutes to answer

After a machine resumes, the pool asks its sandbox agent for a response until
one arrives or two minutes pass. Any HTTP response from the agent counts,
including an error status. The pool holds the sandbox's power lock while it
waits. The two minutes start when the pool first sees the machine running.

The wait applies in these cases:

- The state poll finds a machine running that the pool froze.
- A start resumes a paused machine, whether the pool or the provider paused
  it. The state poll's own resume of a provider's pause is included.
- A start finds a machine running that still has its freeze record, or its
  record that the pool powered it down (26-12-19-095 §1).

If the agent answers, the pool does what it does today: it sends the
runtime-config document, and the news that the box resumed where that is owed.
It clears the freeze record only after the agent has answered. A pool agent
that restarts during the wait therefore finds the record and waits again.

If the agent doesn't answer, the pool stops the machine with the ordinary
stop, which forces the machine off when the guest doesn't shut down. What
happens next depends on whether anything wants the box up:

| What led to the wait | After the stop |
|---|---|
| The state poll found a machine running that the pool froze | The box stays stopped |
| The state poll resumed a paused machine that the pool had powered down | The box stays stopped |
| The state poll resumed any other machine its provider paused | The same operation boots it, because the box was in use |
| A person's start, a wake's start, or a use such as `exec` | The same operation boots it |

A box that stays stopped keeps its scheduled wake, which the control plane
holds. The wake's start, or the next use, boots the machine. That boot hands
over the wakes that are due, as every boot does.

The pool does this once per operation. If the agent doesn't answer after the
fresh boot either, the start fails as a failed boot does today. The pool never
pauses or resumes the silent guest again.

A box whose agent has answered since its last resume is outside this rule. If
that agent stops answering later, 26-12-07-469 and 26-12-09-943 apply.

### 2. What the box reports during the wait

The box is not reported `running` until its agent has answered.

- **When the state poll found the machine running,** the box stays
  `suspended`. Reads that never start a box are refused, as for any suspended
  box. A use waits for the power lock, and then starts the box. If the pool
  has just stopped the machine, that start boots it.
- **When a start is resuming the machine,** the box reads `starting`.
- **After the wait,** the box reads `running` or `stopped`, or `starting`
  while it boots.

If the stop fails, the pool keeps its records and reports the box `running`
with its agent unreachable, which displays as `degraded` with the reason. The
machine may still be up and billed, so the box must not look asleep. The state
poll tries again, no more often than every five minutes, which is the interval
it already uses for a failed resume.

The pool logs a warning when a machine it froze runs again without a start
from the pool. It logs another when it stops a machine under §1. Each names
the sandbox. The first says that the pool did not ask for the resume.

### 3. A freeze is done only when the driver's pause succeeds

The pool treats a freeze as done only when `engine.Pause` returns no error.
After an error, the pool clears the freeze record, whatever a state read says.

- **A sleep or blocked power-down** then stops the machine, as it does today
  after other failed freezes. With the new disco-vm pin, a stop waits for a
  pause in progress to finish or be abandoned, and then stops the machine.
- **A suspend** returns the error and never becomes a stop, as 26-11-21-395 §3
  says. If the provider finishes the pause later, it is a pause the pool did
  not make, and the state poll resumes the machine.

The limit on a freeze stays at one minute. The server allows five minutes for
the whole power-down (26-12-05-248), and the stop needs the rest.

The implementation moves the disco-vm pin past `525aa4f`. The rule doesn't
read the error's text, so it needs no new error type from disco-vm.

### 4. Nothing in the pool connects to a machine it froze

While the freeze record is set, `SandboxDialer` refuses to connect.

- **The check runs for every connection.** Checking only when a caller asks
  for a dialer would miss callers that already hold one, such as the status
  wait.
- **A freeze closes what is already open.** After writing the freeze record
  and before asking for the pause, the pool cancels connection attempts in
  progress and closes its open connections to that agent. No request can then
  reach the provider after the pause.
- **One caller is allowed through.** The operation that holds the power lock
  and has just read the machine as running may connect, for the wait in §1 and
  the calls that follow it. Everything else waits until the record is cleared.
- **A refusal is not evidence that the agent is unreachable.** It doesn't
  count toward the three failed probes of 26-12-07-469. A request that starts
  a box on use is unaffected, because it resumes the machine first.

The rule applies to every driver the machine runtime uses. Archil is the one
known to resume a machine for a request, but no driver has a reason to be
dialed while frozen.

## Alternatives rejected

- **Leave the repair to a person, as 26-12-07-469 does.** That ADR's reason is
  that a failed probe can be a network partition, and a restart would then
  interrupt a healthy box. After a resume the risk is smaller. The pool has
  just read the machine's state from the provider, nothing has run in the box
  since it was paused, and only a partition that covers the whole two minutes
  causes a mistake. The cost of waiting for a person is a box that is billed,
  can't be used, and can't sleep.
- **Restart any box whose agent is unreachable for long enough.** This would
  also cover agents that die in normal use. A partition would then restart
  every box on the pool, including boxes with work in progress.
- **Use the status poll's rule of three failures over 30 seconds.** That rule
  decides what to display, and a wrong answer costs little. Here a wrong
  answer discards the box's memory, so the pool waits longer. The five minutes
  a boot gets is too long, because a resumed guest has nothing to boot and a
  person's `exec` may be waiting.
- **Always restart the machine.** The issue asks for a restart. A box that
  asked to sleep, and that nobody has started, would come back up with a newly
  launched harness and be billed until it went idle. Its intended state is
  down.
- **Report `degraded` or a new state during the wait.** `degraded` means a
  running box, so requests would be proxied to the silent agent and hang. A
  new state would need every client to learn it for a wait of two minutes.
- **Keep trusting a state read after a failed pause.** This keeps the memory
  of a box whose pause finishes just after the limit. Until disco-vm tells
  `pausing` from paused, it also records abandoned pauses as freezes.
- **Match the driver's message that the pause was abandoned.** It would miss a
  pause that is abandoned after the limit, and it would break when the message
  changes.
- **Check the freeze record only in the callers.** The dialer has callers in
  the status poll, the status wait, the inventory poll, the proxy, source
  delivery, and runtime config. One missed caller wakes the box.

## Consequences

- A box in the state #2777 describes is stopped about two minutes after the
  pool sees it running, plus the time the stop takes. An `exec` into it waits
  for a fresh boot, or returns that boot's error.
- Stopping the machine loses what the pause kept in memory: the harness, its
  terminals, and `/run`. The disk is kept. A box a person suspended can lose
  its memory this way too, and then reads `stopped`.
- A network partition that lasts the whole two minutes after a resume stops or
  restarts a healthy box.
- A sleep whose pause takes longer than a minute now ends in a stop, even if
  the pause would have finished. The box boots at its next start instead of
  continuing where it was.
- A suspend that fails after §4 closes the connections has disconnected any
  attached client. The client can attach again.
- The machine may still resume without the pool asking, if Archil does it for
  a reason of its own. The pool then logs it. If the agent answers, the box
  stays up until it goes idle, as today.
- A box that was already stuck when this ships has no freeze record left, so
  this rule doesn't reach it. A person restarts it.
- The server and its API don't change. Docker pools don't change.
- The rules can be tested on the fake driver, which shows that the pool behaves
  as decided. Only a live Archil pool can show that an Archil machine stays
  paused. The implementation reports the two results separately.

## Deferred

- **Keeping a freeze that finishes after the limit.** Revisit when disco-vm's
  state read tells a pause in progress from a finished one. `engine.Pause` has
  the same gap: it returns success when the state read says paused, so a pause
  the provider already had in progress is accepted. If that pause is
  abandoned, §1 handles the machine that runs again.
- **Freezing a healthy box again after a resume nobody asked for.** Revisit if
  the warning in §2 shows that Archil still resumes machines once §§3 and 4
  are in place.
- **The wake dropped after such a resume.** #2618 decides what a guest that
  answers is told when its wake is not due yet. #2585 covers the state poll
  resuming a machine the pool powered down.

## Open, for implementation

- How the operation that holds the power lock is let through §4's check.
- How a freeze closes connections held by an older pool agent that is still
  draining after a handover (26-11-26-536). The freeze record is on disk, so
  that process can refuse new connections by the same check.
- Whether a box stopped under §1 also shows the reason to its user, beyond the
  pool's log.
- Why the guest was silent after it ran again. This needs a live Archil
  machine in that state, and nothing here depends on the answer.
