# 26-12-19-095 — A start for a machine the pool powered down hands over its wakes, whatever state it finds

- **Status**: Accepted by merging #2645, 2026-12-19. On #2518 the co-owner
  chose to settle #2586's departure from 903 §3 and 395 §4 by an ADR, landed
  before #2586 merges. The design below is this ADR's.
- **Date**: 2026-12-19
- **Issue**: [#2518](https://github.com/discobox-ai/discobox/issues/2518)
- **Amends**:
  [26-12-05-903](26-12-05-903-a-start-made-for-a-wake-names-it-and-the-sandbox-sets-it-aside-whatever-its-clock-says.md)
  §3: a start that finds a machine running sends `autostop/resumed` when the
  pool powered the machine down on the sandbox's own request and nothing has
  told its guest it resumed since.
  [26-11-21-395](26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)
  §4: a paused machine with no freeze recorded is not always its provider's
  pause. When the pool powered it down, a start other than the state poll's
  resume runs §5's after-thaw steps.
- **Preserves**: 903 §§1, 2 and 4; 395 §§1–3, 5 and 6, and §4's rule for every
  machine the pool did not power down;
  [26-10-16-337](26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)
  §7 (a use ends the sleep, and a wake not yet handed over stays due);
  [26-10-16-420](26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md)
  §4 (a thawed harness continues where it froze, and is told nothing).

## Context

A machine pool powers a sandbox down when the sandbox asks it to: a sleep,
an idle or blocked power-down, an exit. Each request is confirmed by the
sandbox agent first. The pool freezes the machine where its driver can and
the reason calls for it, and stops the machine when the freeze fails (395 §3).
Two rules then decide what the next start owes the guest:

- 903 §3: "A start that finds the sandbox already running sends neither
  call." A start that booted nothing and thawed nothing has nothing to hand
  over.
- 395 §4: a paused machine the pool did not record freezing is a pause its
  provider made. The state poll resumes it (619 §5), and the pool gives that
  resume the runtime-config document alone, never `autostop/resumed`
  (`pool-agent/REVIEW.md`, "A provider's pause is not a sleep").

Both rules assume the machine's state says what the pool did to it. On
Archil it does not (#2518). The occurrences there took two paths:

- **Found running (first and third).** In the first, a freeze timed out with
  Archil's pause still `pending`, though the guest had already frozen: its
  kernel logged a virtual machine fork, and its journal went quiet. The stop
  that followed reported success without stopping anything. In the third,
  the freeze took and was recorded. The state poll then read the sandbox,
  pending or resuming, as stopped and cleared the recorded freeze
  (`settleFrozen`). Either way, the wake's
  start found the machine running in the boot it slept in and sent neither
  call. The agent restarted in place (`discobox-wire-in-place`) found its
  handover marker already belonged to this boot, so its `TakeDueWakes` took
  nothing. The wake stayed pending. The box sat idle for 30 minutes and
  confirmed an idle power-down, which returned the wake as due. The server
  then started the box a second time, about an hour after the wake.
- **Found paused, then resumed early (fourth and fifth).** The freeze was
  recorded, then cleared while the machine still read paused. To the pool
  it was now its provider's pause, and the state poll resumed it about 25
  seconds later (#2585) with its document alone. Nothing told the guest it
  resumed. The wake's start found the machine running, and sent neither call.

In every occurrence, nothing told the guest it resumed between its
power-down and the wake's start. #2618 is the other case: the state poll's
settle of a resume by the provider told the guest it resumed, with no wake
named, before the wake came due (#2518's second occurrence).

The issue names two defects: the stop that reports success, and the start
that drops the wake. It asks for the second to be fixed, because that fix
holds whatever the provider reports. #2586 fixes both. Its check of a stop
reported done cannot catch Archil's `pending`, because the driver reads it
as stopped.

## Decision

**The pool records that it powered a machine down on the sandbox's own
request, and the record, not the state the start finds, says what the start
owes. Every start but the state poll's resume hands over the wakes of a
machine the pool powered down, as a thaw does, whether it finds the machine
running or paused.**

Below, "the record" is this record, and "a start" is an explicit start, the
wake's start and a use's start (`EnsureSandboxRunning`). The state poll's
resume is named on its own.

### 1. The record's lifecycle

The machine record gains a field saying the pool powered the machine down on
the sandbox's own confirmed request. Under the power lock, after the
confirmation and before the freeze or the stop, the pool writes it. It writes
none for a power-down carried out unconfirmed, whose agent did not answer.

What leaves it set:

- **A stop.** A stop can report success with the guest still up, so unlike
  the freeze's field, the record survives it.
- **The state poll's stopped read of a recorded freeze** (`settleFrozen`). It
  clears the freeze and leaves the record. This covers the third occurrence.
- **The state poll's resume** of a paused machine, unless it boots the
  machine (§3).

What clears it:

- **The after-thaw steps**, wherever they run: a start's (§§2–3), and the
  state poll's settle of a machine that runs again outside the pool
  (`settleFrozen`'s running read, 395 §4's third row). That settle runs the
  steps with no wake named, which is #2618's case. This ADR leaves it as it
  is.
- **A start or a resume that boots the machine**, however it then ends. A
  boot hands over the wakes due itself (903 §3), and its handover carries on,
  detached, after its caller leaves.
- **A power-down that returns an error**, when it wrote the record itself
  and the machine reads running after it. A machine running after a failed
  freeze and a failed stop never froze as far as the pool can tell, and the
  control plane, told the power-down failed, makes no wake start for it. A
  machine that reads anything else after the error keeps the record. If it
  froze, the next start owes it the after-thaw steps. A record an earlier
  power-down left stays as well, for example one whose sleep the state poll
  resumed early (§3). The control plane still holds that power-down's wake,
  and its start still owes the handover.

### 2. A start that finds the machine running hands over the wakes

This amends 903 §3. A start that finds the record set on a running machine
runs the after-thaw steps. It delivers the runtime-config document and calls
`autostop/resumed`, naming the wake if the start was made for one (903 §2's
body). If the start restarts the agent in place, it calls `autostop/resumed`
once the restarted agent answers. Nothing booted or thawed, so the start
records no agent run start for the idle clock (395 §5's third step). The
agent restarted in place records one, as any start of the agent does.

It is `resumed` and not `woken` because the guest is in the boot it slept
in. In every occurrence that guest had frozen, and its harness continues
where it froze, as after a thaw (420 §4). The wake is set aside, so the next
sleep is kept, and the harness is told nothing.

Every start that finds a running machine without the record still sends
neither call.

### 3. A paused machine with the record is the pool's power-down, except to the state poll

This amends 395 §4. A start that finds a paused machine with no freeze
recorded, but with the record set, resumes it and runs 395 §5's after-thaw
steps whole, as a sleep's thaw.

The state poll's resume of that machine is the one start nobody asked for.
It gets the document alone, as a provider's pause (395 §4), and leaves the
record set, so the wake's start still hands the wake over. What made the
start decides this, not what the start finds.

A state-poll resume that boots the machine clears the record. That happens
when the resume leaves the machine stopped and it boots fresh, or when a
moved placement restarts it. That boot was made for no wake, so
`TakeDueWakes` takes only the wakes due when it boots. The wake's start
later finds the machine running with nothing owed, and the wake stays
pending until the next power-down's confirmation returns it. That costs one
sleep, as 337 §7 accepts for a box started before its wake. Keeping the
record across the boot instead would tell a harness launched fresh that it
resumed. Its wake would be set aside where that harness never sees it. #2585,
which stops the poll resuming a powered-down machine early, removes the case.

### 4. A use ends the power-down

A use's start goes through §§2–3, hands over the wakes now due with no wake
named, and clears the record. A wake not yet due stays pending, as 337 §7
leaves a wake in a sandbox a use started early.

903 §4 holds for both calls: neither is the start's to fail, and one that
fails costs at most one sleep undone.

## Out of scope

- **#2618:** the state poll's settle of a resume by the provider, which tells
  the guest it resumed before the wake comes due (§1).
- **#2585:** the state poll's early resume of a powered-down machine (§3).
- **Archil's `pending` read as stopped,** and its pause given up back to
  `running`: archil driver fixes in discobox-ai/vm.

## Alternatives rejected

- **Keep 903 §3 and fix only the stop that reports success.** #2586 reads
  the machine's state after a stop reported done and treats a machine still
  up as stalled. That check is wanted, but it trusts the driver's read, and
  archil reads `pending` as stopped, so it cannot catch #2518's case. The
  fourth and fifth occurrences have no false stop in them at all. The issue
  picks the start-side fix because it holds whatever the provider reports.
- **Accept the undone sleep, as 903 §4 accepts a failed call.** 903 §4 accepts
  one sleep undone when a call fails. Here no call is made. The loss is about
  an hour and an idle cycle, and it recurs on Archil whenever a freeze times
  out.
- **A boot identity.** The agent would report its boot ID and the pool would
  store the one it powered down. A start that finds the same boot running
  would owe the handover. That is the signal for #2518's running case. It
  costs a new agent report and a stored value, and it still needs the record:
  an unchanged boot ID says the guest did not reboot, not that the pool
  powered it down. It would also settle the open item below, a start outside
  the pool. That case has not been seen, and it is not worth a contract
  change on both agents.
- **`autostop/woken` instead of `resumed` for a machine found running.**
  `woken` takes the wakes due by the start's time. When the primary already
  launched, it moves them into `.next/` as notes for the next start (903 §3).
  A note asks for no start, so the harness gets the wake only at whatever
  start comes next. For a guest that froze, that hands the harness a wake it
  already continued from. `resumed` treats the guest as what it was in every
  occurrence: thawed in the boot it slept in.
- **Hand over only on a wake's start.** Every other start that found the
  record set would send nothing and leave the record set. A use would then
  not end the sleep that 337 §7 says it ends, and would go without the
  after-thaw steps that 395 §5 gives every start.
- **The after-thaw steps on the state poll's resume too.** It is the simplest
  rule for a paused machine: the record decides, whatever made the start.
  #2586's first version did this. Replayed against it, the fourth and fifth
  occurrences dropped the wake. The poll's resume told the guest it resumed
  with no wake named, the guest set aside only the wakes due by then, the
  record was cleared, and the wake's start found nothing owed. On the builds
  where those occurrences ran, the poll's resume sent the document alone,
  and there was no record.

## Consequences

- After a power-down on a machine pool whose freeze timed out, the wake's
  start sets the wake aside, whether the stop that followed stopped the
  machine, left it running, or left it paused. This holds unless the state
  poll told the guest it resumed first (#2618) or booted it first (§3). A
  machine that booted gets its wake in `DISCOBOX_WAKE`. On a running or paused
  one, the harness continues where it froze, and nothing tells it of the wake
  (420 §4). The gain is that the next sleep is kept and no second start is
  made. In #2518 that second start came about an hour after the wake.
- A guest that never froze, because Archil gave up the pause and the stop
  reported done, is treated as a thawed one. Its wake is set aside, though
  its harness is not one that froze. Today, a later boot hands that wake over
  late. The pool cannot tell this guest apart from one that froze.
- The machine record gains a field. It is additive, and a record written
  before it reads as not powered down, which is today's behaviour. No API,
  schema or sandbox agent change: `autostop/resumed` and its body are 903
  §2's.
- A container pool is unchanged. Its freeze and stop are the pool host's own,
  and its state reads true.
- `pool-agent` design and review docs describe the record and both starts
  when they land, including the change to `pool-agent/REVIEW.md`'s rule that
  a provider's pause is never told it resumed.

## Open

- **A machine started outside the pool while the record is set** (a person
  starting it from the provider's console). The pool's next start tells its
  guest it resumed, and sets aside the wakes due by then, as a use would. The
  pool cannot tell that start apart from #2518's stop that did not stop.
  Leave it unless it is seen.
- **For implementation:** the field's name, how a start learns it is the
  state poll's resume, and whether a failed `resumed` call still clears the
  record (903 §4 bounds the cost either way).
