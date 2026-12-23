# 26-12-23-199 — A complete sync names unread a sandbox that published during its read

- **Status**: Proposed. Supersedes in part
  [26-12-05-569](26-12-05-569-a-complete-sync-names-the-sandboxes-it-holds-and-could-not-read.md):
  §1's definition of `unread`, and §3's rules for a sandbox named there
  because it published a state. The rest of 26-12-05-569 stands.
- **Date**: 2026-12-23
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

26-12-05-569 lets a complete sync name a sandbox in `unread`, and the server
leaves that sandbox's row as it is. It defines `unread` as a sandbox whose
state the agent could not read, and `states` plus `unread` as every sandbox the
agent holds. A sandbox that published during the read does not fit that
definition. Its state may have been read, and it may have been removed since.

## Decision

### 1. `unread` also names a sandbox that published a state during the read

On a complete sync, `unread` names each sandbox the batch states nothing about
and does not report gone:

- a sandbox the agent holds whose state it could not read, as before, and
- a sandbox that published a state while the pool was being read. It is left
  out of `states`, whether or not the poll read it.

A sandbox in neither `states` nor `unread` is gone, as before. A sandbox named
for the second reason may have been removed during the read. It is then named
although the agent no longer holds it, and the next complete sync leaves it
out. The server's rule for `unread` (26-12-05-569 §2) does not change.

### 2. The number and the list of publishers are taken in one step

The runtime numbers state batches. After a poll has read the pool, it takes the
batch's number and the list of sandboxes that published since the read began,
under one mutex. A state published before that step is on the list. A state
published after it has a higher number than the batch, so the server keeps it
whichever of the two arrives first. The mutex is not held while the driver
lists or while a batch is sent.

### 3. The next delta compares with what the sandbox published

A delta says nothing about a sandbox on the list. For the delta after it, the
poll compares what it reads with the latest state the sandbox published during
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
says.

## Alternatives rejected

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
  read, not only when a machine can't be read. A server older than
  26-12-05-569 rejects such a sync (its §4), so it now rejects more of them.
- A sandbox removed during a read is recorded gone one complete sync later.
- A sandbox that boots during a read and powers off before the next poll stays
  `starting` until the next complete sync.
- A state whose publish failed to send reaches the server with a later complete
  sync.
- A poll can still read a sandbox as stopped while a start that was published
  before the read began is under way
  ([#2863](https://github.com/discobox-ai/discobox/issues/2863)). The Docker
  runtime still numbers its complete sync after it lists containers
  ([#2864](https://github.com/discobox-ai/discobox/issues/2864)).
