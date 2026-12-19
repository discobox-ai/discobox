# 26-12-12-243 — A power operation that fails or stalls leaves a diagnostic snapshot, kept beside its box

- **Status**: Proposed (amends [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1, as [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md)
  left it: the event data gains `lastDiagnostic`, a reference with no
  diagnostic content. To be accepted with or after 26-12-12-853, Proposed
  in [#2447](https://github.com/discobox-ai/discobox/pull/2447) for #2444,
  and 26-12-12-825, Proposed in
  [#2451](https://github.com/discobox-ai/discobox/pull/2451) for #2446, as
  of their `138c196` and `bc29aeb`. Takes up 853's Deferred "A diagnostic
  snapshot on a stall")
- **Date**: 2026-12-12
- **Issue**: [#2445](https://github.com/discobox-ai/discobox/issues/2445)
- **Relates to**: 26-12-12-853 ([#2447](https://github.com/discobox-ai/discobox/pull/2447)),
  whose outcomes, steps and records this uses;
  26-12-12-825 ([#2451](https://github.com/discobox-ai/discobox/pull/2451)),
  under which a power operation outlives the server's wait;
  [26-11-07-519](26-11-07-519-a-running-box-keeps-its-reconcile-failure-as-a-warning.md)
  (a running box keeps its failure as a warning);
  [26-12-02-200](26-12-02-200-a-pool-restart-that-stops-boxes-is-recorded-and-each-box-says-why-it-stopped.md)
  and [26-12-01-242](26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md)
  (the same shape of per-box record);
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)
  (abandoned driver calls);
  [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  (a call the pool does not answer in time). #2283 (the guest supervisor's
  state when init is lost) overlaps with §3's guest section.

## Context

The investigations of #2441, #2443, #2276 and #2319 each rebuilt a timeline
by hand from `discobox admin pool logs --tail 60000`. On a busy pool that
journal rotates within a day or two. #2441 left no server log line at all,
only the error string on the row. #2445 asks the pool to record what it saw
at the moment an operation failed or stalled, and attach it to the box.

What is true at `8cde15bf1`:

- **Few power failures reach the box's row.** The sandbox reconciler's
  create, repair and archive write one, through `RecordFailure`
  (`server/internal/model/lifecycle.go:121`; `reconciler.go:313`, `:345`;
  `archive.go:102`). Two more paths write `ErrorMessage` without a failed
  state: `ErrPoolAgentUnsupported` and `recordTeardownError`. The rest go
  elsewhere:
  - an explicit start, stop, restart or suspend returns its error to the
    caller and writes nothing (`StartSandbox` and its siblings,
    `service.go:1036-1059`);
  - ensure-running on use returns it to the caller (`use.go:43-54`);
  - a scheduled wake the pool refused is a `slog.Warn` only
    (`power_reconcile.go:290`);
  - a failed power-down is the reconcile's `last_error` in
    `reconcile_dirty`;
  - the pool agent's own start-on-use answers the proxied request with a
    plain-text error and tells the server nothing
    (`pool-agent/server/autostart.go:86`).

  Each of these runs in the pool agent's sandbox runtime. The pool agent is
  the one component every power operation passes through.
- **The pool agent knows most of what an investigation needs, and keeps it
  nowhere it can be read.**
  - The power lock is a semaphore per sandbox plus a lock file,
    `<sandbox>.power` (`pool-agent/sandboxruntime/powerlock.go:100`). Its
    holder and when it began live only in `watchPowerHold`'s closure
    (`:130`), which logs every 5 minutes.
  - Abandoned driver calls are in `r.abandoned` (`machine.go:150`), with a
    mark in the lock tree (`machinedriver.go:64`).
  - The machine record (`machine.go:247`) holds `GuestRepairNeeded`,
    `Started`, `StartedReason` and `Frozen`. The placement is
    `placedRecord` (`agentlayer.go:251`).
  - A power operation has no ID.
  - The pool has no per-box debug route.
  - During a handover two agent processes serve at once and share the lock
    files (`pool-agent/DESIGN.md`, "Handing Over"). What one keeps in
    memory, the other does not see, and a restart loses it.
- **The pool's answer has no room for it.** The pool agent answers with a
  problem whose schema is closed (`ErrorModel`, `additionalProperties:
  false`, `pool-agent/api/openapi/pool.yaml:436`). The server decodes every
  `application/problem+json` body with the generated decoder
  (`agent_client.go:960`), which refuses a field it does not know. A body
  field added there breaks every problem's decoding on a server older than
  the agent, after a rollback as much as during a rollout. The server keeps
  a problem's `detail` as the error's message (`poolClientErrorMessage`,
  `agent_client.go:1498`), except for a 503 it reads as not answered. A
  state report carries no error at all (`PoolSandboxState`,
  `api/openapi/server.yaml`), by design.
- **The provider's own view is lost on the way up.** disco-vm's
  `machine.Driver.State` returns only a state enum, which the pool agent
  reads as stopped, running, paused or unknown. Archil's `sandbox_id`,
  `status` and `exit_reason` reach the pool agent only as text inside error
  strings (discobox-ai/vm `pkg/machine/archil`). The Docker runtime already
  reads a 20-line container log tail on exit (`runtime.go:3287`).
- **Guest text already leaks into error strings.** A guest is read only
  through bounded tails (`tailBuffer`, `tree.go:406`; 4 KiB for the agent
  stop, `machine.go:1872`; `pool-agent/REVIEW.md`, "What the pool reads
  from a guest is bounded"). The agent stop's error embeds that stderr
  (`machine.go:1885`), and archil's errors carry provider text. So an
  operation's error text can hold the box's own output.
- **The event stream cannot hold it.** An event is the box's whole listing
  state (316 §1, 186 §1). Every consumer replays the latest event of every
  box, and the console builds its rows from them. Every event but a box's
  latest is pruned after 24 hours (316 §4). Box principals in the project
  read the stream (26-11-01-560).
- **The server stores per-box documents in their own table, sealed.**
  `sandbox_inventories.document` holds documents up to 4 MiB
  (`maxSandboxInventoryBytes`, `pools/agent_service.go:330`). It is sealed
  under the project's key (`sealedColumns`,
  `server/internal/store/encryption.go:47`). Its write checks that the pool
  still hosts the box with a plain count, which takes no lock
  (`server/internal/store/sandbox_inventories.go:31`). `harness_captures`
  goes with its box by a foreign key with `ON DELETE CASCADE`
  (`server/internal/model/harness_capture.go:21`). `UpdateSandbox` writes
  every column but `sandboxOmittedColumns`
  (`server/internal/store/sandboxes.go:571`).
- **A lead box reads its children's logs.** The sandbox role admits a box to
  the exec, service and provision logs of a box it leads (`childDiscobox`,
  `server/internal/auth/authorizers.go:184-233`). It reads the box's
  `ParentSandboxID`, which an adoption changes, never its immutable creator
  (`server/internal/auth/DESIGN.md`).

The triage named four questions: where the snapshot lives, how it gets from
the pool to the server, its bounds and who reads it, and what "stalls" means.
The last is #2444's. Its ADR, 26-12-12-853, is proposed in #2447, and at
`138c196` it decides the rule and the stalled outcome. It leaves which
signal each step watches to #2476, and how the power lock is let go on a
stall to #2477 (853 Scope). It decides:
- a power operation is a create, start, restart or ensure-running, or a
  stop, including the stop inside an archive, a removal or a restart. It
  ends succeeded, failed or stalled, and the pool agent classifies its
  error where the error is made. Among the stalled outcomes is an
  operation its request's end actually cut: a stop or removal abandoned
  under 430 §1, and until 825 is implemented, any other operation but a
  create (853 §1);
- a stalled outcome is answered with 503 and the error type
  `operation-stalled`, on the power routes and on the create (853 §1),
  which the server maps to `ErrPoolOperationStalled` (853 §3);
- each step has a silence window or a fixed window, and a step with a
  silence window has a ceiling. Until #2476, every step keeps its bound
  today as its fixed window, and the only silence windows are PR #2420's,
  the apply and the imported tree's copy (853 §2);
- until #2477, a stalled step returns as a failed one does today and lets
  go of the power lock when it returns, and ADR 26-12-02-430 applies
  unchanged, a later holder waiting for an abandoned call while it holds
  the lock (853 §2);
- suspend, and the freeze inside a power-down, keep `machineFreezeTimeout`,
  and are not under 853 (853 §2);
- the reconciler records a stall in three new columns, `stall_generation`,
  `stalled_since` and `stall_error`, which `RuntimeMessage` serves. A
  stalled create or teardown records the stall and is retried; a stalled
  delete records the stall's message as its `DeleteError`. One that still
  stalls 2 hours after `stalled_since` is settled `failed`, with the last
  stall's message in `ErrorMessage` (853 §4);
- the pool agent reports a power operation in flight or stalled in a new
  list on the state report batch, `powerOperations`, one record per
  sandbox, with its kind, step, outcome (`running` or `stalled`) and a
  message set only for a stall. The record is stored in `power_operation`,
  kept on the pool host across a restart, and carried on every complete
  sync. Its `message` has a `maxLength`, to which the agent truncates it.
  The event gains `powerOperation`, with its kind, outcome and message
  (853 §5);
- the server's bounds on its calls stay. A teardown cut at its 5-minute
  budget is not answered on the server, as today, and records no stall
  there (853 §6).

26-12-12-825, proposed in #2451, at `bc29aeb` makes the pool agent own a
start, restart, ensure-running or create it accepted, past the server's
wait (825 §1). A call whose wait ends after acceptance is answered 503
`operation-running`, and one that gives up while queued on the power lock
`call-budget-spent`, which the server reads as not answered and keeps no
text of (`agent_client.go:1426`, `provider.go:1436-1460`). A retry joins
the operation in flight, keyed by the sandbox, or reads its kept definite
outcome. A request that finds a kept outcome, before the lock or once it
holds it, is not a new power operation (825 §§2-3).

853 defers this snapshot to #2445 and names `powerOperations` as what it
attaches to.

## Decision

### 1. The pool agent takes a snapshot when it decides an operation failed or stalled

A power operation is one of 853's: a create, start, restart or
ensure-running, or a stop, including the stop inside an archive, a removal
or a restart. A suspend and a power-down are power operations here too.
853 §1 does not classify a suspend or a power-down's freeze, so for those
this ADR decides: an expired `machineFreezeTimeout`, or a freeze's or
suspend's driver error, is a failure, and nothing else is. Their refusals
change nothing and take no snapshot (below). A power-down whose freeze
fails goes on to a stop (`machinepower.go:156-160`). That stop is one of
853's, and 853 §1 classifies its outcome as any stop's: a stop whose
driver call failed is stalled.

**An abandoned call is a stall.** 853 §1 counts as stalled a stop or
removal whose driver call is abandoned at its caller's budget (430 §1).
That is any stop, explicit or inside an archive, a restart or a power-down
(`PowerDownSandbox` reaches `stopMachine`, `machinepower.go:875-903`), and
any removal (`destroyMachine`, `machine.go:2359`). Its snapshot is taken as
any stall's.

**Whenever a box machine's driver call is abandoned, the operation's
snapshot ID is kept beside the call's mark**, whatever the operation and
whichever timeout ended the wait. That includes the cleanup stop of a
failed start, under its own timeout (`machinepower.go:580-581`), and the
stops a create makes: a failed create's (`machine.go:922`),
`rebuildInPlace`'s, and the moved-bundles restart of `resumeCreate`. The
operation that abandons the call has failed or stalled, so it has a
snapshot, and the stalls behind the call name it (below). A teardown cut this way
records no stall on the server (853 §6), but the pool reports it in
`powerOperations` and takes its snapshot.

If 853 or 825 changes before acceptance, this ADR is revised to match.

**An operation has an ID.** The pool agent gives each power operation an
operation ID when it accepts it, at 825 §1's point of acceptance: once it
holds the power lock, and for an admitted start once its start epoch is
authorized under that lock. A start whose epoch is refused
(`ErrStartNotAuthorized`) was never accepted. Neither is a request that
finds a kept outcome under its admission (825 §2): it answers that outcome,
naming that operation's snapshot if it has one. Nor is a create that ends
with `ErrSnapshotPending`, wherever it waits on its plan's snapshot: in
`CreateSandbox`'s early wait (`machine.go:668-704`), in `buildMachine` for
a machine remade in place (`machine.go:863-869`), or in the Docker
runtime's `deliveredImage` (`runtime.go:840`). 825 §1 says an operation
that ends with it was never accepted. This is decided by the outcome, not
by where the ID is given: a create that ends "pending" drops the ID it was
given, takes no snapshot, and its answer carries no suffix. None of these
keeps an ID or takes a snapshot. The ID is for diagnosis alone: 825 rejects an operation ID as the
key of a join, and this ADR keys no join on it.

**The lock file names its holder.** Every holder of a box's power lock, a
power operation or not, writes what it is into the lock file,
`<sandbox>.power`, when it takes the lock: the `op` that `lockPower` and
`tryLockPower` are given (a start, a cache clear, a harness change, a tree
import, a freeze's settle), when it began, and a power operation's ID once
it is accepted. It clears the record when it lets the lock go. Either agent
of a handover can read who holds it now, and never reads a holder that has
gone.

**The outcome model is 853's.** The pool agent takes a snapshot when an
operation ends failed or stalled, as 853 §1 classifies them, or a suspend or
power-down fails as above. It takes none for success.

**The answer comes first, and the capture before the lock is let go.**
Once the outcome is decided, the holder:
1. gives the snapshot its ID, takes the entry's writing mark (below), and
   writes to the outbox (§4) a first version holding the sections that need
   no call out: `operation`, `steps` and `pool`;
2. records the outcome and answers the caller, both naming that ID (§2);
3. hands its power lock to the capture and returns, so its caller has the
   answer; the capture takes the `provider` and `guest` sections, still
   holding the lock;
4. at the capture's 30-second deadline at the latest, replaces the outbox
   entry with the snapshot as far as it got, each section still running
   marked as not answered, lets go of the writing mark, and lets go of the
   lock.

**Each outbox entry has its own writing mark**, a `handover.Mark` on
`<id>.writing` beside the entry, taken before step 1's write and released
at step 4, or when the agent process exits. The outbox sends no entry whose
writing mark is held, and checks nothing else. So the server, which keeps
the first post of an ID, never gets the first version while the whole one
is still coming. A section that hangs past the deadline holds back neither
this entry nor a later one: step 4 does not wait for it. The box's capture
mark (§3) is apart from this, and only decides whether a new capture skips
its `provider` and `guest` sections.

**A boot that fails after its caller has gone.** Until 825 is implemented,
a start whose request ends during `finishBoot` returns the context's error
and lets go of the power lock (`machinepower.go:671-680`, Docker
`power.go:599`), while the boot runs on detached (`power.go:873-906`).
853 §1 says such a request cut nothing. The boot's own end decides the
start's outcome: `errAgentNeverUp` or a refused config is a failure, as
853 §1 has it. The goroutine that runs the boot to its end takes the
snapshot under the start's operation ID, with steps 1 and 4 as above and
no lock, since none is held. Its `pool` section says the lock was not held,
and the snapshot cannot claim that nothing else drove the box meanwhile.

853 §2 has a stalled step let go of the lock when it returns, until #2477
decides otherwise. This ADR keeps the lock up to 30 seconds past that
return, for the capture alone. If #2477 decides that a stalled step lets
go of the lock sooner, a stall's capture follows that rule and runs without
the lock; its `pool` section, written in step 1, still shows the lock as it
was.

The caller's answer waits for no capture, so an explicit start's attach
wait still gets the failure and its ID in time. Nothing else can drive the
box during a capture that holds the lock. That is the moment #2319
needed: the lock still held, and an abandoned call still in flight.

**The capture is counted in the runtime's background set**
(`r.background.Begin()`), from step 1 until step 4 has written it to the
outbox, as 825 §6 counts an operation until its outcome. A draining agent
waits for it in `AwaitBackground`, so a handover does not cut it. The wait
is at most the capture's 30 seconds. Any exit without a drain cuts the
capture: a crash, a SIGTERM (`Serve` shuts down without `AwaitBackground`),
a container stop or replacement, a systemd stop, a reboot, or a drain that
reaches `handover.DrainBound`. The outbox then still holds step 1's first
version, so the named ID has a snapshot, without its `provider` and `guest`
sections, and each of those says it was cut. The process's exit releases
the entry's writing mark, so the outbox then sends that version.

**Only the pool agent takes snapshots.** It is the only component that sees
the guest, the driver, the lock and the machine record. The server takes
none, even when the pool does not answer. That case is recorded already:
`ErrPoolNotReachable`, the pool's own status, and the not-answered handling
853 keeps. A pool agent that is alive takes its own snapshot of the same
operation when it decides the outcome, and sends it (§4).

**Some outcomes take no snapshot, and name an earlier one instead.**

- **The refusals that answer what the box is**, which 853 §1 counts as
  failed: `ErrNoContainer`, `ErrArchived`, an image that is not available,
  a harness fence, and a recorded `GuestRepairNeeded`. Start-on-use meets
  them on every proxied request. The refusal of a box with
  `GuestRepairNeeded` names the snapshot of the failure that set it, whose
  ID the machine record keeps beside the flag.
- **A power-down or suspend refusal**: `ErrPowerDownRefused`, a box that
  did not confirm its power-down, and `ErrNotRunning`, a suspend of a box
  not running. Nothing changed. The server treats a refused power-down as
  nothing to do (`power_reconcile.go:137`), and answers a suspend's
  `ErrNotRunning` to its caller as a 409 (`service.go:1318`). A box that keeps declining idle power-downs
  would otherwise take a snapshot every 10 minutes, open a streak, and push
  a later real failure out of the newest 5.
- **A stall behind an abandoned call.** Under 430 §2 a later holder waits,
  holding the lock, for an abandoned stop or removal of its machine to
  return. Until 825 is implemented, a request that ends while it waits is
  cut, and 853 §1 counts that as stalled. While the call hangs, every
  start-on-use, wake retry and ensure-running can be such a stall, and a
  capture of each would add 30 seconds to the lock for nothing new. It
  names the snapshot of the operation that abandoned the call, whose ID is
  kept beside the abandoned call's mark.
- **A request that gives up while queued on the power lock.** It was never
  accepted (825 §1) and has no operation ID. It is answered
  `call-budget-spent`, which the server reads as not answered and keeps no
  text of, so no message of it reaches a person. The pool agent logs it
  once at WARN, naming what holds the lock, read from the lock file: the
  holder's kind, how long it has held it, and for a power operation its ID.
  A holder that is not a power operation, such as a cache clear, is named
  by its kind alone. The person finds the holder's snapshot through the
  box's `lastDiagnostic` once the holder's outcome has one.
- **A repeat.** A capture's key is the operation kind, the outcome, the
  step, and the error's problem type. The pool agent keeps, per box, the
  last capture of each key: its ID and when it was taken. An outcome whose
  key was captured within the last 10 minutes takes no snapshot, and names
  that capture. Each key has its own window, so a stall is never hidden
  behind a failure, and two keys that alternate, an ensure-running and a
  wake's start, say, are each captured once.

**The first snapshot of a streak is marked.** The pool agent keeps, per box,
whether a streak is open: a capture opens one, and only an operation that
brought the box up closes it, a create, start, restart or ensure-running
that found the box not running and left it running. An ensure-running or a
start that finds the box running already did nothing (`startUnlessRunning`,
`machinepower.go:350-363`), and a stop says nothing about whether the box
comes up, so neither closes it. A snapshot taken with no streak open is
marked `first`.

**This state is durable, in the box's own tree, written under its power
lock.** The per-key captures and the open streak are kept in one file,
`diagnostics.json`, in the box's tree under the pool's durable data
(`PoolData`), which outlives the pool agent's process, a pool container's
restart and a reboot. The lock tree, `/run/discobox/locks`, lives only as
long as the boot, so it is not used for them. The file is written while the
power lock is held, and goes with the box's tree when the box is deleted.
The capture in flight is tracked apart from it (§3).

**The outbox entry is written before `diagnostics.json`.** Each write is
whole: a temporary file, then a rename. A crash between the two leaves a
snapshot whose capture `diagnostics.json` does not show. At start, before
it accepts a power operation, the pool agent replays into `diagnostics.json`
every outbox entry of the box newer than the last capture it records. So the
streak and the per-key captures never name a snapshot that was never
written, and a snapshot is never marked `first` twice in one streak.

### 2. Snapshots live in their own table, and only a reference is on the box and its events

A server table, `sandbox_diagnostics`, holds the snapshots. Each row has:
- `id`, a ULID the pool assigns;
- `project_id`, `sandbox_id` and `pool_id`, from the box's assignment, not
  from the posted body. `sandbox_id` is a foreign key to `sandboxes` with
  `ON DELETE CASCADE`, as `harness_captures`' is;
- `operation_id`, `operation`, `outcome` and `step`, for listing without
  reading the document;
- `at` and `received_at`. `at` is when the pool took it, clamped on receipt
  to no later than `received_at`. The pool's own time stays in the
  document. A pool whose clock runs ahead cannot make its snapshots sort
  after ones it takes later;
- `first`, from §1;
- `document`: the snapshot, at most 64 KiB serialized (§3).

**The document is sealed at rest**, under the project's key, as the
inventory's document is (`sealedColumns`), keyed by `project_id` and the
snapshot's `id`, where the inventory's is keyed by `project_id` and
`sandbox_id`. It holds the guest's journal unredacted.

**A box's hard delete takes its snapshots.** The foreign key's cascade does
it in the database, in the delete's own statement. No server code has to
know the table, including an older server replica during a rolling restart.
An insert that races the delete fails on the foreign key and is refused
(§4). It cannot leave a row behind. A plain count, as the inventory's write
uses, can.

**The insert is the only writer.** In one transaction it:
1. locks the box's row `FOR UPDATE` and checks that the pool still hosts
   the box; a box moved or deleted since is refused (§4). Taking the row
   lock first keeps the insert from deadlocking on PostgreSQL. Without it,
   the insert's foreign-key check takes `FOR KEY SHARE` on the box's row,
   which does not wait for an `UpdateSandbox`'s `NO KEY UPDATE`. Then step
   3's `UPDATE` waits for that `UpdateSandbox`, while the `UpdateSandbox`'s
   event batch asks for `FOR UPDATE` and waits for the insert's key share,
   which is a cycle. Locked first, the insert waits for an `UpdateSandbox`
   to commit, or the other way round, and the hosting check cannot race a
   delete;
2. inserts the row;
3. sets the box's `last_diagnostic`, only when the new row's `(at, id)` is
   later than the current one's, so a retry that arrives late does not turn
   the reference back;
4. prunes the box's rows beyond what retention keeps, ordered by the same
   `(at, id)`.

The event the change emits is written in the same transaction, by the
store's batch, as every sandbox event is. `last_diagnostic` joins
`sandboxOmittedColumns`, so `UpdateSandbox` never writes it.

**Retention is by count, not age.** A box keeps its newest 5 snapshots, and
also the newest row with `first` set, if that is older. A streak of failures
cannot push out the snapshot of its cause. Snapshots stay through an archive
and go with the box's hard delete (ADR 0010). At most 6 rows, 384 KiB, per
box, and only boxes that failed or stalled have any.

**The box carries a reference.** The sandbox resource gains
`runtime.lastDiagnostic: {id, at, operation, outcome}`. The event data gains
the same `lastDiagnostic` (amending 316 §1). A new snapshot that moves it
emits `sandbox.updated`. That event is what `discobox events` shows. It
carries no diagnostic content: no step timeline, no guest output, no error
text. So the stream's visibility (186 §3) needs no change.

It is history, as the pool's `lastRestart` is (200 §2). A later success does
not clear it. A later snapshot replaces it.

**853's `powerOperations` record names it in its message**, below. This ADR
adds no field to the record. `ReportPoolSandboxStatesBody` admits no unknown
field, and 853 §5 stages every new value of the record a release ahead, so a
field the server does not know would have a pool's whole batch refused, its
complete syncs with it. `lastDiagnostic` is the box's own reference, kept
after the record moves on.

**The pool agent names it in the message.** The pool agent ends the message
of every outcome it decides with `(diagnostic <id>)`: the problem `detail`
of a failure or an `operation-stalled` answer, on the power routes and on a
create over the `discobox-create` stream, and a stalled `powerOperations`
record's message. The ID is the new snapshot's, or for an outcome that took
none, the earlier snapshot §1 says it names. An outcome with nothing to name
has no suffix. Where 853 §5 truncates the record's message to its
`maxLength`, the agent cuts the text before the suffix, so the suffix is
always kept.
The server already keeps the pool's message where 853 records an outcome.
It wraps it in text of its own, `pool-agent request failed: …`
(`agent_client.go:1479`) or `… try again shortly (…)` (`service.go:1327`),
so the name appears inside the recorded message, not at its end. Nothing
parses it. It reaches:
- `ErrorMessage`, where the reconciler records a failed create or teardown,
  and where 853 §4's 2-hour settle writes the last stall's message;
- `stall_error` (853 §4), for a stalled create or teardown;
- `DeleteError`, for a stalled delete (853 §4);
- `power_operation`, and the event's `powerOperation`, whose message 853 §5
  carries;
- the error returned to the caller of an explicit start, stop, restart,
  suspend or ensure-running.

No server change is needed for it, on any server version, and `ErrorModel`
does not change. A caller that joined the operation, or read its kept
outcome (825 §2), gets the same answer as the operation's own caller, so the
same name.

**A caller whose wait ended first** gets `operation-running` (825 §3), or
`call-budget-spent` for a stop cut by its budget or a request that gave up
on the lock. The server keeps no text of either, so it gets no ID. It finds
the snapshot through the box's `lastDiagnostic`, and for a stall through
`powerOperation`'s message on the box and its events.

This ADR adds no new writer of `ErrorMessage`, `stall_error` or
`DeleteError`, and changes no path's recorded state. Which outcomes reach
the row is 853's decision. A failure outside a create or a teardown still
reaches only its caller and `lastDiagnostic`.

### 3. What a snapshot holds, and its bounds

The document is JSON, declared as `SandboxDiagnostic` in `server.yaml`. Each
section is optional and carries its own `error` when capturing it failed or
ran out of time. A missing guest is itself a finding.

Each bound below is on the section's **serialized** size, JSON escaping
included, so a box's control bytes cannot grow its own snapshot past the
limit. The pool agent serializes each section and trims it to its bound
before it sends: the journal loses its oldest lines first, and other text
loses its start, keeping the tail. A trimmed section says so with
`truncated: true`.

| Section | Contents | Serialized bound |
| --- | --- | --- |
| `operation` | Kind, operation ID, trigger (reconcile, instruction, use, wake, power-down, start-on-use), began, ended or declared at, outcome (failed or stalled), error text | 6 KiB |
| `steps` | 853 §2's step record: each step's name, began and ended, its window (silence or fixed) and ceiling, and for a step with a silence window, each signal with its last value (each at most 256 bytes) and when it last moved | 12 KiB, the oldest steps dropped first |
| `pool` | Power lock: the holding operation's ID and kind, when it began, how many wait. Abandoned driver calls: operation and began. The machine record's `GuestRepairNeeded`, `Started`, `StartedReason`, `Frozen`, and the placement's layer and pins. The pool agent's version and the placed sandbox agent's version | 4 KiB |
| `provider` | The driver's view: provider instance ID and name, the provider's own status and exit reason (archil: `sandbox_id`, `status`, `exit_reason`). For the Docker runtime, the container's state, exit code, `OOMKilled`, error, finish time, and the 20-line log tail it already reads | 8 KiB |
| `guest` | Only if the guest answers: `systemctl is-system-running`, `systemctl list-jobs --no-pager` and `systemctl list-units --failed --no-pager`, at most 2 KiB each, and `journalctl -n 200 --no-pager -o short-iso` in the rest | 32 KiB |

The sections add up to 62 KiB, under the document's 64 KiB with its
envelope. The server adds its own version on receipt. It measures the
64 KiB on the body it receives, and the 2 KiB left over covers a difference
in how the two sides escape JSON. It refuses a document over 64 KiB with
413. That is a pool bug, not a box's doing: the pool logs it
at ERROR and drops the snapshot (§4).

**Every string the pool supplies is untrusted**, the operation's error text
included, since it can hold guest stderr and provider text (Context). The
server removes control characters from every string in the document when it
receives it, before it stores it: the C0 range except tab and newline, DEL,
and the C1 range, U+0080 to U+009F. Every reader, the console included, gets
clean text.

**One deadline covers the whole capture: 30 seconds.** The capture runs on a
context detached from the operation's request. A request whose call budget
is spent (248 §3) still gets its snapshot. Each section that calls out runs
in its own goroutine: the provider's driver method, the Docker inspect and
log tail, and the guest commands. The capture abandons any section still
running at the deadline and records `error: "did not answer within 30s"`
for it. The driver that just ignored its context (430 §1) may ignore this
one too. Only the deadline bounds the capture.

**An abandoned capture is tracked as 430 tracks an abandoned call.** A box
has at most one capture in flight. The capture holds a `handover.Mark` on a
file of its own in the lock tree, `<sandbox>.capture`, from its start until
its last section returns, abandoned or not. It decides only whether a new
capture skips its `provider` and `guest` sections. The outbox reads the
entry's own writing mark (§1), never this one. The mark is released when it
returns, or when its process exits, as an abandoned driver call's mark is
(`machinedriver.go:82-98`). So it needs no record written under the power
lock, which an abandoned capture no longer holds when it returns. Either
agent of a handover sees it. A capture that finds the mark held skips the
provider and guest sections, and records that an earlier capture was still
in flight. No later holder waits for the mark: a capture only reads.

**The capture runs after the answer and before the holder lets go of the
power lock** (§1), for a failure and a stall alike, so the caller is not
kept waiting and the next operation does not change what is recorded. It
adds at most 30 seconds to the lock's hold, past the step's return (853
§2), and nothing to the caller's answer. The outcomes §1 exempts, a stall
behind an abandoned call among them, add nothing.

**No redaction.** A guest's journal is the box's own output, and may hold
anything the box printed. §5 limits who reads it, and §2 seals it at rest.
Neither the pool nor the server interprets any field of the guest section.

### 4. The pool sends it, and keeps it until the server has it

A new pool route, `POST /pool-agent/{poolId}/sandbox-diagnostics`, takes one
snapshot. It is authorized as the pool's other reports are. The snapshot's
`id` makes the post idempotent: a second post of the same ID answers as the
first did.

**The pool agent keeps an outbox in the pool's durable data**, a directory
under `PoolData`, not in either agent's memory and not on the `/run` tmpfs,
which a Docker pool's container mounts at 64 MiB and shares with the power
locks. It writes the snapshot there first, then sends it. A pool
container's restart or a reboot keeps it. During a handover, the agent
holding the outbox's lock file, in the lock tree, sends from it. A double
send is harmless, since the post is idempotent. The pool agent drops a
snapshot only on:
- a 2xx;
- one of the route's terminal refusals, each a problem type of its own: the
  box is not hosted by this pool (deleted or moved), the document is
  invalid, or the document is too large (413).

Everything else is retried with backoff, for 24 hours: a 404 or 405 with no
such problem type (a replica without the route, in a rolling restart or a
rollback), a 401 (an expired pool assertion), a 400 unknown field (a server
older than the document), a 5xx, or no answer. The outbox holds at most the
newest 3 snapshots per box, plus a box's `first` snapshot, and at most 16
MiB for the whole pool. Past that, it drops the oldest snapshot that is not
a `first`, then the oldest `first`. A snapshot taken while the server is
unreachable, or just before the pool agent or its container restarts,
still arrives. One taken just before the pool's host is replaced may not,
nor one for a box moved to another pool before it was sent.

**The server logs each snapshot once, at WARN, when it receives it.** The
line has the box, the pool, the operation and its ID, the outcome, the step,
the diagnostic ID and the operation's error text, cut to 1 KiB. That error
text can hold guest output (Context), as `errorMessage` already can. The
guest section is never logged: it is the box's content, and server logs
travel further than the table, to log shipping and bug reports.

### 5. Who reads it, and how

**The owner decided how long a snapshot is kept and who reads it**
([#2445](https://github.com/discobox-ai/discobox/issues/2445#issuecomment-7760710556)):
"Keep until deletion, project members read". A snapshot, its guest section
included, is kept until its box is deleted (§2), within §2's retention of
a box's newest five and its `first`. Project members read it, and so does a
lead box (below).

**Reads use two routes:**
- `GET /projects/{projectId}/sandboxes/{sandboxId}/diagnostics` lists a
  box's snapshots, newest first, without their documents;
- `GET /projects/{projectId}/sandboxes/{sandboxId}/diagnostics/{diagnosticId}`
  returns one document.

**A person reads them as they read the pool's logs**
(`/projects/{projectId}/pools/{poolId}/logs`), as a member of the project.
A project member can already run commands in any box of the project
(`discobox admin exec`) and read its journal there.

**A lead box reads its children's.** The sandbox role admits both routes
for a box the caller leads (`childDiscobox`), as it admits that box's exec,
service and provision logs. Leading follows `ParentSandboxID`, so an adopted
box's snapshots go to its adopter, not its creator. The issue names a factory worker as a
reader, and that worker is a lead box. It also sees the `pool` and
`provider` sections, which no sandbox route serves today: the lock, the
machine record and the provider's status, none of them secret. Any other
sandbox principal is refused, so one box cannot read a peer's journal.

**The CLI command is `discobox admin box diagnose <box>`.** It prints the
latest snapshot:
- `--list` lists them;
- `--id` picks one;
- `-o json` prints the document.

### 6. The driver reports its own view

853 defers to #2476 the disco-vm changes its signals need, a finer
provider status among them. This section decides the method the
`provider` section reads, and #2476 can use it as a signal. disco-vm's
`machine.Driver` gains a required method returning the provider's own view
of an instance: its ID, name, status and exit reason, as the provider names
them. Every driver implements it, with the fields it has. The archil driver
returns `sandbox_id`, `status` and `exit_reason`, which it reads today and
drops. It is a required method, not an optional interface, per `CLAUDE.md`.
A driver with no status of its own returns its state enum as the status.
This is a change in discobox-ai/vm, and the `provider` section reads it.

## Alternatives rejected

**Carry the snapshot in an event.** It is the issue's first suggestion. An
event is the box's whole listing state, replayed to every consumer. A KiB
journal would ride in every console's replay and every peer box's stream.
The box's next state change would make it prunable after 24 hours (316 §4),
which is the same loss as the rotating journal.

**A new event type with its own retention.** This would keep the snapshot
out of the listing snapshot. The stream already hides some fields from some
principals, so its visibility could be handled. Its retention could not:
316 §4 compacts the log to each box's latest event, and a diagnostic would
need a second rule in that log. A table with its own reads and count-based
retention needs no change to the stream.

**Put it in `errorMessage`.** The row's message is shown in listings, in the
console's cursor line and in events. It is for one line, and most failing
paths do not write it (Context).

**The diagnostic ID as a field of `ErrorModel`.** An earlier draft had it.
`ErrorModel` is closed, and the server's decoder refuses a field it does not
know. A server rolled back past the change would fail to decode every
problem from an agent that sends it, and lose `mapPoolClientError`'s
classification with it.

**The diagnostic ID in a response header, for the server to add to its
messages.** An earlier draft had it. The server would have to append it in
every place it copies a pool's message (`ErrorMessage`, `stall_error`,
`DeleteError`, a caller's error), and an older server would append it
nowhere. The pool agent writing it into its own message reaches every one
of those places, on every server version, with no server change.

**A `diagnosticId` field on the `powerOperations` record.** An earlier draft
had it. The batch is closed, so the field would need 853 §5's staging, a
server release ahead of the agents, and the message already names the
snapshot.

**Capture before answering.** An earlier draft captured first. A guest that
hangs holds a capture for its 30 seconds, and an explicit start's attach
wait, 2 minutes since its progress last moved, can run out first. The
caller then gets `operation-running` and no ID in place of the failure. The
ID is known before the capture, and the lock held after the answer keeps
the box as it was, so nothing is gained by making the caller wait.

**The server takes its own snapshot when the pool does not answer.** An
earlier draft had it. Every ensure-running, wake retry and reconcile retry
for every box of an unreachable pool, on every server replica, would take
one. Bounding that needs shared state in the database, and the snapshots
would push out each box's pool snapshots while saying only "unreachable",
which `ErrPoolNotReachable` and the pool's status already say.

**The server pulls a snapshot from the pool agent when it records a
failure.** Most failures never reach the server (Context), so nothing would
ask. A pull after the fact also captures a later moment, after the lock was
released and the next operation ran. And it finds nothing when the pool
agent is gone or replaced, which is when an investigation needs it most.

**Ride on the pool's state reports.** A complete sync restates every box
every 60 seconds. A snapshot there would be resent until something cleared
it, or need its own acknowledgement, which is what §4's route and outbox
already are.

**Keep snapshots only on the pool, and read them through it.** It needs no
server storage. It loses them when the pool's host or its agent's container
is replaced on repair (26-12-02-200), or the pool is deleted.

**Keep snapshots for a fixed age instead of a fixed count.** A box that
fails once and then sits stopped for a week would lose its only record.
A count keeps the evidence of a box nobody touched, and still bounds a box
that fails often.

**A plain time limit on captures per box.** The first draft took at most one
capture every 2 minutes. A box in use after a refusal kept failing, and a
new snapshot every 2 minutes pushed out the one that recorded the cause.
The window could also hide a stall behind a trivial failure. A window per
key, and keeping the first snapshot of a streak, keep the cause.

**Keep the capture state in the pool agent's memory.** A restart, common in
the middle of an incident, would forget the open streak, so the next
failure would be marked `first` and the real cause pruned five snapshots
later. During a handover the two agents would each keep their own, and both
could capture at once.

**Check that the pool hosts the box with a count, as the inventory does.**
Under PostgreSQL's read committed isolation a delete that commits between
the count and the insert leaves a row behind, here one holding a box's
journal. A foreign key with a cascade closes the race in the database.

**Drop the guest section after 14 days**, keeping the rest of the snapshot.
The owner chose otherwise (§5). The boxes it would serve, ones left broken for
weeks, are the ones whose journal is still wanted. §2 already bounds how
many snapshots a box keeps.

**Let only project admins read the guest section.** The owner
(§5) chose otherwise. A project member can already read the box's journal through
`discobox admin exec`.

**Redact the guest's journal.** There is no rule that tells a secret from a
log line, and a partial redaction would invite trust in it. §5's readers
can already read the box.

## Open for implementation

- **The terminal refusals' problem type URIs.**
- **Which existing driver call carries the Docker runtime's view**, so its
  20-line log tail is read once, not twice.
- **The format of `diagnostics.json` and of the lock file's holder
  record**, and how the outbox's lock file is taken over when its holder
  exits.

## Consequences

- A box whose power operation failed or stalled has a snapshot of that
  moment that outlives the pool's journal: its 5 most recent and the first
  of its latest streak, until the box is deleted. An investigation of #2441
  or #2443 starts from `discobox admin box diagnose`, not a 60000-line log.
- Every power path in the pool agent gains an operation ID and a capture at
  its outcome. Every path that answers a caller names the snapshot in its
  message.
- The server gains a sealed table with a cascading foreign key, two read
  routes, a pool route, and a field on the sandbox resource and the event
  data. The pool agent gains a file in each box's durable tree, a capture
  mark per box in its lock tree, a holder record in each lock file, and an
  outbox directory in its durable data. Its outcome messages end with the
  snapshot's name.
- disco-vm's `machine.Driver` gains a required method in every driver.
- A failing or stalling operation holds the power lock up to 30 seconds
  longer, for its capture, after it has answered, unless #2477 lets a
  stalled step go sooner. A stall behind an abandoned call does not.
- The `steps` section and the `powerOperations` record's named message wait
  on 853's implementation, and the `steps` section's signals on #2476's. The operation-running caller's path waits on 825's. The
  other sections wait on neither.
