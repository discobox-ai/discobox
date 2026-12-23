# 26-12-23-703 — A pool at its machine limit takes no new sandboxes, and says why

- **Status**: Proposed. If accepted, it supersedes
  [26-11-15-831](26-11-15-831-the-server-reads-a-drivers-machine-limit-and-the-pools-agent-reports-it.md)'s
  deferred item (a create refused with `ErrCapacity` reported as a capacity wait)
  and §4's "A create past it is refused by the provider and reported as that
  failure", and the same rule in
  [26-10-09-106](26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md)
  §4. It amends
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3-4 (when an automatic repair is recorded and counted),
  [26-11-25-133](26-11-25-133-a-box-its-own-egress-restricts-is-provisioned-before-it-is-a-box.md)
  (the wait for a snapshot), and
  [26-11-26-003](26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)
  (one more health condition, which the server also reads to hold repairs).
- **Date**: 2026-12-23
- **Issue**: [#2868](https://github.com/discobox-ai/discobox/issues/2868), its
  first part
- **Depends on**: [discobox-ai/vm#428](https://github.com/discobox-ai/vm/issues/428),
  so the boxd driver returns `machine.ErrCapacity` with a credential that can't
  read the org's limit

## Context

boxd caps how many machines an org may have. Stopped machines count, and so do
other members' machines. A boxd pool on the dev server reached the cap on
2026-12-23. It still reported `ready` and schedulable, so the server kept
sending it new boxes. Each one ended `failed` with the raw gRPC error, and so
did its automatic repair.

Checked against `main` at `b6d37b971`:

- A machine pool always reports itself schedulable (`machinePoolStatus`,
  `pool-agent/machines.go`), unless a health condition holds it. No condition
  covers machines.
- Nothing in discobox reads `machine.ErrCapacity`.
- The pool's agent makes every sandbox machine and snapshot build machine. A
  start usually boots an existing machine. It destroys the machine and creates
  a new one when a create was cut short, or when a machine made from a snapshot
  doesn't come up. An archive stops the machine and keeps it,
  because the machine's disk is the box's tree. Deleting a box destroys its
  machine.
- A repair is an archive followed by a create. The create finds the box's
  machine if it has one. So repairing a box needs a new machine only when the
  box has none.
- The server already refuses a create on a ready pool that isn't schedulable,
  with the messages of the pool's health conditions (26-11-26-003 §4). It does
  so only for a box it holds no runtime state for. For a box with runtime state,
  it sends the create to the pool's agent without that check.

"Full" below means the provider refused a new machine because of its machine
limit.

## Decision

### 1. The pool's agent reports a `machines` condition

A machine pool's agent adds a health condition of type `machines` to its status
report. Its status is `ok` or `full`. `full` holds the pool: the agent reports
`schedulable: false`, and the pool stays `ready` and not degraded.

The agent sets `full` when its driver refuses any machine create with
`machine.ErrCapacity`: for a box, for a snapshot build, or during a start. The condition's
message is written by discobox. It says that the provider is at its machine
limit, that deleting a box frees a machine, that archiving one doesn't, and that
existing boxes still start. The agent logs the driver's error and keeps it out
of the message. `discobox admin pool ls` and `pool get` show the condition as
they show the others.

Nothing in this decision applies to a pool whose driver reports a `MaxRunning`
cap for the sandbox's OS. Such a driver also returns `ErrCapacity` when too
many machines are running, and a create that starts its machine can't tell the
two refusals apart. Those pools behave as they do today.

The agent reads only `ErrCapacity`, never error text. Recognizing the
provider's refusal is the driver's job.

### 2. The condition clears on a destroy, or after five minutes

The agent sets the condition back to `ok` when either happens:

- The agent destroys one of its pool's machines, commits a snapshot build's
  machine, or creates a machine successfully. A commit frees the build's place
  under the limit, because committed machines don't count.
- Five minutes pass since the last refusal.

The second rule covers room made by someone the pool can't see: another pool,
another org member, or a raised limit. If the provider is still full, the next
create is refused and sets `full` again. The agent keeps the condition in
memory. After an agent restart, the next refusal sets it again.

### 3. A new box fails at once, with the reason

While the pool is `full`, the check from 26-11-26-003 §4 refuses a create for a
box the server holds no runtime state for, with the condition's message. That
covers every new box. It also covers a repair of a box whose create never
succeeded. The server doesn't wait, and it doesn't try another pool: a box is
placed only on its own pool.

A create or start that reaches the pool and is refused for capacity returns a
typed pool agent error. The server reports it as the same "this pool takes no new
sandboxes" failure, with the same message, instead of the raw provider error.
The agent reports its status before it answers that request, so the server
already sees `full` when it handles the failure.

Starting, stopping, archiving, and unarchiving an existing box work as before,
and so does repairing a box the server holds runtime state for.

A create that fails returns no runtime state to the server, even when the pool
had already made the box's machine. The box may have failed to start, its
agent may not have come up, or the answer to its create may have been lost. A
repair of such a box is refused while the pool is `full`, although it needs no
new machine. It waits until the condition clears. We accept that, because the
server can't tell these boxes from boxes that have no machine.

### 4. Automatic repairs wait for room

While the pool's `machines` condition is `full`, the server records no
automatic repair for a box there that has no container. The action is refused
with the condition's message, and the box keeps its one automatic repair for
later.

An automatic repair that the provider refuses for capacity also doesn't count as
that one repair. The action that asked for it gets the refusal and does not
record a second repair.

A person can ask for a repair at any time. §3 says which repairs are refused
while the pool is `full`.

### 5. Snapshot builds wait for room

While the pool is `full`, the agent starts no snapshot build. A build refused
for capacity records no plan failure, so the plan isn't parked for an hour. The
next create that wants the snapshot after the condition clears asks for the
build again.

A create that would wait for a snapshot (26-11-25-133) is refused as full
instead, if it needs a new machine. It neither waits for a build that won't
start nor falls back to the base.

## Open, for implementation

- The problem type and HTTP status of the pool agent's error.
- How the server records that a refused automatic repair doesn't count.
- The exact wording of the condition's message.

## Alternatives rejected

- **Count machines against the limit before the provider refuses.** boxd reports
  the org's count with its limit, which is what 26-11-15-831 was waiting for.
  disco-vm exposes only the limit, the pool's agent may not be allowed to read
  either, and the server reads the limit only on its own converge passes. A
  count would also be stale in an org that other people create machines in. It
  would save one refused create each time the pool fills. Revisit if disco-vm
  exposes a count the pool's agent can read.
- **Clear the condition only when the pool destroys a machine.** A pool filled
  by other members' machines might hold none of its own to destroy, and would
  stay full forever.
- **Create a machine to test for room.** It costs a machine on the provider and
  takes the free slot a box could have used.
- **Have the server mark the pool full from the failed create.** The agent is
  the only writer of pool conditions and of `schedulable` (26-11-26-003 §3),
  and it already sees snapshot builds, which the server doesn't drive.
- **Keep new boxes waiting until there is room.** Room appears only when someone
  deletes a box, which may be never. The person creating the box is better
  served by the reason now.
- **Place the box on another pool.** A box's pool is chosen when it is created,
  and placement only checks that pool.
- **Report the pool not ready.** The server refuses every request into the boxes
  of a pool that isn't ready, and deleting boxes is how room is made.
- **Match the provider's error text in discobox.** It would break when the
  provider changes its wording, and each driver would need its own match.

## Not changed

- Idle boxes keep their machines. Destroying them was the second part of #2868,
  and the co-owner took it out of scope on 2026-12-23.
- A limit that refuses a pool's own machine is still that pool's failure.
- `maxMachines` is still only reported (26-11-15-831 §§1-3).

## Consequences

- At the limit, a boxd pool shows `machines full`, refuses new boxes with a
  reason, and recovers without anyone touching it.
- While the pool stays full, one create every five minutes or so may reach the
  provider and be refused. It fails with the same message.
- A box refused at create is `failed`. A box the server refused was never sent
  to the pool, so using it doesn't repair it. Once there is room,
  `discobox admin box repair` creates it.
- A snapshot build can still take the last free machine, so a box create right
  after it is refused. The condition clears when the build commits its machine,
  or destroys it after a failure.
- Until discobox's disco-vm pin includes vm#428, a pool whose credential can't
  read the limit behaves as it does today.
