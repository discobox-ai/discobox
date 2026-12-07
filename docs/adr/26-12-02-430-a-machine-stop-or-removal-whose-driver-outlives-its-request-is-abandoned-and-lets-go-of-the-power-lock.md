# 26-12-02-430 — A machine stop or removal whose driver outlives its request is abandoned, and lets go of the power lock

- **Status**: Accepted with #2000
- **Date**: 2026-12-02
- **Issue**: [#1944](https://github.com/discobox-ai/discobox/issues/1944)
- **Relates to**: [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md)
  §3 and its Deferred "Bounding the power instructions", which this takes up
  for the machine runtime's stop and removal only; 26-11-24-783 is not
  changed. [26-11-24-418](26-11-24-418-a-pool-serves-pprof-on-its-loopback-and-an-admin-fetches-it-through-its-agent.md)
  covers profiling the pool agent, the issue's third ask.

## Context

On 2026-12-02 a `discobox rm` of a box on an archil pool sat in `archiving`
for about 50 minutes. The server behaved as ADR 26-11-24-783 designed: each
attempt ended at its 5-minute teardown deadline, and each retry's
`ArchiveSandbox` gave up waiting in `lockPower`. The lock was held by the
first archive, stuck for 47 minutes in
`stopMachine` → `engine.Stop` → `Booted.Shutdown` → archil `guestMachine.Kill`.
SIGQUIT to the agent freed the lock, and the next retry archived the box at
once: the machine was already off, and only the driver's wait for it was
broken (discobox-ai/vm#255: `Booted.Shutdown` kills with
`context.Background()`; discobox-ai/vm#256: archil `Kill` waits on a watcher
that never sees a terminal state).

On this side, from the code at `6aec2c4ee`:

- **The lock's wait is bounded, its hold is not.** `lockPower`
  (`pool-agent/sandboxruntime/powerlock.go`) waits only while its context
  lives. Once it holds, the lock goes when the holder returns, and the holder
  returns when its driver call does. `MachineSandboxRuntime.ArchiveSandbox`
  (`machine.go`) holds it across `stopMachine` (`machinepower.go`), which
  calls `r.engine.Stop(ctx, …)`. A driver that ignores `ctx` keeps the lock
  for as long as it hangs. Every holder in `machinepower.go`, `machine.go`
  and `power.go` has that shape.
- **A deadline cannot fix it.** The request's context did end (the server's
  deadline, and the control-plane channel closing on the server's restart).
  The driver ignored it. Another `context.WithTimeout` around the call would
  be ignored the same way.
- **Nothing said so.** The pool's journal had no line about the archive for
  the whole 47 minutes. The holder was found only from a goroutine dump.
- **An archive that ends early still converges.** `ArchiveSandbox` writes the
  archive marker before the stop, so nothing starts the machine in between. A
  retry writes the marker again, stops the machine (`engine.Stop` on one
  already off returns at once: `Attach` reports `ErrNotRunning`), and removes
  the proxy material.
- **An archive that fails is settled as failed.** The server records an
  archive or delete the agent answers with an error as `failed`
  (`server/internal/resources/sandboxes/archive.go`). Only one it gets no
  answer to (`teardownNotAnswered`) is retried. So a retry that the agent
  refuses outright would end the box `failed`, which is worse than waiting.

The vm fixes make `Engine.Stop` honour its context. The agent should not
depend on every driver doing so.

## Decision

### 1. A machine stop or removal is abandoned when its caller's context ends

The machine runtime runs the driver calls that take a machine down, the
sandbox machine's `engine.Stop` and `engine.Remove`, through one seam. The
seam runs the call on a goroutine of its own and returns its result. If the
caller's context ends first, it stops waiting at once and returns an error
naming the machine, the operation and the context's error (`stop of machine
<name> was abandoned after <d>: <ctx err>`). The caller handles it as any
failed call, still under the lock. A stop whose context has ended is not
confirmed by reading the machine's state under that same context, so it
returns the error. The holder then returns and lets go of the power lock. The
abandoned call's result, when it comes, is only logged (§3). Nothing acts on
it.

Only these two calls are abandoned. A stop or removal ends with the machine
off or gone whoever finishes it, and every later operation reads the machine's
state before acting on it. A start, resume, freeze or create that was
abandoned would leave a machine booting or pausing that no holder would place
or record. Those stay as they are (Deferred).

### 2. A machine with an abandoned call is driven again only once that call returns, or is seen off

Per machine name, the runtime keeps the abandoned call in flight (its
operation and when it began) until its goroutine returns. A later holder that
would drive the same machine handles it in one of three ways:

- **A stop** (`stopMachine`: a stop, archive, power-down or restart) first
  reads the machine's state, bounded by `machineStateReadTimeout`. A machine
  that reads stopped is stopped, and the stop finishes its own steps (the
  frozen record, the observed status, the published state) without asking the
  driver again. Otherwise it waits, while its own context lives, for the
  abandoned call to return, then stops the machine as usual.
- **A removal** (`destroyMachine`) waits, while its own context lives, for the
  abandoned call to return, then removes the machine as usual.
- **A start, resume, freeze or create** of the machine waits, while its own
  context lives, for the abandoned call to return before its first driver
  call. A machine is never started while a stop of it may still land.

A wait whose context ends returns that context's error. For a teardown, that
is the server's deadline: the server reads it as the pool not answering
(ADR 26-11-24-783 §2), leaves the box `archiving`, and retries. It is never a
refusal, which the server would settle as `failed`.

At most one abandoned call is in flight per sandbox machine. A second can only
begin once the first has returned, since every driving of the machine holds its
power lock and waits for the first. A goroutine left behind is therefore
bounded by the machines with a hung driver, not by the server's retries.

The abandoned call is marked in the pool's lock tree, as the power lock and the
boot mark are (ADR 26-11-26-536 §4). The mark is a shared file lock on
`<machine>.abandoned`, held for as long as the call runs. A waiter in another
process of the pool polls it: during a handover the old agent may let go of the
power lock with a stop still running, and the new agent must not start the
machine under it. The mark goes when the call returns, or when the process
holding it exits, which ends the call too.

What an abandoned archive leaves: the marker written, the harness fence
removed, `stopping` published, the proxy material still in place. A retry
completes it, at once if the machine reads stopped and otherwise once the
abandoned stop returns. In the reported incident the machine was already
off, so the first retry after the abandon would have archived the box.

### 3. A power-lock holder that outlives a limit is logged

`lockPower` and `tryLockPower` take the name of the operation that holds the
lock (`archive`, `stop`, `start`, …). While a holder holds the lock past
`powerHoldWarnAfter` (5 minutes, a constant), the agent logs a warning
naming the sandbox, the operation and how long it has held, and logs it again
every further 5 minutes until it lets go. 5 minutes is the server's teardown
deadline (26-11-24-783 §1) and half a healthy machine boot's own bound
(`machineStartTimeout`, 10 minutes), so a slow start logs once or twice and a
hung one keeps logging. It is a log line, not an action. This applies to both
runtimes, since the lock is `sandboxCore`'s.

An abandoned driver call logs when it is abandoned (machine, operation,
elapsed) and again when it finally returns (how long after, and its error).

### 4. Profiling stays with ADR 26-11-24-418

The issue's third ask, profiling the agent in place, is that ADR's. This one
adds nothing for it.

## Alternatives rejected

- **Release the power lock when the holder's request ends, abandoning the
  whole holder.** A holder's code after its driver call would then run
  without the lock: `stopMachine` writes the machine record and publishes
  state once `engine.Stop` returns, racing whichever holder took the lock
  next. Abandoning only the driver call keeps every step of the pool's own
  bookkeeping under the lock.
- **A deadline of its own on the driver call** (`context.WithTimeout` around
  `engine.Stop`). The hang is a driver that ignores its context, so a shorter
  one is ignored as the request's was. Where the driver honours it, the
  request's context already bounds the call.
- **Refuse a later operation while an abandoned call is in flight.** An
  archive or delete the agent answers with an error is settled `failed` by
  the server. Waiting while the request lives keeps the box `archiving` and
  retried until it converges, as 26-11-24-783 already does for a held lock.
- **Let a later stop or removal drive the machine alongside the abandoned
  call.** Every server retry would leave one more hung call behind, as each
  retry's would hang the same way. One in flight per machine bounds what
  leaks.
- **Exit the agent when a holder is overdue,** letting the handover
  (ADR 26-11-26-536) restart it, as SIGQUIT did by hand. It drops every other
  sandbox's in-flight work for one machine's driver, and turns a slow healthy
  boot into a restart loop.
- **Abandon every driver call under the lock, starts included.** An
  abandoned start leaves a machine booting whose placement and record no one
  makes, and the next start would find it running with nothing placed. The
  start's bound needs its own sizing against a slow healthy boot, as
  26-11-24-783's Deferred said. It stays deferred (below).

## Consequences

- One hung stop or removal no longer keeps a sandbox's power lock past its
  request. In the incident, the box would have archived on the first retry
  after the first attempt's deadline, about 5 minutes, not 47.
- A machine whose driver is hung shows in the pool's journal as an
  abandoned stop or removal, and as any holder past 5 minutes, without a
  goroutine dump.
- A hung driver call leaves one goroutine per machine until the driver
  returns or the agent restarts.
- A start of a machine with an abandoned stop in flight waits for it, and
  fails with its own context's error if the stop never returns. That box
  stays unusable until the driver is fixed or the agent restarts, as it was
  before, but the wait is now logged and other operations on it can proceed.

## Deferred

- **Abandoning a start, resume, freeze or create.** Each still holds the
  lock for as long as its driver call runs. Revisit when one is seen holding
  a power lock past `machineStartTimeout`. §3's log line is how it would be
  seen.
- **The Docker runtime's calls.** The Docker client honours its context, so
  the request's context already bounds them. §3's log covers them. Revisit if
  one is seen holding past its request.
- **A cap on an abandoned call's goroutine.** The call is left running
  because nothing can stop it. Revisit if a driver is seen hanging on many
  machines at once.
