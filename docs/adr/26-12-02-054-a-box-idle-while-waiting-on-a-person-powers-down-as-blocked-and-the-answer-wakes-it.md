# 26-12-02-054 — A box idle while waiting on a person powers down as `blocked`, and the answer wakes it

- **Status**: Accepted with #1970 (decides [26-10-16-337](26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)'s
  Deferred **An idle sandbox whose agent is blocked is frozen, not stopped**,
  and [26-10-16-420](26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md)'s
  Deferred **Freezing an idle sandbox whose agent is blocked on a person**;
  amends [26-11-16-372](26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md)
  §2, the power-down reasons gaining a fourth, `blocked`, between sleep and
  idle)
- **Date**: 2026-12-02
- **Issue**: [#1961](https://github.com/discobox-ai/discobox/issues/1961)
- **Relates to**: [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  §§3–4 (a program's reported `blocked`); [26-11-21-395](26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)
  (a machine pool's freeze); [26-11-17-583](26-11-17-583-a-sleep-may-leave-a-note-for-the-next-start.md)
  (a note for the next start); [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
  (`approvals` on the event, still proposed); [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md)
  (the in-sandbox credentials relay).

## Context

A box whose agent waits on a person, for a credential or a trust, still
counts as idle. It stops after its idle timeout (30 minutes by default), and
the agent's wait dies with it while the request stays pending (#1541). What
is true at `b53913ff`:

- **The idle policy is in the sandbox** (`sandbox-agent/autostop`,
  `Policy.Evaluate`). A program that reports `blocked` over OSC 7501 is idle
  from its report (424 §4), so the box stops at report + idle timeout.
  `TestEvaluateReadsReportedStatusInPlaceOfTheScreen` pins this.
- **Power-down has three reasons**: `exit`, `sleep` and `idle`, in that
  order (`powerDownAsked`, `server/internal/resources/sandboxes/power_reconcile.go`).
  The pool confirms the reason with the sandbox under its power lock, then
  freezes for `sleep` where its runtime can (Docker: 420; a machine whose
  driver can pause: 395) and stops for every other reason.
- **A wait on a person runs in the sandbox.** `discobox-access request --wait`
  and `discobox-access wait` poll the request's status every 2 seconds
  through the sandbox agent's loopback relay (`sandbox-agent/credentials`),
  which passes each call to the pool. The relay sees every poll and its
  answer, and keeps nothing.
- **The request is the control plane's.** It stays pending, and answerable,
  while the box is stopped or frozen. Answering it changes nothing about the
  box's power. A box frozen or stopped while waiting stays down until someone
  uses it, so the agent learns the answer only when a person happens to
  attach.
- **`approvals` on the box's event** (358, #1958) is the server's view of the
  same thing. It is still a proposal, and the sandbox cannot read it.
- **A harness may report `working` while it waits** (#1463): the wait is a
  background command. Working is activity, so such a box never idles at all.

## Decision

### 1. The sandbox decides it is waiting on a person, from what it sees

The sandbox is **waiting on a person** when either is true now:

- **its primary terminal's program reports `blocked`** (424 §3): a
  permission prompt, a question, a wait it chose to report;
- **a wait for an answer is in flight through its credentials relay**: the
  relay answered a credential or trust request's creation or status read
  with `pending` within the last minute. The relay records the request's
  kind and ID when it relays a `pending` answer, and forgets it when it
  relays a settled one or the minute passes. A poll every 2 seconds keeps it
  fresh; a wait that ended (timed out, killed, never started) ages out.

Neither trigger needs the control plane. The relay's is first-hand and
covers a wait with no program status at all: a plain shell, a harness that
reports nothing, or one that reports `idle` while a background wait runs.

### 2. Idle and waiting is a fourth power-down reason, `blocked`

The idle policy is unchanged: activity, leases, holds and a `working` report
hold the box up as they do today, and the idle timeout is the same. When the
box is idle **and** waiting on a person, its autostop status reports
`blocked: true` beside `idle: true`. The power reconcile reads it as the
reason `blocked`, ranked `exit`, `sleep`, `blocked`, `idle`. A pending sleep
still owns power-down (26-11-04-746), and an exited primary still wins
(372).

`blocked` is confirmed as `idle` is, fresh under the pool's power lock:
idle now **and** still waiting on a person now. A person who attached since
the report, or an answer that came, refuses it. Confirming `idle` is refused
while the sandbox is waiting on a person, so a status reported before the
wait began cannot stop it as idle; the next report asks for `blocked`.

### 3. The pool freezes for `blocked` where it can, and stops where it cannot

The runtime treats `blocked` as it treats `sleep`: Docker pools pause the
container (420), a machine pool freezes the machine where its driver can
pause (395), and every other runtime, or a freeze that fails, stops. Frozen,
the waiting process, its harness and its prompt are kept whole and carry on
when thawed. The wall clock runs on through a freeze, so a `--wait` whose own
timeout passed while frozen ends on its next poll, answering pending with
exit status 3, as a wait that runs out does today; resuming it
(`discobox-access wait`) reads the answer.

### 4. The wait is never lost silently

- **Answering wakes the box.** Answering a pending request — a credential
  request approved or denied, a trust request approved or denied, an adoption
  or API-access request decided — whose requesting box is down for
  `blocked` (stopped or frozen, its recorded power-down `blocked`) wakes it.
  The answer marks the box's power reconcile in its own transaction, so no
  crash between the two loses it. The reconcile, which stays the one writer
  of the box's wake, schedules it for now when any request of the box was
  answered since shortly before the power-down (two minutes: the box
  confirmed `blocked` on a wait it last saw up to a minute earlier, and the
  reconcile an answer marked may have read the box before its power-down was
  recorded). It asks on every run and again right after it records a
  `blocked` power-down. It then starts the box as it starts any due wake
  (26-11-15-829): a frozen box thaws, a stopped one boots. A box down for any
  other reason is not woken: it was not waiting. An answer the box had
  already seen before it went down costs one thaw.
- **A stopped box is told what it was waiting on.** Confirming `blocked`
  writes a note for the next start (583), `~/.discobox/wake/.next/blocked`,
  naming each request the relay saw pending and the command that resumes its
  wait (`discobox-access wait request <id>`, `… wait trust <id>`), or, with
  none, that its program reported `blocked`. A boot hands it to the
  relaunched harness with the wakes; a thaw sets it aside unread, as it does
  every note (420 §4), since the waiting process is still there.
- **It is recorded.** `blocked` is the box's recorded power-down reason, so
  `ls`, the console and the event stream say why it went down.

### 5. The bound is the box being down

A box down for `blocked` holds no CPU and, stopped, no memory. It stays down
until the answer wakes it or someone uses it, as a sleeping box does; nothing
times it out. A request nobody answers leaves a box down, not one running
forever. A program that reports `working` is working: a harness that reports
`working` while it waits (#1463) holds its box up until its report is fixed
there, not here.

An agent that reports `idle` (waiting for its next instruction) is not
waiting on a person and still stops as `idle` (337's open question): there
is no answer coming to wake it, and no prompt worth freezing.

## Alternatives rejected

**Trigger on `approvals`, the server's pending requests (358).** The server
knows of every pending request, including one no process in the box waits
on. It was rejected because the decision would move out of the sandbox, which
decides every other power-down (337): the server would have to push the fact
into the sandbox (as it pushes `SetControlPlanePower`) or choose the reason
itself and bypass the sandbox's fresh confirmation. 358 is also still
proposed. A request nobody in the box waits on and whose program does not
report `blocked` has no wait to keep. Revisit if a box is lost waiting on a
request that neither trigger sees.

**Hold the box running while it waits, up to a bound.** This keeps the wait
on every runtime, including one that cannot freeze. It was rejected because a
box holding its share of the pool for hours while a person is away is what
idle stop exists to prevent, and at the bound the wait is lost anyway. A
freeze keeps the same process at no CPU, and the wake on answer covers the
runtime that can only stop.

**Have `discobox-access` take a keepalive lease while it waits.** No new
reason would be needed. Rejected on the same ground as holding, and because
the client knows nothing of the sandbox it runs in (`access/DESIGN.md`: its
only dependency is the protocol package).

**Report it as `sleep`.** A sleep consumes a request file and skips the
fresh idle check (337 §5), and a person who attached since would be frozen
out. It would also read in `ls` as an agent having asked to sleep.

**Write the wake in the answer's transaction.** It is one write instead of
a mark and a reconcile. It was rejected because it puts a write to the box's
row into four answer transactions, each with its own locks: a deny on the
box's delete locks the box and then its requests, and a deny that locked the
request and then the box would deadlock with it. It would also make each
answer a second writer of the wake beside the power reconcile, on an epoch
it read itself. A dirty mark is written where every answer already writes
its marks.

**Wake on every request answered, whatever the box is down for.** A box down
for idle, sleep or exit was not waiting on the answer; starting it would
start boxes nobody needs.

## Consequences

- A box waiting on a person is frozen (or stopped) after its idle timeout,
  and comes back on its own when the person answers, from the inbox or the
  CLI, without attaching.
- `blocked` is a new value of the power-down reason in the API, the event
  stream and the pool and sandbox-agent contracts. Server, pool and sandbox
  agent ship together (372 §4); an agent older than this never reports it.
- A frozen box keeps its memory on the pool host for as long as nobody
  answers, as a sleeping box does.

## Deferred

- **A harness that reports `working` while it waits** (#1463). Revisit when
  its report is fixed: then it idles and this applies.
- **`approvals` as a trigger.** Revisit as above, once 358 is accepted.
