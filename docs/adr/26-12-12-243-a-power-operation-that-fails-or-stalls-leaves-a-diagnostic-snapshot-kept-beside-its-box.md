# 26-12-12-243 — A power operation that fails or stalls leaves a diagnostic snapshot, kept beside its box

- **Status**: Proposed (amends [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1, as [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md)
  left it: the event data gains `lastDiagnostic`, a reference with no
  diagnostic content. Builds on [26-12-12-853](https://github.com/discobox-ai/discobox/pull/2447)
  (Proposed in #2447, for #2444), and takes up its Deferred "A diagnostic
  snapshot on a stall". It is meant to be accepted after 853: see §1)
- **Date**: 2026-12-12
- **Issue**: [#2445](https://github.com/discobox-ai/discobox/issues/2445)
- **Relates to**: [26-12-12-853](https://github.com/discobox-ai/discobox/pull/2447)
  (a power operation fails on silence, and an unknown outcome is stalled);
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
  - The power lock's holder and when it began live only in `watchPowerHold`'s
    closure (`pool-agent/sandboxruntime/powerlock.go:130`), which logs every
    5 minutes.
  - Abandoned driver calls are in `r.abandoned`
    (`machinedriver.go:45`, `:64`).
  - The machine record (`machine.go:247`) holds `GuestRepairNeeded`,
    `Started`, `StartedReason` and `Frozen`. The placement is
    `placedRecord` (`agentlayer.go:251`).
  - A power operation has no ID.
  - The pool has no per-box debug route.
- **The pool's answer has no room for it.** The pool agent answers with a
  problem whose schema is closed (`ErrorModel`, `additionalProperties:
  false`, `pool-agent/api/openapi/pool.yaml:436`). The server decodes every
  `application/problem+json` body with the generated decoder
  (`agent_client.go:960`), which refuses a field it does not know. It reads
  only `type` and `detail` (`mapPoolClientError`, `agent_client.go:1420`).
  A state report carries no error at all (`PoolSandboxState`,
  `api/openapi/server.yaml`), by design.
- **Upgrades restart the server first.** A pool's agent is replaced after
  it (`refusesAnUnknownField`, `agent_client.go:982`). For a while, a
  newer server talks to an older agent, and during a rolling restart some
  replicas are older than others.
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
  `server/internal/store/encryption.go:47`). `PutSandboxInventory` checks,
  in the transaction that writes, that the pool still hosts the box
  (`agent_service.go:379`). `UpdateSandbox` writes every column but
  `sandboxOmittedColumns` (`server/internal/store/sandboxes.go:571`).
- **A lead box reads its children's logs.** The sandbox role admits a box to
  the exec, service and provision logs of a box it created
  (`childDiscobox`, `server/internal/auth/authorizers.go:184-233`).

The triage named four questions: where the snapshot lives, how it gets from
the pool to the server, its bounds and who reads it, and what "stalls" means.
The last is #2444's, and its ADR, 26-12-12-853, is proposed in #2447 as this
is written. It decides:
- a power operation ends succeeded, failed or stalled, and the pool agent
  classifies its error where the error is made (853 §1);
- the progress deadline is the pool agent's alone, per step, with a silence
  window, an opaque window and a ceiling (853 §§2-3);
- a stalled step's holder ends the step, abandons a driver call that ignores
  its context, reads the machine's state, records the stall, answers, and
  lets go of the power lock (853 §4);
- the server judges only whether the pool answers, by a stream of frames on
  the call (853 §5);
- a stalled create keeps `ErrorMessage` with `ErrorReason` `stalled`, and any
  other stalled operation is reported as `powerOperation` on the state
  report, the row and the event (853 §§6-7).

853 defers this snapshot to #2445 and names `powerOperation` as what it
attaches to.

## Decision

### 1. The pool agent takes a snapshot when it decides an operation failed or stalled

A power operation is create, start, restart, stop, suspend, ensure-running
and power-down, on every path in Context: reconciler, explicit instruction,
use, wake and the pool's start-on-use. Archive is one too. 853 does not
stream it, so it keeps 248's fixed bound, and its expiry is a failure.

The pool agent gives each power operation an **operation ID** when the
operation takes the power lock. The snapshot, 853's `powerOperation` and
the power lock's holder record carry it.

**The outcome model is 853's.** The pool agent takes a snapshot when an
operation ends failed or stalled, as 853 §1 classifies them. It takes none
for success. A stall is taken in 853 §4's sequence, after the step is ended
and the machine's state is read, and before the stall is recorded and the
power lock is let go. That is the moment #2319 needed: the lock still held,
the abandoned call still in flight.

**This ADR is to be accepted after 853.** If 853 changes in its review, this
ADR is revised to match in its own PR before it is accepted. Once 853 has
landed, its links here become relative links, a mechanical correction.
Until 853 is implemented, the fixed bounds it replaces are the deadlines.
Each expiry is a failure, as today, and gets a snapshot as a failure.

**Only the pool agent takes snapshots.** It is the only component that sees
the guest, the driver, the lock and the machine record. The server takes
none, even when the pool does not answer. That case is already recorded:
`ErrPoolNotReachable`, the pool's own status, and 853's `stalled`. A pool
agent that is alive takes its own snapshot of the same operation and sends
it when it can (§4).

**Some failures take no snapshot.** 853 §1 counts as failed the refusals
that answer what the box is, not how it is doing:
- `ErrNoContainer`;
- `ErrArchived`;
- an image that is not available;
- a harness fence;
- a recorded `GuestRepairNeeded`.

Start-on-use meets these on every proxied request, so a snapshot of each
would push out the snapshot of their cause. The refusal of a box with
`GuestRepairNeeded` names the snapshot of the failure that set it. The
machine record keeps that snapshot's ID beside the flag.

**A repeat is not captured again.** A capture's key is the operation kind,
the outcome, the step, and the error's problem type. A failure whose key
matches the box's last capture within 10 minutes takes no snapshot. Its
message names that last snapshot. A stall, or a failure with a new key, is
always captured. A box that fails start-on-use on every request takes one
snapshot, not one per request.

### 2. Snapshots live in their own table, and only a reference is on the box and its events

A server table, `sandbox_diagnostics`, holds the snapshots. Each row has:
- `id`, a ULID the pool assigns, so IDs sort by time;
- `project_id`, `sandbox_id` and `pool_id`, from the box's assignment, not
  from the posted body;
- `operation_id`, `operation`, `outcome` and `step`, for listing without
  reading the document;
- `at`, when the pool took it, and `received_at`;
- `first`: whether this is the first snapshot since a power operation on
  the box last succeeded, as the pool agent knows it;
- `document`: the snapshot, at most 64 KiB serialized (§3).

**The document is sealed at rest**, under the project's key, as the
inventory's document is (`sealedColumns`, keyed by `project_id` and `id`).
It holds the guest's journal unredacted.

**The insert is the only writer.** In one transaction it:
1. checks that the pool still hosts the box, as `PutSandboxInventory` does;
   a box deleted or moved since is refused (§4), so a late post leaves no
   row behind a hard delete;
2. inserts the row;
3. sets the box's `last_diagnostic`, only when the new row's `(at, id)` is
   later than the current one's, so a retry that arrives late does not turn
   the reference back;
4. prunes the box's rows beyond what retention keeps.

`last_diagnostic` joins `sandboxOmittedColumns`, so `UpdateSandbox` never
writes it.

**Retention is by count, not age.** A box keeps its newest 5 snapshots, by
`(at, id)`, and also the newest row with `first` set, if that is older. A
streak of failures cannot push out the snapshot of its cause. Snapshots stay
through an archive and go with the box's hard delete (ADR 0010), in the
delete's transaction. At most 6 rows, 384 KiB, per box, and only boxes that
failed or stalled have any.

**The box carries a reference.** The sandbox resource gains
`runtime.lastDiagnostic: {id, at, operation, outcome}`. The event data gains
the same `lastDiagnostic` (amending 316 §1). A new snapshot that moves it
emits `sandbox.updated`. That event is what `discobox events` shows. It
carries no diagnostic content: no step timeline, no guest output, no error
text beyond what `errorMessage` already carries. So the stream's visibility
(186 §3) needs no change.

It is history, as the pool's `lastRestart` is (200 §2). A later success does
not clear it. A later snapshot replaces it.

**853's `powerOperation` names it.** A `powerOperation` whose outcome has a
snapshot carries its `diagnosticId` and the `operationId`, on the state
report, the row and the event. It goes with that record when the next power
operation begins. `lastDiagnostic` stays.

**A message names it.** Wherever an operation's outcome is written as a
message, that message ends with `(diagnostic <id>)`. This covers:
- the row's `errorMessage` where the reconciler writes it, a failure today
  and a stalled create under 853 §6;
- the message of a stalled `powerOperation`;
- the problem `detail` returned to the caller of an explicit start, stop,
  restart, suspend or ensure-running.

A repeat that took no snapshot (§1) names the snapshot it repeats.

The pool's answer carries the ID, so the server can name a snapshot before
the snapshot has arrived. `ErrorModel` in `pool.yaml` declares
`diagnosticId`, and 853 §5's final frame carries the same field. Because
`ErrorModel` is closed, the server that knows the field rolls out before an
agent that sends it, which is the upgrade order already. This ADR adds no
new writer of `errorMessage` and changes no path's recorded state. Which
outcomes reach the row is 853's decision. A failure outside a create still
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
| `operation` | Kind, operation ID, trigger (reconcile, instruction, use, wake, power-down, start-on-use), began, ended or declared at, outcome, error text | 6 KiB |
| `steps` | 853 §§2-3's step record: each step's name, began and ended, its window, and each progress signal with its last value (each at most 256 bytes) and when it last moved | 12 KiB, the oldest steps dropped first |
| `pool` | Power lock: the holding operation's ID and kind, when it began, how many wait. Abandoned driver calls: operation and began. The machine record's `GuestRepairNeeded`, `Started`, `StartedReason`, `Frozen`, and the placement's layer and pins. The pool agent's version and the placed sandbox agent's version | 4 KiB |
| `provider` | The driver's view: provider instance ID and name, the provider's own status and exit reason (archil: `sandbox_id`, `status`, `exit_reason`). For the Docker runtime, the container's state, exit code, `OOMKilled`, error, finish time, and the 20-line log tail it already reads | 8 KiB |
| `guest` | Only if the guest answers: `systemctl is-system-running`, `systemctl list-jobs --no-pager` and `systemctl list-units --failed --no-pager`, at most 2 KiB each, and `journalctl -n 200 --no-pager -o short-iso` in the rest | 32 KiB |

The sections add up to 62 KiB, under the document's 64 KiB with its
envelope. The server adds its own version on receipt. It refuses a document
over 64 KiB with 413. That is a pool bug, not a box's doing: the pool logs it
at ERROR and drops the snapshot (§4).

**Every string the pool supplies is untrusted**, the operation's error text
included, since it can hold guest stderr and provider text (Context). The
server removes control characters other than newline and tab from every
string in the document when it receives it, before it stores it. Every
reader, the console included, gets clean text.

**One deadline covers the whole capture: 30 seconds.** The capture runs on a
context detached from the operation's request. A request whose call budget
is spent (248 §3) still gets its snapshot. Each section that calls out runs
in its own goroutine: the provider's driver method, the Docker inspect and
log tail, and the guest commands. The capture abandons any section still
running at the deadline and records `error: "did not answer within 30s"`
for it. The driver that just ignored its context (853 §4) may ignore this
one too. Only the deadline bounds the capture.

**An abandoned capture is tracked.** A box has at most one capture in
flight. An abandoned capture's goroutine is recorded beside the box until it
returns, but it is not one of 430's abandoned calls: it only reads, so no
later holder waits for it. A capture that finds an earlier one still in
flight skips the provider and guest sections, and records when that capture
began.

**The capture runs before the holder lets go of the power lock**, for a
failure and a stall alike, so the next operation does not change what is
recorded. It adds at most 30 seconds to the lock's hold, on top of 853 §4's
windows.

**No redaction.** A guest's journal is the box's own output, and may hold
anything the box printed. §5 limits who reads it, and §2 seals it at rest.
Neither the pool nor the server interprets any field of the guest section.

### 4. The pool sends it, and keeps it until the server has it

A new pool route, `POST /pool-agent/{poolId}/sandbox-diagnostics`, takes one
snapshot. It is authorized as the pool's other reports are. The snapshot's
`id` makes the post idempotent: a second post of the same ID answers as the
first did.

**The pool agent keeps a small outbox on its own disk.** It writes the
snapshot there first, then sends it. It drops a snapshot only on:
- a 2xx;
- one of the route's terminal refusals, each a problem type of its own: the
  box is not hosted by this pool (deleted or moved), the document is
  invalid, or the document is too large (413).

Everything else is retried with backoff, for 24 hours: a 404 or 405 with no
such problem type (a replica without the route, in a rolling restart or a
rollback), a 401 (an expired pool assertion), a 400 unknown field (a server
older than the document), a 5xx, or no answer. The outbox holds at most the
newest 3 snapshots per box, plus a box's `first` snapshot. A snapshot taken
while the server is unreachable, or just before the pool agent restarts,
still arrives. One taken just before the pool's host is replaced may not.

**The server logs each snapshot once, at WARN, when it receives it.** The
line has the box, the pool, the operation and its ID, the outcome, the step,
the diagnostic ID and the operation's error text, cut to 1 KiB. That error
text can hold guest output (Context), as `errorMessage` already can. The
guest section is never logged: it is the box's content, and server logs
travel further than the table, to log shipping and bug reports.

### 5. Who reads it, and how

**Reads use two routes:**
- `GET /api/projects/{projectId}/sandboxes/{sandboxId}/diagnostics` lists a
  box's snapshots, newest first, without their documents;
- `GET /api/projects/{projectId}/sandboxes/{sandboxId}/diagnostics/{diagnosticId}`
  returns one document.

**A person reads them as they read the pool's logs**
(`/projects/{projectId}/pools/{poolId}/logs`), as a member of the project.
A project member can already run commands in any box of the project
(`discobox admin exec`) and read its journal there.

**A lead box reads its children's.** The sandbox role admits both routes
for a box the caller created (`childDiscobox`), as it admits that box's
exec, service and provision logs. The issue names a factory worker as a
reader, and that worker is a lead box. Any other sandbox principal is
refused, so one box cannot read a peer's journal.

**The CLI command is `discobox admin box diagnose <box>`.** It prints the
latest snapshot:
- `--list` lists them;
- `--id` picks one;
- `-o json` prints the document.

### 6. The driver reports its own view

853 §3 needs a finer provider status from disco-vm for its boot signal, and
leaves the change open. This section is the shape both use. disco-vm's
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

**The server takes its own snapshot when the pool does not answer.** The
first draft of this ADR had it. Every ensure-running, wake retry and
reconcile retry for every box of an unreachable pool, on every server
replica, would take one. Bounding that needs shared state in the database,
and the snapshots would push out each box's pool snapshots while saying only
"unreachable", which `ErrPoolNotReachable` and the pool's status already
say.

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
The window could also hide a stall behind a trivial failure. Keying on the
outcome and keeping the first snapshot of a streak keeps the cause.

**Redact the guest's journal.** There is no rule that tells a secret from a
log line, and a partial redaction would invite trust in it. §5's readers
can already read the box.

## Open for implementation

- **Where the capture key and the `first` flag live.** They can be in the
  pool agent's memory and reset on its restart, or in the outbox.
- **The terminal refusals' problem type URIs.**
- **Which existing driver call carries the Docker runtime's view**, so its
  20-line log tail is read once, not twice.

## Consequences

- A box whose power operation failed or stalled has a snapshot of that
  moment that outlives the pool's journal: its 5 most recent and the first
  of its latest streak, until the box is deleted. An investigation of #2441
  or #2443 starts from `discobox admin box diagnose`, not a 60000-line log.
- Every power path in the pool agent gains an operation ID and a capture at
  its outcome. Every path that answers a caller names the snapshot in its
  message.
- The server gains a sealed table, two read routes, a pool route, and a
  field on the sandbox resource and the event data. The pool agent gains an
  outbox directory on its disk. `ErrorModel` gains `diagnosticId`.
- disco-vm's `machine.Driver` gains a required method in every driver.
- A failing or stalling operation holds the power lock up to 30 seconds
  longer, for its capture.
- The `steps` section and `powerOperation`'s fields wait on 853's
  implementation. The other sections do not.
