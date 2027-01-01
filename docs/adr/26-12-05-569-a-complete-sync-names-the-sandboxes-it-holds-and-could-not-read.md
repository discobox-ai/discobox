# 26-12-05-569 — A complete sync names the sandboxes it holds and could not read

- **Status**: Accepted with #2095. §1's definition of `unread` is superseded
  in part by [26-12-23-199](26-12-23-199-a-complete-sync-names-unread-a-sandbox-that-published-during-its-read.md),
  and so are §3's rules for a sandbox named there for a reason that ADR adds.
- **Date**: 2026-12-05
- **Issue**: [#2089](https://github.com/discobox-ai/discobox/issues/2089)
- **Narrows**: [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §10. A sandbox that a complete report leaves out is still gone, unless the
  report names it as held but unread. Nothing else in §10 changes.

## Context

A box on an archil pool read `running` on the server for more than a day,
across a server restart. Meanwhile the pool answered every power-down for it
with "sandbox not found". The cause, from the code at `d67c8972`:

- **One unreadable machine fails the whole list.**
  `MachineSandboxRuntime.ListSandboxes` (`pool-agent/sandboxruntime/machine.go`)
  returns an error as soon as one machine's state can't be read. That is
  `status` with no answer from the driver and no state seen since the agent
  started, which is the case after an agent restart (ADR 26-10-09-106 §2: a
  driver that can't be asked is no stop). A machine record that can't be
  read fails it the same way. The list has to fail rather than leave the
  sandbox out, because whatever reads the list takes an absence to mean
  there's no machine.
- **A failed list publishes nothing.** `WatchSandboxStates` publishes no
  batch for that poll: no complete sync and no deltas. So while one archil
  machine hangs or answers `ErrUnavailable` (#1944, #2085), the pool's state
  channel says nothing about any of its sandboxes.
- **Only a complete sync can say a sandbox is gone.** The server marks a
  sandbox `stopped` and hands it to existence reconciliation when a complete
  sync leaves it out (`ApplySandboxStateReports`,
  `server/internal/store/sandbox_state_reports.go`). A box whose tree or
  machine went is never left out of a sync that never comes, so it reads
  `running` indefinitely. Its power-down meanwhile gets `ErrNotFound` from
  `GetSandbox`.

The pool can't fix this alone. If it left the unreadable sandbox out of the
complete sync, the server would read the omission as "gone" and mark a box
that may well be running as `stopped`. Naming every gone box in a delta
instead doesn't work either: after a restart the agent remembers no earlier
poll, and a box whose tree is gone leaves no id on disk. So a complete sync
needs a way to say "held, but its state wasn't read" for some of its
sandboxes.

## Decision

### 1. A complete sync carries the ids it holds but could not read

`ReportPoolSandboxStatesBody` gains an optional `unread` field: a list of
sandbox ids. Each one is a sandbox the agent holds whose state it couldn't
read for this batch. On a complete sync, `states` plus `unread` together are
every sandbox the agent holds. A sandbox in neither is gone, as before. On a
delta, `unread` changes nothing, because a delta already says nothing about
the sandboxes it doesn't mention. The agent sends it only on complete syncs.

### 2. The server leaves an unread sandbox's row as it is

`ApplySandboxStateReports` treats an id in `unread` as not omitted. It
doesn't write the sandbox's runtime state, `startedFrom` or report watermark,
and it hands nothing to the reconciler. An archived sandbox that is named
unread keeps its runtime state too. Every other sandbox works as before: a
reported one gets its state, and one that is neither reported nor unread is
recorded `stopped` and missing.

If an id is in both `states` and `unread`, the state wins. The agent never
sends that.

### 3. The machine runtime publishes every poll it can enumerate

`WatchSandboxStates` on the machine runtime builds each poll from the
sandboxes whose state it could read, and puts the rest in `unread`:

- A machine whose state the driver can't give, with no state seen since the
  agent started, or whose record can't be read, is unread. The poll still
  publishes, with deltas for every machine that changed and a complete sync
  when one is due. It logs which sandboxes it couldn't read.
- An unread sandbox is never reported `stopped` by a delta. The poll keeps
  the state it last published for that sandbox, so when the machine reads
  again, the sandbox gets a delta only if its state actually changed.
- A poll that can't list the pool at all (its stored sandbox ids or the
  driver's instances) still publishes nothing. There's nothing to enumerate,
  so nothing can be claimed complete.

`ListSandboxes` keeps its contract for its other callers, which are the
status poll, the resource report, cache clearing and the pool's list route:
a machine that can't be read is an error, never an absence.

### 4. Mixed versions

A server older than this change rejects the field, because the body forbids
unknown properties. A complete sync carrying `unread` therefore fails against
it, which is no worse than today, where that poll publishes nothing at all.
A newer server accepts a batch with no `unread`, read as an empty list. The
Docker runtime never sends one: it reads every container in a single list
from its daemon.

## Alternatives rejected

- **An `unknown` value in the state enum.** The triage offered this too.
  Rejected because `PoolSandboxState.state` is an observed runtime state, and
  the server writes that vocabulary onto the sandbox row
  (`model.SandboxRuntimeStates`). An `unknown` would need special handling in
  every reader of that value, or one of them would write `unknown` as a
  runtime state. "Not read" is a fact about one sync, not a state the sandbox
  is in, so it goes beside `states`.
- **Leave the unreadable sandbox out and let the server rely on deltas.** The
  server would mark it `stopped` and missing at the next complete sync, and
  existence reconciliation would rebuild a box that may be running. That
  trades a stale `running` for a destructive wrong `stopped`.
- **Make the agent remember gone sandboxes and send them as deltas.** After a
  restart the agent has no memory of earlier polls, and a tree that is gone
  leaves no id to report. That was exactly the case in the issue.
- **Skip only the complete sync and keep publishing deltas.** Deltas for the
  readable machines would go out, but a box that is gone is still never left
  out of a complete sync, and that omission is the only way it is ever marked
  gone. This fixes only part of the issue.
- **Bound the unread state with a deadline, then treat the sandbox as gone.**
  A machine that is unreadable for a long time is still held by the pool. Its
  power-down and teardown are already handled elsewhere (#2086, ADR
  26-11-24-783). Guessing "gone" from silence is the destructive case the
  previous alternative rejects.

## Consequences

- One unreadable machine no longer silences its pool. Every other sandbox's
  state flows, and a box that the pool no longer holds is marked `stopped` by
  the next complete sync.
- A sandbox that stays unread keeps its last recorded runtime state on the
  server for as long as it stays unread. That can be stale, which is the same
  promise as before the sandbox's machine became unreadable, but now it
  applies to that sandbox alone rather than to the whole pool.
- A poll still reads every machine in turn, and a read of a machine whose
  driver doesn't answer waits on that driver's own timeout. So each wedged
  machine delays every poll, and with it the complete sync, though it no
  longer stops either. Reading machines concurrently would remove that delay.
  It is left out of this decision because it is a change to how the poll
  reads, not to what the sync says.
