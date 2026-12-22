# 26-12-22-301 — A start that delivers a stopped box's source also starts the box

- **Status**: Accepted. Supersedes one rule in
  [26-11-03-618](26-11-03-618-a-discobox-owed-its-delivery-is-never-started-and-attach-repairs-it-to-deliver.md)
  §2: that `discobox start` and the console's start deliver the source
  "instead of sending the start". The rest of that ADR stands, including the
  server's refusal to start a box before its source is delivered.
- **Date**: 2026-12-22
  Accepted by merging [#2779](https://github.com/discobox-ai/discobox/pull/2779), 2026-12-22
- **Issue**: [#2778](https://github.com/discobox-ai/discobox/issues/2778)
- **Relates to**:
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md),
  under which a stopped box stays stopped until something uses or starts it.
  [26-11-04-167](26-11-04-167-an-explicit-start-waits-for-its-pool-to-return.md)
  §3, which says that a newer power instruction wins over a start that is still
  waiting. §3 below keeps that rule for a start that waits in the client.

## Context

A box can wait for its source: a client on the person's machine has to deliver
the source before the box is ready. The server refuses to start the box until
then. ADR 26-11-03-618 §2 therefore has `discobox start` deliver the source and
send no start. It assumes that the delivery runs the box.

The assumption is wrong for a box that is down when its source arrives. This is
what `main` does at `8355821e9`:

- The box's container or machine normally runs while the box waits. The
  server's create asks the pool to start it.
- The delivery makes the server send the create again. The pool then starts
  only a container that has never started (`pool-agent/sandboxruntime/runtime.go`),
  or a machine with no recorded successful start (`resumeCreate` in
  `machine.go`). A box that ran and went down stays down.
- `deliverInsteadOfStart` (`cli/internal/cli/push_attach.go`) reports the
  delivery as the start. `discobox start` prints that the box started, and the
  box is still down. A second `discobox start` runs it.

A waiting box can be down for several reasons:

- A person stopped or paused it.
- It powered itself down, because it was idle, an agent asked it to sleep, or
  its primary terminal's shell exited. The server's power reconciler does not
  exempt a box that waits for its source.
- Its pool restarted.
- A person stopped it before its container ever ran. `main` refuses this stop
  with a 409. [#2772](https://github.com/discobox-ai/discobox/pull/2772)
  accepts it, and the create after the delivery then leaves the box down. The
  sponsor of that PR measured this on a live Docker pool.
- It failed, and `discobox start` repaired it. On a machine pool, a repair stops
  the machine and keeps it, with the record that it has run. The create after
  the delivery therefore leaves it stopped. On a Docker pool, a repair makes a
  new container, and the create after the delivery starts it.

A start sent straight after the delivery has its own problem. The pool runs one
operation on a box at a time, so the start queues behind the create. The server
gives the start two minutes (`sandboxReachableStallTimeout`). If the create
takes longer, the start fails although the delivery worked. The review of #2772
traced that failure to a 500.

The API already tells a client whether a box is down. `runtime.runtimeState` is
`stopping`, `stopped` or `suspended` for such a box. A container that was
created and never started also reads `stopped`.

## Decision

These rules apply to `discobox start` and to the console's start, on a machine
that can deliver the box's source. Elsewhere the client sends the start, and the
server's 409 says how to deliver the source, as today.

### 1. The client starts a box that is down after the delivery

The client delivers the source, after repairing a failed box as it does today.
It then reads the box as the server has it once the delivery is reported.

- If `runtimeState` is `stopping`, `stopped` or `suspended`, the client starts
  the box, as §2 and §3 describe.
- If `runtimeState` has any other value, or is absent, the client sends no
  start. This is today's behaviour.

The reason the box is down does not matter. The person asked for the box to
run, and the delivery alone does not run it. A repaired box needs no rule of its
own, because it also reads `stopped`.

The read comes after the delivery because a delivery can take minutes, and a box
can go down by itself during it.

### 2. The start waits for the create to finish

After the delivery, the client waits until the server has finished the create
that the delivery caused: `state` is `ready`, and `observedGeneration` equals
`generation`. Then it sends an ordinary start.

- The wait has no fixed total limit. It ends with an error when the create stops
  making progress, as the client's existing wait to deliver a source does. The
  status line says what the client is waiting for.
- If the create fails, the command fails with the create's error and sends no
  start.
- If the start fails, the command fails with the start's error. The source is
  already delivered, so the next `discobox start` is an ordinary start.
- The client reports the box as started only after the start succeeds.

The client does not need to know whether the create already started the box. A
start does nothing to a box that is running.

### 3. A newer stop wins over the waiting start

The server keeps a number for each box, `WakeEpoch`, which moves with every
start, stop, restart, repair, and successful pause that somebody asks for. A
delivery does not move it. The server already refuses a waiting start when the
number has moved.

- The API returns this number with the box, as an opaque value. A start request
  can carry the value back.
- The client reads the value before it delivers the source. If it repairs the
  box, it uses the value from after the repair. The start in §2 carries it.
- If the value has moved, the server refuses the start with a 409. The check and
  the acceptance of the start are one step, so no stop can be accepted between
  them. The start is then ordered like any other start.
- After that refusal, the client reads the box again. If the box is running,
  because somebody else started it, the command succeeds. Otherwise the command
  fails, and says that a newer instruction replaced the start.

A stop that somebody makes during the delivery or the wait therefore holds.

A server from before this change returns no value. The client then sends the
start without one, and that start wins over a stop made during the wait.

### 4. No other command starts the box this way

`discobox push` still delivers the source and leaves a stopped box stopped. The
person asked to send the source, not to run the box. An attach already runs a
stopped box, because the server starts a box when something uses it.

## Alternatives rejected

**Send the start only when a person stopped or paused the box.** The issue
proposed this rule. It leaves the same false "started" for a box that went idle,
whose shell exited, or whose pool restarted. The client also cannot apply the
rule exactly. `powerDown` is absent after a person's stop, and also after a
crash.

**Decide from a read taken before the delivery.** This is one read fewer. It
misses a box that goes down during a long delivery, and it needs a separate rule
for a failed box, which differs between Docker and machine pools.

**Let the client's start win over a stop made while it waits.** This needs no API
change. But the wait has no total limit, so the start could undo a stop made
minutes after the person typed `discobox start`. ADR 26-11-04-167 §3 already
decided the opposite for a start that waits in the server.

**Send a start after every delivery.** Most boxes are up when their source
arrives, and need no start. Each of those starts would queue behind the create,
and would fail with a 500 when the create takes more than two minutes. An
earlier version of #2772 did this, and its review found the failure. Making
every start wait for the create would avoid the 500, but `discobox start` would
then take longer for boxes that need nothing.

**Send the start immediately, only to a box that is down.** A later version
of #2772 did this. The start still queues behind the create, so a
create that takes more than two minutes still ends in a 500.

**Have the server start the box when the delivery is reported.** Every delivery
makes the same report, whether it comes from a create, an attach, `discobox
push` or `discobox start`. A delivery by `discobox push` would undo a stop that
somebody else made.

**Add a "start it too" field to the delivery report.** This would let the server
tell the callers apart, and the client would not have to wait. But the server
would have to store the request until the create finishes, and drop it when a
later stop arrives. ADR 26-10-12-711 rejected storing that a box should be
running. One client wait does not justify it.

**Keep §2 and change the message.** `discobox start` could say that the source
was delivered and that the box is still stopped. The person would then have to
type the same command again, with nothing to decide in between.

## Consequences

- One `discobox start` runs a box that is down once its source is delivered,
  unless somebody stops the box in the meantime.
- That command takes longer than today, because it waits for the create and the
  start. For a box that is up, the only added work is one read.
- If the client is interrupted between the delivery and the start, the source is
  delivered and the box stays down. The next start or use runs it.
- A box can still go down after the client's read, while the create runs. The
  pool can also be late to report that a box went down. The client then sends no
  start, and prints that the box started, as today. The next start runs the box.
  Closing this gap would make every delivery wait for the create, including for
  boxes that are up. We accept the gap instead.
- The API gains one value on the box and one optional field on the start
  request. The server already has the number and the check.
- When this ADR is accepted, the `Status` line of ADR 26-11-03-618 names it and
  the rule it supersedes. `cli/DESIGN.md` changes with the code.
