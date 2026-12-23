# 26-12-23-703 — A pool at its machine limit takes no new sandboxes, and says why

- **Status**: Proposed. If accepted, it supersedes
  [26-11-15-831](26-11-15-831-the-server-reads-a-drivers-machine-limit-and-the-pools-agent-reports-it.md)'s
  deferred item (a create refused with `ErrCapacity` reported as a capacity wait)
  and §4's "A create past it is refused by the provider and reported as that
  failure", and the same rule in
  [26-10-09-106](26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md)
  §4 and
  [26-10-23-551](26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md)
  §3. It amends
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §§3-4 (when an automatic repair is recorded and counted),
  [26-11-25-133](26-11-25-133-a-box-its-own-egress-restricts-is-provisioned-before-it-is-a-box.md)
  (the wait for a snapshot),
  [26-11-03-986](26-11-03-986-a-machine-pool-snapshots-a-plan-by-committing-a-vm-it-provisioned-and-shut-down.md)
  §5 (the wait after a failed build), and
  [26-11-26-003](26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)
  (one more health condition, which the server also reads to hold repairs. When it
  is the only hold, the check refuses only a new box's first create).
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
  because the machine's disk is the box's tree. Only purging a box destroys its
  machine. A person purges it with `discobox admin box purge`, and the server
  purges an archived box once its retention ends.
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
`machine.ErrCapacity`: for a box, for a snapshot build, or during a start. The
condition's message is written by discobox. It says that the provider is at its
machine limit, that purging a box (`discobox admin box purge`) frees a machine,
that raising the provider's limit also makes room, and that existing boxes still
start. It also says that `discobox delete` and `discobox rm` only archive a box,
and an archived box keeps its machine until it is purged. The agent logs the
driver's error and keeps it out of the message. `discobox admin pool ls` and
`pool get` show the condition as they show the others.

Nothing in this decision applies to a pool whose driver reports a `MaxRunning`
cap for the sandbox's OS. Such a driver also returns `ErrCapacity` when too
many machines are running, and a create that starts its machine can't tell the
two refusals apart. Those pools behave as they do today.

The agent reads only `ErrCapacity`, never error text. Recognizing the
provider's refusal is the driver's job.

### 2. The condition clears when room appears, or after five minutes

The agent sets the condition back to `ok` when any of these happens:

- The agent destroys a machine that counts toward the limit and isn't about to
  make it again.
- The agent commits a snapshot build's machine. A commit frees the build's place
  under the limit, because committed machines don't count.
- The agent successfully creates a machine that replaces none.
- Five minutes pass since the last refusal.

Destroying a committed snapshot machine frees nothing, so it doesn't clear the
condition. Neither does a remake, which destroys a box's machine and creates
another for the same box.

When a purge clears the condition, the agent reports its status before it
answers the purge. A person who purges a box and creates one at once isn't
refused by an old report.

The five-minute rule covers room made by someone the pool can't see: another
pool, another org member, or a raised limit. If the provider is still full, the
next create is refused and sets `full` again. The agent keeps the condition in
memory. After an agent restart, the next refusal sets it again.

### 3. A new box fails at once, with the reason

While the pool is `full`, the check from 26-11-26-003 §4 refuses a new box's
first create, with the condition's message. The server doesn't wait, and it
doesn't try another pool: a box is placed only on its own pool.

When `machines` is the only condition holding the pool, the check lets every
other create through to the pool's agent. That covers:

- a repair, asked for or automatic;
- an unarchive and an upgrade;
- the server's retry of a create it already sent, which may have made the
  machine before it stalled or its answer was lost;
- a box waiting for a snapshot, which §5 answers.

The server often holds no runtime state for these boxes, so it can't tell
whether they have a machine. The agent can: it finds an existing machine by
name. A box that has its machine is therefore never refused for the limit. Any
other condition holding the pool refuses these creates, as today.

A box made before the server records what it has sent is not treated as new.
Its creates go through.

The agent itself refuses no create for being `full`, apart from the wait in §5.
It asks the provider whenever a box needs a new machine. A create or start that
the provider refuses for capacity returns a typed pool agent error. The server
reports it as the same "this pool takes no new sandboxes" failure, with the same
message, instead of the raw provider error. The agent reports its status before
it answers that request, so the server already sees `full` when it handles the
failure.

Starting, stopping, and archiving an existing box work as before.

### 4. Automatic repairs wait for room

While the pool's `machines` condition is `full`, the server records no
automatic repair for a box there that has no container. The action is refused
with the condition's message, and the box keeps its one automatic repair for
later.

An automatic repair refused while the pool is full also doesn't count as that
one repair, whether the provider refused it or the server's check did. The
action that asked for it gets the refusal and does not record a second repair.

§3 says when a repair a person asks for reaches the pool.

### 5. Snapshot builds wait for room

While the pool is `full`, the agent starts no snapshot build. A build refused
for capacity records no plan failure, so the plan isn't parked for an hour. The
next create that wants the snapshot after the condition clears asks for the
build again.

A create that waits for a snapshot (26-11-25-133) keeps waiting while its
plan's build has already made its machine. That build may hold the last place
under the limit, and frees it when it commits. When no build of the plan has a
machine, a create that needs a new machine is refused as full. It neither waits
for a build that won't start nor falls back to the base.

## Open, for implementation

- The problem type and HTTP status of the pool agent's error.
- How the server records that a refused automatic repair doesn't count.
- The exact wording of the condition's message.
- How the server records that it has already sent a box's create, so its check
  can tell a new box's first create from the others.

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
  purges a box, which may be never. The person creating the box is better
  served by the reason now.
- **Refuse every create the server holds no runtime state for.** That is the
  check as it is today. A repair archives the box first, which stops its
  machine. Refusing the create after that would leave a box that has its machine
  stopped until there is room.
- **Place the box on another pool.** A box's pool is chosen when it is created,
  and placement only checks that pool.
- **Report the pool not ready.** The server refuses every request into the boxes
  of a pool that isn't ready, and purging boxes is how room is made.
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
- While the pool stays full, a repair, or one new box every five minutes or so,
  may reach the provider and be refused. It fails with the same message.
- While the pool is full, a failed box gets no automatic repair, even if it has
  its machine. `discobox admin box repair` repairs it.
- A new box refused at create is `failed`. A box the server refused was never
  sent to the pool, so using it doesn't repair it. Once there is room,
  `discobox admin box repair` creates it.
- A snapshot build can still take the last free machine, so a box create right
  after it is refused. The condition clears when the build commits its machine,
  or destroys it after a failure.
- Until discobox's disco-vm pin includes vm#428, a pool whose credential can't
  read the limit behaves as it does today.
