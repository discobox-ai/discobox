# 26-12-12-243 — A power operation that fails or stalls leaves a diagnostic snapshot, kept beside its box

- **Status**: Proposed (amends [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1, as [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md)
  left it: the event data gains `lastDiagnostic`, a reference with no
  diagnostic content. Builds on [26-12-12-853](https://github.com/discobox-ai/discobox/pull/2447)
  (Proposed in #2447, for #2444), and takes up its Deferred "A diagnostic
  snapshot on a stall": its outcomes, its steps and its `powerOperation`
  record are the ones used here, and §1 says how this follows it)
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

- **Few power failures reach the box's row.** Only the sandbox reconciler's
  create, repair and archive write one, through `RecordFailure`
  (`server/internal/model/lifecycle.go:121`; `reconciler.go:313`, `:345`;
  `archive.go:102`). The rest go elsewhere:
  - an explicit start, stop or restart returns its error to the caller and
    writes nothing (`service.go:1036`);
  - ensure-running on use returns it to the caller (`use.go:96`);
  - a scheduled wake the pool refused is a `slog.Warn` only
    (`power_reconcile.go:294`);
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
  - The pool has no per-box debug route.
- **The pool's answer has no room for it.** The pool agent answers with an
  RFC 7807 problem (`pool-agent/api/openapi/pool.yaml:435`). The server
  reads only its `type` and `detail` (`mapPoolClientError`,
  `server/providers/poolruntime/agent_client.go:1420`). A state report
  carries no error at all (`PoolSandboxState`, `api/openapi/server.yaml`),
  by design.
- **The provider's own view is lost on the way up.** disco-vm's
  `machine.Driver.State` returns only a state enum, which the pool agent
  reads as stopped, running, paused or unknown.
  Archil's `sandbox_id`, `status` and `exit_reason` reach the pool agent
  only as text inside error strings (discobox-ai/vm `pkg/machine/archil`).
  The Docker runtime already reads a 20-line container log tail on exit
  (`runtime.go:3287`).
- **The guest is read with bounds.** A command the pool runs in a guest keeps
  only a bounded tail of its output (`tailBuffer`, 4 KiB for the agent stop,
  `machine.go:1872`; `pool-agent/REVIEW.md`, "What the pool reads from a
  guest is bounded"). The guest's binaries are the box's own.
- **The event stream cannot hold it.** An event is the box's whole listing
  state (316 §1, 186 §1). Every consumer replays the latest event of every
  box, and the console builds its rows from them. Every event but a box's
  latest is pruned after 24 hours (316 §4). Box principals in the project
  read the stream (26-11-01-560). A snapshot of a few KiB of guest journal
  would go to every console on every replay, to every peer box, and would be
  pruned by the box's next state change.
- **The server already stores KiB-scale per-box documents in their own
  table.** `sandbox_inventories` holds documents up to 4 MiB
  (`maxSandboxInventoryBytes`, `pools/agent_service.go:330`). Schema changes
  are GORM `AutoMigrate` plus hand-written steps
  (`server/internal/database/database.go:186`).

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
  the call, and 2 minutes without one is the pool not answering (853 §5);
- a stalled create keeps `ErrorMessage` with `ErrorReason` `stalled`, and any
  other stalled operation is reported as `powerOperation` on the state
  report, the row and the event (853 §§6-7).

853 defers this snapshot to #2445 and names `powerOperation` as what it
attaches to.

## Decision

### 1. A snapshot is taken when an operation's outcome is decided, by whoever decides it

A power operation is create, start, restart, stop, ensure-running, power-down
and archive, on every path in Context: reconciler, explicit instruction,
use, wake and the pool's start-on-use.

**It is taken for two outcomes.** The pool agent takes one when an operation
ends **failed**, or is declared **stalled**. It takes none for success.

**The outcome model is 853's.** Failed and stalled are the outcomes 853 §1
lists, classified where 853 classifies them. A stall is taken in 853 §4's
sequence, after the step is ended and the machine's state is read, and
before the stall is recorded and the power lock is let go. That is the
moment #2319 needed: the lock still held, the abandoned call still in
flight. If 853 changes in review, the triggers here follow what it decides,
without another ADR, as long as the pool agent still decides the outcome.

Until 853 is implemented, the fixed bounds it replaces are the deadlines.
Each expiry is a failure, as today, and gets a snapshot as a failure.

**The pool agent takes it whenever it decides.** It is the only component
that sees the guest, the driver, the lock and the machine record, as 853's
rejection of a server-side deadline says.

**The server takes a smaller one when only it knows.** That is when it reads
the pool as not answering: 2 minutes without a frame (853 §5), the fixed
deadline that 248 §2 keeps for a pool agent from before the stream, or a
pool it cannot reach. It records what only it knows (§3, `server` section).
The pool agent, if it is alive, decides its own outcome for the same
operation and sends its own snapshot when it can.

### 2. Snapshots live in their own table, and only a reference is on the box and its events

A server table, `sandbox_diagnostics`, holds the snapshots. Each row has:
- `id`, assigned by whoever took it;
- `project_id`, `sandbox_id` and `pool_id`;
- `at` (when it was taken) and `received_at`;
- `operation`, `outcome` and `step`, for listing without reading the
  document;
- `source`: `pool` or `server`;
- `document`: the snapshot, at most 64 KiB serialized (§3).

**Retention is by count, not age.** A box keeps its newest 5 snapshots. The
insert prunes the box's older rows in its own transaction. Snapshots stay
through an archive and go with the box's hard delete (ADR 0010), in the
delete's transaction. An investigation days later finds them. At most 320
KiB per box, and only boxes that failed have any.

**The box carries a reference.** The sandbox resource gains
`runtime.lastDiagnostic: {id, at, operation, outcome}`. The event data gains
the same `lastDiagnostic` (amending 316 §1). A new snapshot changes it and
so emits `sandbox.updated`. That event is what `discobox events` shows. It
carries no diagnostic content: no step timeline, no guest output, no error
text beyond what `errorMessage` already carries. So the stream's visibility
(186 §3) needs no change.

Like `poolRestart`, it is history, not state. A later success does not
clear it. The next snapshot replaces it.

**853's `powerOperation` names it.** A `powerOperation` whose outcome has a
snapshot carries its `diagnosticId`, on the state report, the row and the
event. It goes with that record when the next power operation begins.
`lastDiagnostic` stays.

**A message names it.** Wherever an operation's outcome is written as a
message, that message ends with `(diagnostic <id>)`. This covers the row's
`errorMessage` where the reconciler writes it, a failure today and a
stalled create under 853 §6, and the message of a stalled
`powerOperation`. It also covers the problem `detail` returned to the
caller of an explicit start, stop, restart or ensure-running. The pool's
answer carries the ID so the server can name a snapshot before the
snapshot itself has arrived: a `diagnosticId` extension member on its
problem (RFC 7807 §3.2), and the same field on 853 §5's final frame. This
ADR adds no new writer of `errorMessage` and changes no path's recorded
state. Which outcomes reach the row is 853's decision. A failure outside a
create still reaches only its caller and `lastDiagnostic`.

### 3. What a snapshot holds, and its bounds

The document is JSON, declared as `SandboxDiagnostic` in `server.yaml`. Each
section is optional and carries its own `error` when capturing it failed or
ran out of time. A missing guest is itself a finding. Text taken from a guest
or a provider is untrusted.

| Section | Contents | Bound |
| --- | --- | --- |
| `operation` | Kind, the pool's operation ID, trigger (reconcile, instruction, use, wake, power-down, start-on-use), began, ended or declared at, outcome, error text | error text 4 KiB |
| `steps` | 853 §§2-3's step record: each step's name, began and ended, its window, and each progress signal with its last value and when it last moved | 32 steps |
| `pool` | Power lock: the holding operation, when it began, how many wait. Abandoned driver calls: operation and began. The machine record's `GuestRepairNeeded`, `Started`, `StartedReason`, `Frozen`, and the placement's layer and pins. The pool agent's version and the placed sandbox agent's version | fixed fields |
| `provider` | The driver's view: provider instance ID and name, the provider's own status and exit reason (archil: `sandbox_id`, `status`, `exit_reason`). For the Docker runtime, the container's state, exit code, `OOMKilled`, error, finish time, and the 20-line log tail it already reads | 8 KiB |
| `guest` | Only if the guest answers: `systemctl is-system-running`, `systemctl list-jobs --no-pager`, `systemctl list-units --failed --no-pager`, and `journalctl -n 200 --no-pager -o short-iso` | 4 KiB each for the first three, 32 KiB for the journal, all through `tailBuffer` |
| `server` | Server-side only (§1): the call, when it was sent, the last frame it got (853 §5) and its step, its deadline and error, the pool's status, and when the pool last reported. The server version is added to every snapshot on receipt | fixed fields |

**The whole document is at most 64 KiB.** The server refuses a larger one
with 413 rather than cut it, so a pool bug is seen, not hidden.

**The guest section is read under two bounds.** It runs through the
runtime's existing guest exec, the one the placement and the agent stop
use. It takes no power lock. The whole section has a 20-second deadline.
It runs in its own goroutine, which the capture abandons at that deadline,
since a driver can ignore its context (430). A guest that does not answer is
recorded as `error: "the guest did not answer within 20s"`.

**The capture runs before the holder lets go of the power lock**, for a
failure and a stall alike, so the next operation does not change what is
recorded. It adds at most the 20-second guest deadline to the lock's hold,
on top of 853 §4's windows.

**Captures per box are limited.** A box takes at most one capture every 2
minutes. A failure inside that window increments `suppressed` on the next
snapshot instead. A box that fails start-on-use on every request does not
run four commands in a sick guest on every request, or turn over its 5
kept snapshots in a minute.

**No redaction.** A guest's journal is the box's own output, and may hold
anything the box printed. §4 limits who reads it. The pool and the server
read no field of the guest section.

### 4. The pool sends it, and keeps it until the server has it

A new pool route, `POST /pool-agent/{poolId}/sandbox-diagnostics`, takes one
snapshot. It is authorized as the pool's other reports are. The server
accepts a snapshot only for a box assigned to that pool. The snapshot's `id`
makes the post idempotent.

**The pool agent keeps a small outbox on its own disk.** It writes the
snapshot there first, then sends it. It deletes it once the server answers
2xx or 4xx; a 4xx will not change on a retry. It retries otherwise, with
backoff, for 24 hours. The outbox holds at most the newest 3 snapshots per
box. A snapshot taken while the server is unreachable, or just before the
pool agent restarts, still arrives. One taken just before the pool's host is
replaced may not.

**The server logs each snapshot once, at WARN, when it receives it.** The
line has the box, the pool, the operation, the outcome, the step, the
diagnostic ID and the operation's error text. The issue asks for the
snapshot to be logged. Only those fixed fields are: the guest section is the
box's content, and server logs travel further than the table, to
log shipping and bug reports.

### 5. Who reads it, and how

**Reads use two routes:**
- `GET /api/projects/{projectId}/sandboxes/{sandboxId}/diagnostics` lists a
  box's snapshots, newest first, without their documents;
- `GET /api/projects/{projectId}/sandboxes/{sandboxId}/diagnostics/{diagnosticId}`
  returns one document.

**They are authorized as the pool's logs are**
(`/projects/{projectId}/pools/{poolId}/logs`). A person who is a member of
the project may read them. A sandbox principal is refused: the routes are
not on the sandbox role's list, so one box cannot read another box's
journal. A project member can already run commands in any box of the
project (`discobox admin exec`) and read its journal there.

**The CLI command is `discobox admin box diagnose <box>`.** It prints the
latest snapshot:
- `--list` lists them;
- `--id` picks one;
- `-o json` prints the document.

It removes control characters, except newline and tab, from every text the
guest or provider supplied. A box cannot write escape sequences into the
terminal of the person investigating it.

### 6. The driver reports its own view

853 §3 needs a finer provider status from disco-vm for its boot signal, and
leaves the change open. This section is the shape both use. disco-vm's
`machine.Driver` gains a required method returning the provider's own view
of an instance: its ID, name, status and exit reason, as the provider names
them. Every driver implements it, with the fields it has.
The archil driver returns `sandbox_id`, `status` and `exit_reason`, which it
reads today and drops. It is a required method, not an optional interface,
per `CLAUDE.md`. A driver with no status of its own returns its state enum
as the status. This is a change in discobox-ai/vm, and the `provider`
section reads it.

## Alternatives rejected

**Carry the snapshot in an event.** It is the issue's first suggestion. An
event is the box's whole listing state, replayed to every consumer. A KiB
journal would ride in every console's replay and every peer box's stream.
The box's next state change would make it prunable after 24 hours (316 §4),
which is the same loss as the rotating journal.

**A new event type with its own retention.** This would keep the snapshot
out of the listing snapshot. It would still go to every stream reader,
including box principals, unless the stream gained per-type authorization.
It would also need a second retention rule in a log that 316 §4 compacts by
"latest per box". A table with its own reads and count-based retention does
both with no change to the stream.

**Put it in `errorMessage`.** The row's message is shown in listings, in the
console's cursor line and in events. It is for one line, and most failing
paths do not write it (Context).

**The server pulls a snapshot from the pool agent when it records a
failure.** Most failures never reach the server (Context), so nothing would
ask. A pull after the fact also captures a later moment, after the lock was
released and the next operation ran. And it finds nothing when the pool
agent is gone or replaced, which is when an investigation needs it most.
The server's own snapshot (§1) covers what it alone knows.

**Ride on the pool's state reports.** A complete sync restates every box
every 60 seconds. A snapshot there would be resent until something cleared
it, or need its own acknowledgement, which is what §4's route and outbox
already are.

**Keep snapshots only on the pool, and read them through it.** It needs no
server storage. It loses them when the pool's host or its agent's container is replaced
on repair (26-12-02-200), or the pool is deleted.

**Keep snapshots for a fixed age instead of a fixed count.** A box that
fails once and then sits stopped for a week would lose its only record.
A count keeps the evidence of a box nobody touched, and still bounds a box
that fails often.

**Redact the guest's journal.** There is no rule that tells a secret from a
log line, and a partial redaction would invite trust in it. §5's readers
can already read the box.

## Open for implementation

- **Where the per-box capture limit lives.** It can be in the pool agent's
  memory and reset on its restart, or in the outbox.
- **The diagnostic ID's form.** It can be a ULID or a prefixed random ID, as
  long as it is unique across pools and sortable by time.
- **The server's snapshot of a call the pool did not answer** (§1). Whether
  it reads the pool's last report time from the pool row or the pool
  agent's registration.
- **Which existing driver call carries the Docker runtime's view**, so its
  20-line log tail is read once, not twice.

## Consequences

- A box whose power operation failed or stalled has a snapshot of that
  moment that outlives the pool's journal, for its 5 most recent, until the
  box is deleted. An investigation of #2441 or #2443 starts from
  `discobox admin box diagnose`, not a 60000-line log.
- Every power path in the pool agent gains a capture at its outcome, and
  every path that answers a caller names the snapshot in its message.
- The server gains a table, two read routes, a pool route, and a field on
  the sandbox resource and the event data. The pool agent gains an outbox
  directory on its disk.
- disco-vm's `machine.Driver` gains a required method in every driver.
- A failing operation holds the power lock up to 20 seconds longer, for its
  guest capture.
- The `steps` section and `powerOperation`'s `diagnosticId` wait on 853's
  implementation. The other sections do not.
