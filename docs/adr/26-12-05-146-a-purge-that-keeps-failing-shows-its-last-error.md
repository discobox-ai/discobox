# 26-12-05-146 — A purge that keeps failing shows its last error

- **Status**: Accepted with #2092 (amends [0022](0022-sandbox-deletion-is-archive-then-confirmed-purge.md)
  §3, where a failed purge is retried, not settled, and so records nothing
  on the sandbox; keeps [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §§3–4, where `errorMessage` is a settled failure, as they stand)
- **Date**: 2026-12-05
- **Issue**: [#2087](https://github.com/discobox-ai/discobox/issues/2087)
- **Relates to**: [26-11-03-724](26-11-03-724-a-discobox-archives-the-discoboxes-it-created.md)
  §2 (a delete still converging is taken back by nothing but its own
  completion); [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md)
  (a running box's reconcile failure as a warning);
  [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
  (a pool whose host is broken reports it and is repaired)

## Context

On station76 a box's purge failed for more than three days, over 10,000
attempts. Its pool's state root had gone read-only, and every attempt
failed on the pool agent's rewrite of the pool's proxy secrets file:

```
pool-agent request failed: open /var/lib/discobox/proxy/projects/…/.secrets.json.….tmp: read-only file system
```

The box read `deleting` the whole time. `discobox admin box ls` showed no
error, and only `discobox admin jobs` said why (#2087).

What is true at `d67c8972a`:

- **A purge is never settled.** `SandboxReconciler.delete`
  (`server/internal/resources/sandboxes/reconciler.go:383-394`) returns the
  provider's error without recording it. The row stays dirty and is retried
  with the engine's backoff until the pool confirms the data is gone (ADR
  0022 §3). The code comment says so: "it records nothing, so the sandbox
  reads `deleting`, not `error`, while it waits; the purge's 409 and the
  engine's log carry why."
- **Only the first attempt has a caller.** `PurgeSandbox` drives one attempt
  inline and answers its error with a 409. A purge whose request has
  returned, or one a retention started, has no caller after that. Its
  error is in the dirty row's `last_error`, which `admin jobs` lists, and
  nowhere on the sandbox.
- **`errorMessage` means settled.** `Reconcile` (`reconciler.go:75-78`)
  treats an error as recorded, and stops retrying, when `ErrorMessage` is
  set and the generation has converged. `ScanDirty` re-marks only
  unconverged generations, and every sandbox whose desired state is
  `deleted`. `displayState` reads `error` from `ErrorMessage` (ADR 0017 §7).
- **A delete is terminal intent.** `recordSandboxIntent`
  (`intents.go:113-121`) refuses every other intent over `deleted`, so a
  sandbox meant to be deleted stays that way until its row is gone.
- **The display paths.** The API serves `runtime.errorMessage`
  (`server/internal/services/helpers.go:333`). The CLI's `ERROR` column, in
  `ls` and `get`, reads it through `sandboxMessage`
  (`cli/internal/cli/output.go:275`). The console's rows read it the same
  way, but show a row's message only for a box in error, repairing or running
  (`cli/internal/tui/list.go:1312`), and draws a deleting box as stopped.

The pool's side of this case is #1876's. That fix is on `main` and reports
an unwritable state root as `conditions.host: failed` and repairs the pool,
but this pool's agent predates it. Separately, the agent's
`RemoveSandboxPolicy` (`pool-agent/proxyagent/secrets.go:236`) rewrites the
secrets file even when the sandbox has no entry left in it, which an archive
had already made true here. Skipping that write would not have let this
delete finish, since removing the box's tree from the same disk would fail
next. A purge on a host that cannot write must keep failing until the host is
repaired.

The question the triage left: how a purge that keeps failing shows its last
error on the sandbox.

## Decision

### 1. The sandbox keeps the last purge attempt's error, apart from `errorMessage`

A sandbox gains two columns, `delete_error` (text, nullable) and
`delete_error_at` (time, nullable). When `SandboxReconciler.delete` fails to
remove the sandbox, it writes the error's message and the time of the
attempt to them, and still returns the error unrecorded, exactly as today.
The purge is still retried with backoff, and is never settled.

The write is a targeted column update (`store.RecordSandboxDeleteError`),
like the observation writes: it is outside the generation contract, guarded
only by `desired_state = 'deleted'`, and never written by a whole-row save
(it is in `sandboxOmittedColumns`). A reconcile holding a copy of the row
can then neither lose it nor write an older one back. A write that fails is
logged, and the purge goes on.

Every failed attempt writes it, at the engine's backoff, so `delete_error_at`
says the purge is still being tried. Nothing clears it. A delete is terminal intent, so the row is gone once a
purge succeeds, and the columns with it. An attempt cut short by its own
context (the server shutting down, the purge request's caller leaving) is
not written: its error says nothing about the pool.

`errorMessage`, `displayState`, `Reconcile` and `ScanDirty` are unchanged.
The box still reads `deleting`.

### 2. Where it is shown

- **The API**: `runtime.deleteError` and `runtime.deleteErrorAt` on a
  sandbox's read and listing, present while the sandbox is being deleted
  and an attempt has failed.
- **The CLI**: the `ERROR` column of `ls` and `get` shows `deleteError`
  when there is no `errorMessage`. A settled failure keeps precedence, as
  ADR 26-11-07-519 gives it. It is escaped for the terminal like any text a
  box can shape: the pool's error names a file in the box's own tree.

### 3. The pool agent skips a secrets rewrite that changes nothing

`RemoveSandboxPolicy` writes the secrets file only when the file holds
something for the sandbox. Removing a policy an archive already removed is
then no write at all. It doesn't make a purge on a read-only host succeed
(see Context). It removes one write that was never needed, so the error a
purge shows is the one about the data it still has to remove.

## Alternatives rejected

- **`errorMessage` on an unconverged generation.** It needs no new field,
  but it changes what `errorMessage` means everywhere:
  - `Reconcile` and `displayState` read it as a settled failure. Each would
    have to read "set, but not converged" as "retrying", and every client
    reading `errorMessage` (the console's warning, ADR 26-11-07-519; the
    automatic repair's trigger, ADR 26-10-12-711) would need the same
    exception.
  - Whole-row saves write it, so a reconcile's copy could put an old value
    back.

  A field of its own says one thing and is read by one rule.
- **A general "last retry error" for every unrecorded sandbox failure.**
  It would cover a create retried while its pool is away, as well as a
  purge. But a create's unrecorded errors include waits that end on their
  own within a normal start, and showing them would make healthy starting
  boxes look broken. A delete has no such wait: an error is the pool
  refusing to remove data. Widen it when an unrecorded failure other than a
  purge is found to hide for long (see Deferred).
- **Settling the purge as failed after some number of attempts.** A
  settled purge is never retried, and a retention's purge has no caller to
  retry it (ADR 0022 §3, ADR 26-11-03-724 §2). That is the bug #928 fixed.
- **Reading the error from the reconcile engine's dirty row** (what `admin
  jobs` shows) when serving the sandbox. The engine's rows belong to the
  engine, keyed by resource type, and are not part of a resource's state
  (ADR 0017 §2). Serving them would join engine internals into every
  sandbox read.

## Deferred

- **The event stream.** `deleteError` is not added to `SandboxEventData`
  (ADR 26-10-29-316 §1). The CLI's tables read it from the sandbox's read. Add it to the events if a client is found that follows a
  delete by events alone.
- **The console.** Its list draws a deleting box as stopped and shows no
  message for it, so it does not show `deleteError`. Draw it there if a
  purge that keeps failing is found to go unnoticed in the console.
- **Other unrecorded failures.** A teardown the pool did not answer, and a
  create retried while its pool is away, still record nothing. Revisit
  under the general field rejected above if one is found that hides its
  cause for long.

## Consequences

- A purge that keeps failing says why in `ls`, `get` and the API, with when
  it last tried. Nobody has to read `admin jobs`.
- The box still reads `deleting`, so nothing that keys on `displayState` or
  `errorMessage` changes.
- Two nullable columns, added by `AutoMigrate`, with no backfill. A purge
  already failing on upgrade shows its error from its next attempt.
