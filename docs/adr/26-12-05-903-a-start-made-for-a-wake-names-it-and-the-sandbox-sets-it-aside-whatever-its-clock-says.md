# 26-12-05-903 — A start made for a wake names it, and the sandbox sets it aside whatever its clock says

- **Status**: Accepted with #2097 (amends [26-10-16-337](26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)
  §7: a boot also sets aside the wake its start was made for, and hands it
  over late, as a note for the next start, when its harness was launched
  without it; amends [26-10-16-420](26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md)
  §4, as amended by [26-11-17-583](26-11-17-583-a-sleep-may-leave-a-note-for-the-next-start.md),
  and with it [26-11-21-395](26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)
  §5: a thaw also sets aside the wakes due by the time its start was made for;
  §3 amended by [26-12-19-095](26-12-19-095-a-start-for-a-machine-the-pool-powered-down-hands-over-its-wakes-whatever-state-it-finds.md) §2: a start that finds
  running a machine the pool powered down on the sandbox's own request sends
  `autostop/resumed`, naming the wake if it was made for one)
- **Date**: 2026-12-05
- **Issue**: [#2094](https://github.com/discobox-ai/discobox/issues/2094)
- **Preserves**: 26-10-16-337 §§1–6 and 8; 26-11-15-829 whole (the wake is
  spent when the pool takes its start, fenced by `startEpoch`); 26-11-17-583's
  notes for the next start; 26-10-16-420 §4's after-thaw steps, their order
  and their lock.

## Context

Two clocks decide whether a wake is due. The control plane starts a
powered-down sandbox once **its** clock reaches the confirmed `wake_at`
(`server/internal/resources/sandboxes/power_reconcile.go`,
`!r.now().Before(*sb.WakeAt)`). The sandbox agent then sets aside only the
wakes due by **its own** clock (`sandbox-agent/autostop/autostop.go`,
`setAsideDueWakes`, `!wake.At.After(now)`). It does that on a boot
(`TakeDueWakes`, from `sandbox-agent/server/server.go` before the primary
launches) and on a thaw (`Resumed`, the pool's `autostop/resumed` call).

A container shares its pool host's clock, and a machine's guest keeps its own.
When either runs behind the control plane's by more than the start or thaw
takes, the wake that brought the sandbox back is not due yet inside it. It
stays pending, the next power-down's confirmation (`Confirm`) returns it as
already due, and the server starts the sandbox again at once: the next sleep
is undone. A wake that sits on a whole second (`discobox-power wake NAME --at
HH:MM`) gets no slack at all. #2090 fixes the same symptom when it comes from
truncation to whole seconds, not when it comes from skew.

The agent cannot fix this alone. A sandbox a person started just before its
wake has a wake that really is not due, and nothing the agent sees tells that
start apart from a skewed one. Nothing on the start path says which wake a
start was for:

- the server's wake start sends `startEpoch` and nothing else
  (`poolAgentClient.Start`, `server/providers/poolruntime/agent_client.go`);
- the pool's `tellResumed` posts an empty body
  (`pool-agent/sandboxruntime/power.go`);
- a boot's `TakeDueWakes` runs at agent start with nothing from the pool, and
  a re-boot's primary launches without waiting on the pool: its sources-ready
  file (`sandboxconfig.SourcesReadyPath`) lives in the config volume and is
  already there.

Every message on the way refuses a field it does not know: the pool API's
`PoolSandboxOperationRequest` (`additionalProperties: false`, ogen's
`unexpected field`). The sandbox agent's `autostop/resumed` takes no request
body, so its handler never reads one.

## Decision

**The scheduled wake's start carries the wake's time, as the confirmation gave
it, from the server through the pool to the sandbox agent. On a thaw and on a
boot the agent sets aside every wake due by that time as well as every wake
due by its own clock.**

### 1. The server names the wake on its start

The power reconcile's wake start (`sandboxPowerReconciler.wake`) sets the
sandbox ref's `WakeAt` to the `wake_at` it read and sends it with
`startEpoch`. No other start carries one: an explicit start, a use and a
restart are not made for a wake, and a wake still pending across one is handled
by 337 §7 as today.

The pool takes it as `wakeAt` on `PoolSandboxOperationRequest`, beside
`startEpoch`. An older pool agent's decoder refuses the field, so it is sent
only to a pool whose agent declared it takes it. The agent declares
`wakeStarts` on every status report, and the server records it on the pool
(`pools.wake_starts`, a new column, false on every existing row), as it does
the sentinel shapes. A pool that has not declared it gets the start without
`wakeAt`, as today, and its sandboxes keep today's behaviour until its agent is
replaced.

The time travels, not the wake's file name. The time is what the control plane
judged due. Every wake at or before it was due by the control plane's clock
when it sent the start, including two wakes that share the time. A name would
need a second column and would still miss those.

### 2. A thaw sets aside the wakes due by the start's time

When a start made for a wake thaws a frozen sandbox (a Docker pool's
`resumeLocked`, a machine pool's thaw), the pool's `autostop/resumed` call
carries `{"wakeAt": …}`. The sandbox agent sets aside, into
`~/.discobox/wake/.done/`, every wake due by the later of its own clock and
`wakeAt`, with the notes for the next start, as a thaw does today. The body is
optional: a thaw that no wake made (a person's start, a use) sends none, and
the agent judges by its own clock alone. An older agent never reads the body,
so it keeps today's behaviour.

### 3. A boot sets aside the wake, handing it over if it can

When a start made for a wake boots the sandbox, the pool calls a new
pool-only route, `POST .../autostop/woken` with `{"wakeAt": …}`. It sends it
once the agent answers, before it delivers the runtime-config document, under
the same power lock and scope as `resumed`. The agent then takes every wake
still pending that is due by `wakeAt`: the ones its boot left behind because
its clock was behind.

- **The primary has not launched yet:** the wakes go into `.done/` and join
  the boot's handover, so the primary's launch carries them in
  `DISCOBOX_WAKE`, as 337 §7 hands over any due wake.
- **The primary already launched without them:** the wakes go into
  `~/.discobox/wake/.next/` as notes for the next start (583), keeping their
  names (or the first free `<name>.<n>`) and their mtimes. They no longer ask
  for a start, so the next sleep is kept. Whatever next starts or thaws the
  sandbox hands them over. The agent is woken late rather than never, which
  is 337 §7's own rule for a wake its harness missed.

An older sandbox agent answers the new route 404, which the pool reads as
nothing to do, as it reads `resumed`'s. A start that finds the sandbox
already running sends neither call. That start booted and thawed nothing, and
a wake due inside a running sandbox stays as 337 §7 leaves it.

### 4. Neither call is the start's to fail

Both calls are detached from the caller and bounded, under the power lock, as
`resumed` is today: no power-down can confirm before they land. A call that
fails is logged and costs at most what it costs today, one sleep undone by the
wake it leaves behind.

## Alternatives rejected

- **A fixed skew allowance on the agent's due check** (a wake within N
  seconds of now counts as due). It is the smallest change. Rejected because
  it guesses a bound that real skew can exceed, and inside that bound it sets
  aside a wake that is not due when a person starts the sandbox just before
  it. The issue's "whatever the sandbox's clock says" rules it out.
- **The wake's name instead of its time.** It is what the confirmation
  carried, but the server keeps only `wake_at`. Two wakes on one time would
  leave one behind, and a name needs a second column and a guarded writer
  beside `wake_at`. §1.
- **The boot learns the wake before it starts**, from a file the pool writes
  into the config volume before `ContainerStart`, as it places the agent's
  keypair. That would make the handover exact. Rejected because only a
  container has a volume the pool writes before boot: a machine's
  `/etc/discobox` is placed through the running guest, after its agent may
  already be up. One mechanism for both runtimes, carried on the pool's
  existing call to the agent, is worth the late handover in §3's second
  case.
- **The boot's primary waits for the pool's word.** Every re-boot's harness
  launch would wait on the pool, and on an older pool that never sends it, a
  timeout. Rejected: a boot's latency should not depend on a message that is
  only needed when the clocks disagree.
- **The wake set aside into `.done/` when the primary already launched.** The
  sleep would be kept, but no harness would ever be handed the wake, where
  today it is handed over late, after one undone sleep. A note for the next
  start keeps the sleep and still hands the wake over.
- **The server's time sent, for the agent to correct its clock or offset its
  due check.** It is skew correction by another name. It still needs a bound
  for how stale the time is when it arrives, and it fixes nothing the wake's
  own time does not.
- **One route for both a boot and a thaw.** The agent cannot tell from its
  own state whether the start booted it or thawed it, and the two differ: a
  thawed harness is the one that froze and is handed nothing (420 §4), while a
  boot hands over. The pool knows which it did, so it says so by the route it
  calls.

## Consequences

- With the pool's or guest's clock behind the control plane's, a sleep with a
  wake ends with the wake under `~/.discobox/wake/.done/` (or `.next/`, §3),
  and the next plain `discobox-power sleep` stays asleep.
- The pool API's `PoolSandboxOperationRequest` gains `wakeAt`. The pool's
  status report gains `wakeStarts`, and the pool row gains `wake_starts` (an
  additive column; no backfill). The sandbox agent's `resume-sandbox-autostop`
  gains an optional body, and the agent gains `woken-sandbox-autostop`. The
  pool agent ships with the control plane that sends `wakeAt`; until a pool's
  agent is replaced, it is not sent.
- A harness started by a boot whose clock was behind may get its wake at the
  next start rather than at this one. A harness wrapper that reads
  `DISCOBOX_WAKE` sees the wake, late, among that start's notes.
- `sandbox-agent`, `pool-agent` and `server/internal/resources/sandboxes`
  design docs describe the calls when they land.

## Deferred

- **Handing a missed wake to a harness that is already running.** §3's second
  case hands it over at the next start. Revisit with 337's Deferred **Waking a
  running harness**, which is the same problem.
