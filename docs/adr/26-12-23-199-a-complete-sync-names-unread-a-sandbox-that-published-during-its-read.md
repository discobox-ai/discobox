# 26-12-23-199 — A complete sync names unread a sandbox that published during its read or is being created

- **Status**: Accepted. Supersedes in part
  [26-12-05-569](26-12-05-569-a-complete-sync-names-the-sandboxes-it-holds-and-could-not-read.md):
  §1's definition of `unread`, and §3's rules for a sandbox named there for
  either of the two reasons added here. The rest of 26-12-05-569 stands.
- **Date**: 2026-12-23
  Accepted by merging #2867, 2027-01-01
- **Issue**: [#2816](https://github.com/discobox-ai/discobox/issues/2816)

## Context

A machine pool's poll reads the stored sandbox ids, lists the machines, and
then reads each machine's state. On Archil that can take minutes. A sandbox can
be created, started, or stopped meanwhile. The power operation publishes the
new state at once. The poll then builds its batch from what it read earlier.

The control plane orders batches by the sequence number the agent gives each
one. A complete sync numbered after the read is newer than what the sandbox
published during the read. A sandbox created during the read is left out of the
sync, so the server records it as gone. A sandbox started during the read can
be sent as `stopped`.

A create also publishes no state until it starts the machine or finishes. It
publishes only progress before then. A complete sync sent while the machine is
being built leaves the new sandbox out, even when the sync was numbered long
after the create began.

26-12-05-569 lets a complete sync name a sandbox in `unread`, and the server
leaves that sandbox's row as it is. It defines `unread` as a sandbox whose
state the agent could not read, and `states` plus `unread` as every sandbox the
agent holds. Neither a sandbox that published during the read nor one still
being created fits that definition. The first one's state may have been read,
and it may have been removed since. The second one may have no machine yet.

## Decision

### 1. `unread` also names sandboxes that published or are being created

On a complete sync, `unread` names each sandbox the batch states nothing about
and does not report gone:

- a sandbox the agent holds whose state it could not read, as before,
- a sandbox that published a state while the pool was being read, which is
  left out of `states` whether or not the poll read it, and
- a sandbox whose create the agent has accepted and not finished, when the
  poll read no state for it and it published none during the read.

A sandbox in neither `states` nor `unread` is gone, as before. A sandbox named
for the second reason may have been removed during the read. A sandbox named
for the third reason may end up with no machine, because its create fails. The
agent then names a sandbox it does not hold, and the next complete sync leaves
it out. The server's rule for `unread` (26-12-05-569 §2) does not change.

### 2. The number and both lists are taken in one step

The runtime numbers state batches. After a poll has read the pool, it takes the
batch's number, the list of sandboxes that published since the read began, and
the list of creates still running, under one mutex. A state published before
that step is on the first list. A state published after it has a higher number
than the batch, so the server keeps it whichever of the two arrives first. A
create that succeeds publishes a state before it leaves the second list. The
mutex is not held while the driver lists or while a batch is sent.

### 3. The next delta compares with what the sandbox published

A delta says nothing about a sandbox that published during the read. For the
delta after it, the poll compares what it reads with the latest state the sandbox published during
the read:

- For `running`, `stopped`, or `suspended`, it compares with that state.
- For `starting`, it compares with `starting`, and a delta reports the sandbox
  only once it reads `running`. It is not reported stopped, suspended, or gone.
  A starting machine can read any of those, and the poll cannot tell a read
  taken before the start from one taken after it.
- For `stopping`, it compares with what it has just read. If it did not read
  the sandbox, it keeps the state it last sent.

The poll keeps these states when its own batch fails to send. A sandbox the
poll could not read, and that published nothing, is handled as 26-12-05-569 §3
says. A delta treats a sandbox named only because its create is running as it
did before this decision.

## Alternatives rejected

- **Leave a create that is still running out of the sync.** The claim would
  then cover only sandboxes that have published a state. It was rejected
  because [#2816](https://github.com/discobox-ai/discobox/issues/2816) asks
  that a sandbox created while the sync is being built is not reported gone,
  and a create can spend the whole read building its machine.
- **Number the poll's batch when the read begins.** A state published during
  the read would then have a higher number than the batch. The server checks
  the number of a sandbox a complete sync leaves out too, so it would ignore
  what the batch says about that sandbox. `unread` would keep its old meaning,
  and no list of publishers would be needed to protect the row. It was rejected
  because it protects a sandbox only if the published state reached the server.
  A publish that fails to send leaves the server with the older number, and the
  sync then records a sandbox created during the read as gone. Naming the
  sandbox in `unread` protects its row whether or not the publish arrived.
- **Put the published state in `states`.** `unread` would keep its old meaning.
  It was rejected because the sync would assert a state for a sandbox that may
  have been removed during the read, where `unread` asserts nothing. It would
  have one advantage: a publish that failed to send would reach the server with
  that sync rather than the next one.
- **Read the stored ids again after the list.** It finds a sandbox created
  before the second read of the ids, but not one started after its state was
  read, or one created after the second read.
- **Hold the mutex for the whole read.** Every start and stop would wait for a
  read that can take minutes.

## Consequences

- A complete sync carries `unread` whenever a sandbox published during its
  read or a create is running, not only when a machine can't be read. A server
  older than 26-12-05-569 rejects such a sync (its §4), so it now rejects more
  of them.
- A sandbox that published a state and was removed during a read is recorded
  gone one complete sync later.
- A sandbox whose create hangs is not recorded gone while the create runs.
- A complete sync still records as gone a new sandbox whose create the agent
  has not accepted when it numbers the batch. The create may not have reached
  the agent, or may be waiting for its plan's snapshot.
- A start or a restart that boots the machine publishes `starting` and never
  `running`. When the poll's read already saw `running`, the report of
  `running` waits for one more whole poll. The server sends the sandbox's proxy
  record again only once it hears `running`.
- A stop that fails publishes `stopping` and nothing after it. When the poll
  read `running`, the next delta compares with `running` and says nothing, so
  the server keeps `stopping` until a later complete sync.
- A sandbox that boots during a read and powers off before the next poll stays
  `starting` until the next complete sync.
- A state whose publish failed to send reaches the server with a later complete
  sync.
- A poll can still read a sandbox as stopped while a start that was published
  before the read began is under way
  ([#2863](https://github.com/discobox-ai/discobox/issues/2863)). The Docker
  runtime still numbers its complete sync after it lists containers
  ([#2864](https://github.com/discobox-ai/discobox/issues/2864)).
