# Store Design

`internal/store` owns application persistence. It is the only server package that
should issue resource-level GORM queries or write resource rows directly. The one
exception is the reconcile engine's dirty marks, which `internal/reconcile` writes
itself — inside a store transaction when they commit with intent.

The store marks in one place: a binding written with an expiry arms the
binding expiry sweep at that instant (`reconcile.MarkAtTx` in
`recordBindingEventTx`), because that timer has to commit with every binding
write whoever writes it. It is not licence for others: every other mark is the
resource service's, through the engine, so the engine is woken.

## Boundaries

```mermaid
flowchart LR
    resources["internal/resources/{resource}"] --> store[internal/store]
    service[internal/service] --> store
    services[internal/services] --> store
    auth["internal/auth, auth/poolagent"] --> store
    sshd[internal/sshd] --> store
    router[internal/server] -. "store.New(write, read, WithKeyring, WithCurrentRead)" .-> store
    store --> db[(GORM write, read, and current-read handles)]
    store --> model[internal/model]
    store --> encryption[internal/encryption Keyring]
    store -- "which rows a transaction holds" --> lockorder[internal/lockorder]
    encryption -- "data keys (EncryptionKeys)" --> store
    store -- "binding expiry mark (MarkAtTx)" --> reconcile[internal/reconcile]
```

- Construct with `New(write, read, ...Option)`; a nil read handle falls back to
  the write handle. `internal/server` wires it, and `cmd/discobox-secret-dump`
  builds its own.
- `WithCurrentRead` adds a third handle, `database.DB.CurrentRead`, which sees
  every committed write without queueing on SQLite's one write connection.
  Every read of the store that `OnCurrentRead` returns uses it, and so does a
  sandbox read made with the `SandboxFromCurrentRead` option. `getCurrentRead`
  serves the reads that repeat while a client stays connected: the event log
  (`eventLogRead`) and child authority (`ChildAuthorityVersions`). Without
  `WithCurrentRead`, or inside a transaction, those reads use the write handle.
- Keep GORM types and query details inside this package.
- Scope resource queries by project/user/pool IDs as appropriate.
- Re-export the server-owned `apperrors` sentinels through package aliases.

## Transaction Rules

`Store.Transaction(ctx, fn(txStore, txDB))` runs `fn` in one write
transaction. `txStore` is a `Store` bound to the transaction; `txDB` is the raw
handle, passed on to `reconcile.Engine.MarkDirtyTx` so the dirty mark commits with
the intent that caused it.

```mermaid
sequenceDiagram
    participant Service
    participant Store
    participant Engine as reconcile.Engine
    participant DB

    Service->>Store: Transaction(fn(txStore, txDB))
    Store->>DB: txStore writes resource state (generation bump, intent)
    Service->>Engine: MarkDirtyTx(txDB, type, id)
    Engine->>DB: write dirty mark
    DB-->>Store: commit
```

Use a transaction only where two statements must commit together: intent plus
its dirty mark, a create plus its secret assignments, a delete plus its
cascades (`DeleteProject`, `DeleteSecret`, `DeleteSandbox`,
`DeleteHarnessConfig`), a state-report batch. A mutation that is a single
statement does not need one — except a write of a sandbox column its events
report (below), which commits with its event. Nothing is published on commit: a
waiting caller re-reads the rows rather than being told
([ADR 0081](../../../docs/adr/0081-project-events-are-not-persisted-and-the-wait-polls.md)).

Every transaction takes its row locks in one order, and `lockorder` checks
each statement against it. [REVIEW.md](REVIEW.md#lock-order) states the order,
the rules, and which call to start a transaction with.

```mermaid
flowchart TD
    fn["fn: locks and writes, top of the order down"] --> flush["reconcile marks that fn put off, by type and ID"]
    flush --> events["sandbox events: the counter, the event rows, sandbox_latest_events"]
    events --> commit
```

`lockorder` learns of locks from GORM callbacks that `lockorder.Watch` installs
on a write handle. `database.New` calls it. The store needs them in production,
because it asks `lockorder` which rows a transaction holds (`held` and
`settled` in `locks.go`). The answer decides whether a lock is taken again,
whether an operation starts again, and whether `LockProject`,
`DenySandboxOpenRequestsTx`, and `AttachSandboxHarnessConfig` answer that the
row does not exist. On a write handle without the callbacks, those calls fail for
rows that exist.

A running server records the rows of an `INSERT` and of a `SELECT ... FOR`
exactly. It reads the rows of an `UPDATE` or a `DELETE` from the statement
alone, so that the record costs no query, and it may not know all of them. A
test finds those rows by running the statement's conditions first. So a test
can find a mistake in the order that a running server misses.

`RestartingTransaction` runs its callback again when the sandboxes or the
harness configs that it affects moved while it took its locks. After 5 attempts
the caller gets a 503 and nothing is written.

### While an older server shares the database

A server below `model.ServerLevelLockOrder` finds a sandbox's latest event in
`sandboxes.event_seq` alone, and its inserts lock a parent through the foreign
key check alone. `SetOlderServers` tells the store whether one is live. The
service calls it at the beginning of `InitializeDefaults` and then on each check
of the servers' levels. `MergeSandboxReports` and `BackfillSandboxEvents` run
earlier, in `database.Migrate`, before the server can know. They always write
`event_seq`, as if an older server were live. While an older server is live, the
store does three things
([ADR 27-01-01-848](../../../docs/adr/27-01-01-848-a-sandboxs-latest-event-is-kept-outside-its-row-and-the-store-takes-locks-in-one-order.md) §6):

- Every event's number is also written to `event_seq`, and each call brings
  that column up to date for the sandboxes that are behind. The call never
  lowers the column, because an older server may have just recorded a newer
  event there.
- The locks that keep new rows out of a project, a pool, or a harness config
  are `FOR UPDATE`.
- The latest event is the larger of the two numbers. The store reads it that
  way whether or not an older server is live, because one may have written the
  column last.

## Sandbox Events

A sandbox's events ([ADR 26-10-29-316](../../../docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md),
with tags and the creator from [ADR 26-11-01-560](../../../docs/adr/26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md) §2)
are rows the store writes in the transaction of the change (`sandbox_events.go`):

- Every writer of a column an event reports notes the sandbox on its
  transaction's `sandboxEventBatch` (`sandboxChanged`, `sandboxDeleted`):
  `CreateSandbox`, `UpdateSandbox`, `ApplySandboxStateReports` (every row it
  writes), `UpdateSandboxAgentStatus`, `UpdateSandboxMeta`, `DeleteSandbox`,
  the `power_down` writers (`CancelSandboxWakeTx`,
  `CompleteSandboxSuspendTx`, `RecordSandboxPowerDownIfEpoch`; see the wake
  columns under Field Ownership), `RecordPoolRestart`, the
  `pool_restart` writer, and `RecordSandboxStall` and `ClearSandboxStall`,
  the stall columns' writers (`ApplySandboxStateReports` writes
  `power_operation`).
  One called outside a transaction opens one (`inSandboxTx`). A new writer of
  `desired_state`, `state`, `runtime_state`, `agent_facts`, `tags`,
  `meta_name`, `power_down`, `pool_restart`, the stall columns or
  `power_operation` must do the same. An event's `name` is
  `Sandbox.ListedName` of the row (its meta name, else its primary terminal's
  window title, else its handle; [ADR 26-12-01-572](../../../docs/adr/26-12-01-572-an-event-names-a-box-as-its-listing-does.md)),
  and its `handle` the `name` column, so a rename or a retitle that changes
  the name is an update and one a given name hides is not. `parent_sandbox_id` is projected and written by adoption, release
  and purge cleanup. `created_by_sandbox_id` is projected too, and written only at
  create. `protected` is projected, and written at create and by
  `SetSandboxProtected`, which notes the sandbox only when the value changes. `displayState` is `Sandbox.DisplayState` of the row, so its error
  and generations are read for it, and `UpdateSandbox`, their writer, notes
  them. Events also carry optional `errorMessage` (ADR 26-11-07-519): message
  appearance, replacement and clearing produce updates with otherwise identical
  state. Absence clears the previous snapshot's message. `powerDownReason` is
  `Sandbox.CurrentPowerDown`: the recorded power-down, only while the sandbox
  is present and stopping, stopped or suspended. `poolRestart` is
  `Sandbox.CurrentPoolRestart`: the recorded pool restart, only while the
  sandbox is present and stopping, stopped or suspended. `oomKill` is
  `Sandbox.LastOOMKill`, read from `agent_facts` running or not (ADR
  26-12-01-242 §3), its box limit's size from `size_memory_bytes`.
  `powerOperation` is `Sandbox.CurrentPowerOperation`: the pool's record's
  kind, outcome and message, short of the archive intent, so a change of
  its step or last-movement time makes no event (ADR 26-12-12-853 §5). The
  `errorMessage` reads the stall columns through `RuntimeMessage`. Startup backfill appends
  current snapshots where old JSON lacks the recorded message, retaining history
  and sequence numbers.
- An event also carries what raises a console band on the sandbox
  ([ADR 26-12-02-358](../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)):
  its pending approval requests of every inbox kind (`approvals`) and the
  refusals shown on it (`rejections`). Both live in their own tables, so their writers note the sandboxes they move
  (`sandbox_attention.go`): filing a request or closing one notes the sandbox
  that asked (`attentionChanged`; `DenySandboxOpenRequestsTx` also notes the
  requesters of adoptions naming the archived child); a new refusal, one
  moving to another sandbox and a cleared one note every sandbox it shows on
  (`noteRejectionsTx`: each sandbox on a harness config that owns the
  secret, else the one that last hit it). A config owns a secret that its
  use binding holds at a variable the config declares. A config also owns
  the secret of a sign-in that names it (ADR 26-12-18-506 §4). A refusal seen
  again where it was notes nothing. When a binding or a sign-in changes which
  configs own a secret, the store does not follow the change and notes no
  sandbox. The pass over the reports corrects those sandboxes' events within
  about a minute (Sandbox Reports, below). Owners and refusal are derived once, here
  (`SecretHarnessOwners`, `rejectionShownOn`), and only on a sandbox whose
  desired state is present. A refusal aged out is cleared, and noted, by the
  secrets resource's expiry sweep (`ClearSecretRejectionsSeenBefore`).
- A writer locks every sandbox that it notes, together with those that it
  writes, before it writes any. Recording then takes no lock on a sandbox.
  `DenySandboxOpenRequestsTx` and `clearSandboxChildrenTx` lock the adoption
  requesters that they note together with the archived or purged sandbox.
- Each snapshot carries the listing's creation time, primary source, origin,
  given name and description, and compact pool and harness references
  ([ADR 26-12-07-186](../../../docs/adr/26-12-07-186-sandbox-events-carry-a-listing-projection.md)).
  A create, and a change of pool or harness config, lock the pool and the
  harness configs `FOR SHARE` first. They wait for a rename, so the sandbox's
  latest event has the new name. A report that changes a sandbox locks its report row and then the sandbox,
  and reads the names without a lock. A rename that follows such a report waits for
  the sandbox and then records it with the new name.
- `Store.Transaction` records the batch just before the outermost transaction
  commits. Each noted sandbox is projected from the row as committed
  (`sandboxEventData`) and compared with its latest event, so a write that moved
  nothing reported — a restamp, a rolled-back savepoint — records
  nothing. Their latest
  events are read in one statement, and their approvals and refusals in one query a table
  (`loadSandboxAttention`), whatever the batch's size. A sandbox noted only by
  `UpdateSandboxAgentStatus` (`sandboxStatusChanged`) takes its approvals and
  refusals from its latest event instead. A report that changes nothing the
  server acts on notes no sandbox, so nothing is compared for it.
- The projection gaining a field leaves every latest event without it.
  `BackfillSandboxEvents`, on every start, compares each sandbox with its
  latest event and records an update for the ones that differ, so a stream
  opened with no cursor shows the new field; once all match it writes
  nothing. The pass over the reports makes the same comparison every minute
  (`correctSandboxEvents`). It reads without locks, and locks only the
  sandboxes that do not match.
- `Seq` comes from `SandboxEventLog.Head`, advanced in the same transaction.
  Its row lock is held to commit, which makes `Seq` order commit order on
  Postgres; it is taken last, after every other lock the transaction holds, so
  it cannot deadlock against a writer holding a sandbox row.
- The number of a sandbox's latest event is its row in
  `sandbox_latest_events`, which has no foreign key. Kept in the sandbox's own
  row, it made a second write of that row, and PostgreSQL then locked the
  sandbox's project, pool, and harness config to check its foreign keys. The
  recorder alone writes the table, and deletes the row with the sandbox. An
  older server's delete leaves the row, so a row counts only while its sandbox
  exists, and the prune deletes the others.
- Retention (`PruneSandboxEvents`) removes events older than its cutoff that
  are no sandbox's latest, and moves `PrunedThrough` past them in the same
  transaction. A stream reads the events after its cursor and then the
  watermark, so a prune between the two is seen.
- `ListLatestSandboxEvents` is the project's current state in one statement:
  each live sandbox's latest event and each deletion after the head the caller
  read first.
- A stream's reads of the log and its position (`GetSandboxEventPosition`,
  `ListSandboxEventsAfter`, `ListLatestSandboxEvents`) are made on the
  current-read handle (`eventLogRead`), never a read replica, so a page and the
  head it moves to see one order of commits.

## Conditional Writes

- `WithGeneration` / `WithPoolGeneration` (and `UpdatePoolWithGeneration`)
  guard reads and writes on the resource generation; a write that matches no
  row returns `ErrGenerationConflict`.
- `UpdateSecretValueIfUnchanged` (guarded on the secret's `revision`) and
  `UpdateSecretRequestIfPending` (guarded on status) return
  `ErrGenerationConflict` the same way.
- A secret's `revision` advances in SQL on every write that moves `updated_at`
  (`UpdateSecret`, `UpdateSecretValueIfUnchanged`), and so does a binding's
  (`UpdateSecretBinding`), which marks the grants a pool holds. So does a
  provider instance's, on every write that changes what it resolves to
  (`saveSandboxProviderInstance`, and the migrations' column updates; not a
  key rotation's re-seal of the same values): it is the version the servers
  sharing a database poll for an instance another changed. Checks compare it, never a timestamp: a coarse clock (Windows)
  stamps two writes in one tick alike.
- A binding's events carry a per-history `seq` beside their clock time `at`,
  and listings order by `at`, then `seq`: one binding's history stays in order
  when a coarse clock stamps two of its changes alike. A history includes the
  rebounds that replaced the binding, so an event's `seq` follows the last of
  every history it joins (a rebound's, both bindings'). Events of unrelated
  bindings in one tick (a cascade) have no order beyond a stable one.

## Field Ownership on Whole-Row Writes

A resource whose status has more than one writer must not be saved by writing
every column from an in-memory copy. The copy was read before whatever the
caller just did, and a concurrent writer's update lands in that window — so the
save silently replays a stale value.

- `Store.UpdateSandbox` omits `observedSandboxColumns` (runtime state,
  provisioning progress, what the box was made from, and the power operation
  the pool reports); only `ApplySandboxStateReports` and
  `ApplySandboxProgressReports` write them. It also omits what an agent status
  report writes, `agent_facts` among them. See
  [`resources/sandboxes/DESIGN.md`](../resources/sandboxes/DESIGN.md) for who
  owns what and
  [ADR 0034](../../../docs/adr/0034-sandbox-state-and-runtime-state-are-separate-fields.md)
  for the incident. It omits `sandboxMetaColumns` (ADR 0136's meta copy) and
  `sandboxPlatformColumns` too, for the same reason: the sandbox's platform is
  written by the insert and by placement (`SchedulablePoolForSandbox`), which
  runs inside the reconciler's provider call, and the reconciler then saves the
  row it loaded before that call. And `sandboxSkillColumns` (`skill_names`):
  the names of the skills a sandbox was created with, written by the insert
  alone (ADR 26-10-09-395).
- `UpdateSandbox` omits `protected`. A person clears protection while a
  reconcile holds a copy of the row, and a save of that copy would protect
  the box again. Only the insert and `SetSandboxProtected` write the column.
  `SetSandboxProtected` locks the sandbox row before it reads the desired
  state. An archive or a delete takes the same row lock first
  (`DenySandboxOpenRequestsTx`), so of a protect and an archive that run at
  the same time, the later one sees the earlier one's write
  ([ADR 26-12-21-993](../../../docs/adr/26-12-21-993-a-protected-box-is-archived-by-no-one-until-a-person-clears-it.md)
  §§1, 4).
- `UpdateSandbox` omits `pin_refresh`. Digest sweeps mark healthy stopped
  sandboxes stale, locked state reports make a check due on a live-to-stopped
  transition, and upgrade admission clears the marker. The additive column
  defaults to empty for existing rows. Power instruction replies write rotated
  credentials through `UpdateSandboxSecretState`, which updates only the sealed
  state and cannot overwrite a concurrent re-pin.
- A sandbox's create-time skills are a row of `sandbox_skills`, not a column
  of `sandboxes` (ADR 26-12-02-624 §1): SQLite rewrites a whole record that
  changes size, overflow pages included, and a sandbox's row is written on
  every change of its state. `CreateSandbox` inserts the row in its transaction, only for
  a sandbox with skills, and `DeleteSandbox` deletes it in its own. Sandbox
  reads return `skill_names`. Reconciliation and export request the bodies
  with `GetSandbox(..., WithSandboxSkills())`; the store queries
  `sandbox_skills` only when that option is set and the sandbox has names.
  The reconciler includes the bodies in the delivered spec and its fingerprint.
- State report transactions lock the watermarks they cover and then the
  sandboxes they change (Sandbox Reports, below). They read only the state and
  power-down fields they need. Deltas select the reported
  IDs in the authenticated pool. Complete reports also inspect omitted rows
  to detect missing runtimes and clear archived observations. Progress,
  resource accounting and the last known started-from value stay in place
  unless their owning report supplies a new value.
- A state report's `powerOperations` list (ADR 26-12-12-853 §5) writes
  `power_operation` and its own watermark (the `power_operation_*` columns of
  `sandbox_state_watermarks`, `acceptPowerOperationReport`) and nothing else: no runtime state, no
  failure, nothing handed to the reconciler. A delta covers the union of both
  lists' sandboxes. A complete sync covers
  every row of the pool, clearing a record it omits, and stamps the
  watermark whether or not the record moved. An archived box is skipped; the
  put-down of its observation clears its record. Each sandbox
  that changes gets one write, with its state and its record
  (`stateReportDecision`). Its event carries the record's
  kind, outcome and message only.
  The server takes the list one release before any agent sends it
  (`server/DESIGN.md` "Several Servers on One Database").
- The reconciler's stall (`stall_generation`, `stalled_since`, `stall_error`,
  `sandboxStallColumns`) is written only by `RecordSandboxStall`, which keeps
  a generation's first stall and its latest message, keyed on the generation
  alone, and cleared by `ClearSandboxStall`. `UpdateSandbox` omits them.
  Every landing and settle bumps `stall_epoch` through `ClearSandboxStall`,
  stalled or not, and `RecordSandboxStall` records nothing from a copy of the
  row whose epoch is older. So a stall answered to a reconcile that lost a
  race never outlives the one that landed, a rebuild of an observed
  generation included. A server of the release before this column writes no
  epoch, so a generation it converges keeps a stall a newer server recorded.
  Readers go through `model.Sandbox.CurrentStall`, which needs no writer to
  have cleared them.
- A sandbox's model tokens are stored in `sandbox_model_usage_totals`, one
  narrow row per sandbox, which holds the document the API serves. Only
  `RecordSandboxModelUsage` writes it. The document is the sum of the
  sandbox's `sandbox_model_usages` rows, with the task the pool last reported.
  Every report writes the total, because the total holds the time of the
  latest report. A report writes a `sandbox_model_usages` row only when its
  counts moved. A report that leaves no series and no task writes a total with neither,
  which the API serves as no usage.
- A usage report never writes the `sandboxes` row. It locks the sandbox's
  total, which puts the reports of one sandbox in order. The sandbox's first
  usage has no total to lock, so that report locks the `sandboxes` row and
  then inserts the total. `DeleteSandbox` locks the sandbox, deletes the
  total, and then deletes the rows it sums. A report that races the delete
  therefore leaves no rows behind and cannot deadlock with it. A report that
  counts nothing, for a sandbox with no usage, takes no lock.
- `model.Sandbox` does not hold the usage. `services.SandboxToAPI` takes it as
  an argument, so a new route that serves a sandbox does not compile until it
  passes one. A listing reads the usage of all its sandboxes with one query
  (`SandboxModelUsageTotals`).
- The egress level of a sandbox, a project, and a harness config
  (`egressColumn`, ADR 26-10-01-032) is written by create and by its own
  setter alone — `SetSandboxEgress`, `SetProjectEgress`,
  `SetHarnessConfigEgress` — and `UpdateSandbox` (`sandboxEgressColumns`),
  `UpsertProject` and `UpdateHarnessConfig` omit it. A level change moves no
  generation, so a writer that loaded the row before it would otherwise save
  the old level back, and the next egress push would deliver it. `UpdatePool`
  names its columns and writes the pool's level for the person's own update;
  `SetPoolEgress` is the copy's.
- A sandbox's scheduled start (`wake_at`), the power-down it asked for
  (`power_down`: why and when) and their guard (`wake_epoch`, ADR 26-10-16-337
  §6) have two writers — the power reconcile sets and claims the wake, every
  outside power instruction cancels it — so `UpdateSandbox` omits them
  (`sandboxWakeColumns`) and only `CancelSandboxWakeTx`,
  `CompleteSandboxSuspendTx` and `RecordSandboxPowerDownIfEpoch` write them.
  The last writes only on the epoch its caller read, which every cancellation
  moves. `ApplySandboxStateReports` clears `power_down` too, on a transition
  to `starting` or `running` alone: it is recorded while the row still reads
  `running`, and a restamp of that is not the sandbox coming back.
- A sandbox's last failed removal (`delete_error`, `delete_error_at`, ADR
  26-12-05-146) is written by `RecordSandboxDeleteError` alone, only while
  its desired state is `deleted`, and `UpdateSandbox` omits it
  (`sandboxDeleteErrorColumns`): the reconcile that failed holds a copy read
  before it wrote.
- A sandbox's `pool_restart`, the pool restart that stopped it
  ([ADR 26-12-02-200](../../../docs/adr/26-12-02-200-a-pool-restart-that-stops-boxes-is-recorded-and-each-box-says-why-it-stopped.md)
  §3), is written by `RecordPoolRestart` alone, with the pool's
  `last_restart`, so `UpdateSandbox` omits it (`sandboxPoolRestartColumn`).
  `ApplySandboxStateReports` clears it on a report that observes the box
  `running` and is a transition or was made at or after the restart began:
  the restart is recorded when the repair returns, which can be after the
  new agent already reported the box running again.
- A sandbox's wait for a pool coming back (`pool_wait_since`,
  `pool_wait_generation`, #2281) is written by `RecordSandboxPoolWait` alone,
  once per generation and cleared when a create lands, and `UpdateSandbox`
  omits it: the reconcile retrying the create holds a copy read before it
  wrote, and a save of that copy would restart the wait's 30-minute cap.
- A sandbox's `stopped_before_run`, a stop made before its first create
  converged (#2734), is written by `SetSandboxStoppedBeforeRunTx` alone, and
  `UpdateSandbox` omits it. The reconcile retrying the create may hold a copy
  of the row read before the stop, and saving that copy would erase the stop.
- A sandbox's `event_seq` is for older servers (above). The event recorder and
  `SetOlderServers` alone write it, and `UpdateSandbox` omits it
  (`sandboxEventSeqColumn`): a row saved back from a copy read before an event
  would point it at an older one.
- Agent telemetry is written as narrow column updates, never a row `Save`.
  A sandbox's goes to its report tables (Sandbox Reports, below):
  `UpdateSandboxAgentStatus`, `UpdateSandboxResources`,
  `RecordPoolProvisionProgress`, `RecordPoolResources`.
- `RecordHostMemoryPressure` is the one writer of a pool's
  `host_memory_pressure`: one narrow update over every pool of the providers
  that run their VM on the server's machine, writing only rows whose value
  differs, and leaving `updated_at` alone (ADR 26-12-02-595 §2).
- Pool status ownership is split between the pool's maker (`EnrollPool`, its
  key alone; `RecordPoolHost`, the provider's runtime state, host
  credential and pool machine size alone, while its reconcile still runs, with no generation
  guard, so new intent is written without them:
  `UpdatePoolIntentWithGeneration`), the agent (`UpdatePoolStatus`), the reconciler, and
  `RecordPoolRestart` (`last_restart` alone, which `UpdatePoolWithGeneration` and the intent
  writer leave out). `apply_failure` is the reconciler's alone: `UpdatePoolWithGeneration`
  writes it and the intent writer leaves it out; see
  [`resources/pools/DESIGN.md`](../resources/pools/DESIGN.md).

When a new field gains a second writer, narrow the write rather than relying on
callers to be careful.

`HarnessConfig.BoundSecrets` is the other way round: no writer at all. It is a
read-only, unmigrated field that `withBoundSecrets` counts from the bindings on
every read that returns a harness config, the `HarnessConfig` a sandbox preloads
included. A new read of either must apply it, or it reports a harness with
credentials as having none.

## Resource Scope

Every resource query must use the store-owned GORM handles rather than opening or
resolving databases itself. Project-owned resources should filter by `project_id`;
user-owned resources should
filter by `user_id`. Peers and `server_state` rows are server-wide and carry no
project scope. `*ByID` lookups (`GetPoolByID`, `GetSandboxByID`,
`GetHarnessConfigByID`) skip project scope and are for trusted control-plane
paths that hold only an ID (agent auth, reconcile dirty IDs).

Lookups by ID go through `firstByID`, which also resolves a unique prefix of a
generated ID; a non-unique prefix is `ErrNotFound`.

Pool deletion guards depend on sandbox assignment checks. `CountSandboxesForPool`
counts every `sandboxes` row with that `pool_id`, and the pool service and
reconciler treat that count as the authoritative stateful assignment; do not infer
emptiness from pool health, driver drift detection, or runtime state.
`DeletePool` itself only removes the row.

Deletes are real row deletes, not tombstones; `hard_delete_test.go` guards
against `gorm.DeletedAt` reappearing on a model.

Do not add database-routing or request-context identity assumptions to store
methods. Pass the resource boundary explicitly through method parameters or use
IDs already carried by persisted rows.

## Secret Sealing

With `WithKeyring`, the store seals secret material on write with the
project's own data key (ADR 26-11-02-902) and opens it only on request:
`secrets.encrypted_value` (`OpenSecretValue`), `sandboxes.secret_state`
(`OpenSandboxSecretState`) and
`sandbox_provider_instances.encrypted_config` (`OpenSandboxProviderSecrets`). Each value is
bound to its `encryption.Field`. Reads also accept a value stored unsealed or
sealed by an earlier release; a write seals it again. Deleting secrets
(directly, with an anonymous sandbox assignment, or with the project) nulls
`encrypted_value` before removing the row.

- Data keys live in `encryption_keys`, through `EncryptionKeys`, the
  keyring's key store. A transaction-bound store hands the keyring its
  transaction in the context (`keyContext`): SQLite has one write connection,
  and a key read outside the transaction that seals would wait on it forever.
- A project gets its data key when it is made (`CreateProject`), outside any
  transaction, so no key is lost to a rollback while the keyring has it
  cached. `DeleteProject` destroys the project's keys with it.
- `PrepareEncryption` runs at startup, before anything is served: it rewraps
  data keys left on a previous provider or retired key, gives every project
  and the `server` scope its key, and re-seals in batches every value not
  sealed in the current format. A value it cannot open stops the start.
- `CheckSealed` opens, writing nothing, every value of the columns
  `PrepareEncryption` covers, and counts those stored sealed apart from those
  stored in the clear. The move to PostgreSQL runs it on the copy before
  committing (ADR 26-12-09-704 §4); the server's keys in `server_state` are
  checked there by their owners. It lists a column's keys before opening any
  value, since the keyring reads data keys on the same database.

A provider instance's `encrypted_config` is a JSON object of the fields its
definition types `secret` (ADR 26-10-31-694). The caller puts them there in the
clear (`SetSandboxProviderSecrets`), and create and update seal it, bound to
the row's project and ID, so a copy is opened and created again rather than
carried as bytes. `SealProviderCredentials` runs at every start, before any
provider resolves: it moves what an older server kept in `config` in the
clear, from a list of type and key fixed in the migration rather than read
from the definitions, and resolves an environment reference once.
`MigrateVMProviders` (`vmproviders.go`) runs right after it, once per row
still typed `vm` (ADR 26-11-11-080 §8): a row of a linked driver takes the
driver's type, its sealed `apiKey` becomes the driver's secret
(`driver.apiKey`), sealed to sealed, and a clear one is sealed then; the
endpoints the server's environment gave the old driver are written into its
`driver` fields and named in `carried_endpoints`, a server-held column no
request writes, which marks them the operator's. Any other `vm` row is
disabled and kept. Every row it moves loses `deliverProviderKey`, and so,
on every start, does a row already of a linked driver's type that still has
it (`dropDeliverProviderKey`, §9): the provider's key is never placed on a
pool's machine. A row without it is not written.

## Error Contract

`ErrNotFound` and `ErrGenerationConflict` alias server-owned `apperrors`
sentinels so store callers can compare errors through this package without
depending on implementation details. `ErrInUse` is store-owned: a delete
refused because a live resource still references the target
(`DeleteHarnessConfig` with sandboxes on it).
`ErrSandboxNameTaken` is store-owned: `CreateSandbox` refused by
`idx_sandbox_project_name` because another sandbox in the project holds the
handle. The sandbox service checks a name first, so the index decides only a
race between two creates, or a drawn handle that is taken. `ErrPoolNameTaken` is
store-owned: `CreatePool` or `UpdatePool` refused by `idx_pool_project_name`.
The pool service checks no name first, so this error is every answer to a
taken pool name, two concurrent creates included.
`ErrProviderManaged` is store-owned. `DeleteSandboxProviderInstance` returns
it when the provider is managed by the other side than the caller named. The
providers service answers it with a 409.
`ErrHarnessConfigNameTaken` is store-owned: `CreateHarnessConfig` or
`UpdateHarnessConfig` refused by `idx_harness_config_project_name`. The harness
config service checks no name first either.
`ErrSandboxReportsMoved` is store-owned. `ApplySandboxStateReports` returns it
when a sandbox's reports moved to their own tables during the transaction. The
caller ends the transaction, calls `MoveReportedSandboxes`, and runs the whole
transaction again.
`errLocksMoved` is store-owned, and `LocksMoved` reports it. It means that the
sandboxes or harness configs that an operation affects are no longer the ones it
locked, and that the transaction wrote nothing. Only the operation that opened
the transaction starts it again, with `RestartingTransaction`. Code inside the
transaction returns the error as it is. After the last attempt the caller gets
it as a 503. It is never a 409, which the console and the CLI read as another
writer's answer
([ADR 27-01-01-848](../../../docs/adr/27-01-01-848-a-sandboxs-latest-event-is-kept-outside-its-row-and-the-store-takes-locks-in-one-order.md) §3).

Map database-specific not-found errors to `ErrNotFound` at the store boundary
(`mapNotFound`). Use `ErrGenerationConflict` when a generation-guarded or
otherwise conditional read or write proves the request is stale.

`gormdb.IsUniqueViolation` (in `discobox-ai/x`) is the one place a unique
index's refusal is recognised, by each driver's error code: Postgres's
SQLSTATE and constraint name, SQLite's result code, and Turso's constraint
error, then the columns their message names. The store passes it the index,
its table and its columns, and maps a refusal to its own error.

## File Organization

Keep files split by resource area:

| File area | Responsibility |
| --- | --- |
| `store.go` | `Store`, `New`, `WithKeyring`, handle resolution, error aliases. |
| `encryption.go`, `encryption_keys.go` | `PrepareEncryption`, the startup rewrap and re-seal; `CheckSealed`, the read-only check that every sealed value opens; `EncryptionKeys`, the keyring's store of wrapped data keys. |
| `transactions.go` | `Store.Transaction`. |
| `locks.go`, `secret_locks.go` | The calls that take row locks in the store's order, and `RestartingTransaction`. |
| `older_servers.go` | `SetOlderServers`: what the store does while a server from before the lock order shares the database. |
| `lockrace/` | The test helper that races two operations on PostgreSQL at each lock they take, and the races of operations that span services. |
| `id_lookup.go` | `firstByID`: exact or unique-prefix ID lookup. |
| `projects.go`, `users.go` | Projects, members, per-user defaults, users, project user keys. |
| `harness_configs.go` | Harness configs. |
| `sandboxes.go` | Sandbox desired-state persistence, reconcile scans, archive expiry. |
| `sandbox_reports.go` | The agent status, resource, and meta writers, the reads of the report tables (`SandboxReports`), and the rows' insert, lock, and delete with their sandbox. |
| `sandbox_reports_move.go` | The sandboxes whose reports are still columns of `sandboxes`: their writes, the move, the merge of what an older server wrote, and the pass (`SettleSandboxReports`). |
| `sandbox_blocked_wake.go` | Whether any request a sandbox made was answered since a time, across the four request tables, for the power reconcile's wake of a sandbox down for `blocked` (ADR 26-12-02-054 §4). A trust request is dated by its `updated_at`: only the writes that settle one set it. |
| `sandbox_state_reports.go` | Pool-agent state and provisioning-progress reports (the observed columns' only writer), what each box was made from (`started_from`) among them. |
| `sandbox_events.go` | Sandbox events: the per-transaction batch and its recording, the stream's reads, retention, `ReclaimFreePages`, which its reconciler calls after a prune that removed anything and which `WithReclaim` gives the store (ADR 26-12-21-349 §4), and the backfill `database.Migrate` runs. |
| `providers.go` | Provider instance persistence. `LockProject` holds the project's row, which the configuration file's apply holds to write its providers. `ConfigManagedProviderNamed` reads, under that lock, whether the file keeps a provider of a name; the providers service refuses an API create or rename onto it (ADR 26-12-21-261 §6). The store itself refuses no name. |
| `configured_projects.go` | `ResolveConfiguredProjects`, the one owner of the configuration file's project handle rule (ADR 26-10-17-271 §2): the projects the file names by ID, the default project, and those still holding what the file kept. The gateways and providers applies both call it. |
| `vmproviders.go` | The upgrade of each retired `vm` provider row to its driver's type, and the drop of `deliverProviderKey` from every linked driver's row (`MigrateVMProviders`). |
| `pools.go` | Pool persistence: CRUD, enrollment (the key a pool's maker read from its box) and heartbeats (the first registers it), telemetry, the schedulable-pool placement gate, and pool-scoped sandbox counts. |
| `secrets.go` | Secrets (sealed values), secret requests and refresh requests. |
| `secret_bindings.go`, `effective_bindings.go` | Bindings with their events and cascades, and what applies at a target (narrowest per variable, unless a harness config's sign-in applies there: then the sign-in). |
| `sandbox_secrets.go` | Sandbox secret assignments: every binding is injected into its sandbox. |
| `egress.go` | A sandbox's effective egress policy, merged from its four levels (`EffectiveSandboxEgress`), the same merge without the sandbox's own level for provisioning on no sandbox's behalf (`ProvisionEgress`), and the setters that alone write a level (ADR 26-10-01-032). |
| `project_skills_sources.go` | A project's skills sources, in the order added (`position`, one past the last, not the creation time, which a coarse clock shares between two adds); an add holds the project's row for update and refuses a repeat or a second ref of one repository in the same transaction (ADR 26-10-14-894). |
| `project_gateways.go` | A project's gateways, by name; a put replaces one in place and holds the project's row for update while it refuses a second gateway with the same match (ADR 26-10-16-470), or a change to one the configuration file keeps; `ConvergeConfiguredGateways` makes a project's config-managed gateways the file's under the same lock (ADR 26-10-17-271). |
| `ssh_keys.go` | Project SSH keys. |
| `peers.go` | Enrolled peers, looked up by ID or validated prefix. |
| `server_state.go` | Server-wide key/value markers (e.g. one-time seeding). |

## Pool Health Freshness

`BeginPoolHealthChecks` stamps all pools before service workers start, leaving
identity, registration, lifecycle, and agent observations intact. Only a new
`UpdatePoolStatus` stamps `StatusReportedAt`. Generation-guarded pool updates
write lifecycle and runtime fields only; metadata updates write the editable
manifest only. Neither can overwrite a newer heartbeat, registration, or
telemetry report.
Placement uses `Pool.IsReady`, not a persisted lifecycle verdict. API projections
use the same health derivation; see [pools](../resources/pools/DESIGN.md).

## Harness configuration revisions

`UpdateHarnessConfig` compares the caller's `Revision`, advances it on success,
and returns `ErrGenerationConflict` on a stale snapshot; it never inserts a row
as a fallback. It never writes `configured_files` or `configured_secret_ids`,
the columns that save-back wrote. Only `UpdateHarnessConfigSavedData` writes
those columns, under the same revision check. It has two callers. One is the
server job that moves what save-back saved into each config's file overrides
and bound secrets. The other is a project copy of a config that the job has
not reached yet (ADR 26-12-18-506 §3). `ListEveryHarnessConfig` reads every
project's configs for that job.

## Parent changes

`adoptions.go` owns parent writes and adoption-request persistence. Filing,
approval, release and purge cleanup take the project's row lock before sandbox
locks, which are taken in ID order. This serializes ancestor walks against every
parent change. Requests remain after purge as audit records, closed if still
open ([A sandbox's open requests](#a-sandboxs-open-requests)). `UpdateSandbox`
omits both parent and creator; create starts with the creator as parent.
The secret request owner filter reads `parent_sandbox_id`.

## Credential route lists

`RouteLists` includes the secret's persisted `RouteConstraints` between its
original routes and binding/parent restrictions. These lists are enforced
together on resolve and in pool publication; no flattening or union is safe.
`SourcedRouteLists` is the same lists with whose each is, for telling a
sandbox what it is held to. `RouteLists` is built from it, so the two agree.
`StrandedPlaceBindings` reads, in a secret write's transaction, the live
bindings whose body or message places that write left no list allowing, for the writer to
refuse or remove.

## Successful suspend receipts

`CompleteSandboxSuspendTx` locks the sandbox, inserts one
`SandboxSuspendReceipt` per successful suspend request, and cancels its wake
only for a newly inserted receipt whose dispatch epoch is still current.
A delayed first completion cannot cancel a newer outside instruction. The caller marks the power reconcile dirty
in that same transaction. The additive receipt-table migration changes no
existing state; purge removes receipts with their sandbox. These are delivery
receipts for instructions, never desired power state.

## Child stream authority

`WithPrimaryRead` selects the primary for live authorization, including inherited
egress. `ChildAuthorityVersions` reads durable notifications for many callers and
targets in one pair of queries, each with its project/pool/config dependencies,
ordered deterministically. `ChildAuthorityVersion` is the same for one.
Read streams omit egress versions; write streams include them.
Both read the current-read handle, never a replica. The database owns notification triggers; the sandboxes
service owns registration, revalidation and cancellation of transport bodies.

## Harness bundle relationships

Harness bundle relationships use nullable indexed `harness_configs.extends_id`.
Existing rows remain standalone. `HarnessConfigsTransaction` takes a
`NO KEY UPDATE` lock on the project row before reading parent snapshots,
serializing publication, conversion, child creation and deletion. Deletion refuses dependent variants before any
mutation. Revisions fence concurrent personal edits during snapshot publication.

## Credential handoff locks

Handoff locked reads live here (`LockHandoffSandboxes`,
`LockHandoffDelegations`), while the secrets service decides authorization and
route containment. A handoff locks the secret before the delegation. Revocation
locks the secret, and then each parent binding before it lists the children. An
insert that wins the lock is therefore included in the deletion, and every child
is marked dirty. The service refreshes its clock after these potentially
blocking reads.

## Secret row locks

Every writer that decides from a secret what it writes reads the row locked
in its own transaction. `LockSecrets` is for a write of the secret, such as a
person's route or allow-raw edit, and locks it `FOR UPDATE`. `LockBindings` is
for a write of bindings on one target, such as a person's binding, an approval,
or a discobox's handoff, and locks the secret `FOR NO KEY UPDATE`. An edit and a
binding write therefore run one after the other, and the second sees what the
first wrote (#1171). Two bindings of one secret also wait for each other.

## End of provisioning

`provisioning_ended` says that a sandbox's first create has ended. Only
`EndSandboxProvisioning` writes it, and `UpdateSandbox` omits it, so a stale
copy of the row cannot unset it. The update matches only a row that is not
marked yet, so exactly one caller learns that it ended the first create.

## Upgrade provenance

Whole-row sandbox writes omit `upgrade_generation` and
`last_successful_create`, including generation-guarded writes. Upgrade intent
records its marker in the intent transaction; successful reconciliation and
legacy success capture use a monotonic success writer. Additive zero defaults
give old rows no wait entitlement until normal upgrade admission proves it.

## API access requests

`api_access.go` serializes filing and decisions under the project lock, with
request and sandbox rows locked before writes. Filing returns the existing
pending request unchanged. Approval rechecks sandbox existence and lifecycle,
then sets `discobox_api` and records the person's decision in one transaction.
Denial changes no setting. Records are retained with consent history and
deleted only with their project.

## A sandbox's open requests

Archiving or deleting a sandbox closes its open secret, host trust, API access
and adoption requests (as requester or as child) as denied by system, in the same
transaction (`DenySandboxOpenRequestsTx`, run by the intent before it writes
the sandbox row, and by purge): its runtime is gone, so nothing would read an
answer. It locks the project, then the sandbox row, before any request row:
filing every kind, and deciding an API access or adoption request, take the
project lock first, and a person's secret approval locks the sandbox before it
writes the request. Every kind is filed under the project lock and refused for
a sandbox archived, being deleted or gone, so none is filed after it.

## Pool outbound intent

Pool outbound intent is sealed as `encryption.PoolProxyIntent(projectID,poolID)`;
`OpenPoolProxy` and `SetPoolProxy` never expose that private column through JSON.
Credential writes require encryption configuration. Intent replacement/removal
runs in the same store transaction as the pool generation and dirty mark.

## Initial bootstrap persistence

`RecordPoolBootstrap` locks the pool and fences reports by attempt and target
generation, writing only `bootstrap`. New pending pools initialize the document
in `Pool.BeforeCreate`; additive migration leaves legacy documents NULL.
`ReplacePoolBootstrap` is the only other writer: under the same lock it swaps
an ended attempt of a never-registered pool for its successor, fenced on the
attempt the caller read and the pool's generation (ADR 26-11-09-593 §1). It
never creates a document for a legacy row.
Enrollment and heartbeat writers read locked rows; manifest/lifecycle writers
omit evidence. Control-plane bootstrap reads use the primary so stale replica
observations cannot extend or revive an attempt.

`HasVerifiedBundle` and `RecordVerifiedBundle` persist successful bundle whiteout checks. Inserts are idempotent; failures and partial checks never create a verdict.

## Sandbox Reports

A pool agent reports on each sandbox's resources every 30 seconds and its state
every 60 seconds, and sends its agent status when the status changes, or every 10 minutes. Each kind of
report has a table of its own, with one row per sandbox and no secondary index
([ADR 26-12-31-025](../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)).

| Table | The report that writes it |
| --- | --- |
| `sandbox_agent_reports` | `UpdateSandboxAgentStatus` |
| `sandbox_resource_reports` | `UpdateSandboxResources` |
| `sandbox_state_watermarks` | `ApplySandboxStateReports` |

Three other transactions write the tables. `CreateSandbox` and the move insert
a sandbox's three rows. The merge updates them with all three locked, and then
locks the sandbox.

- **A report that changes nothing writes its report row only.** It neither
  writes nor locks the `sandboxes` row. An agent status report compares itself
  with `agent_facts` (`model.SandboxAgentFacts`), the name, description, and
  tags, and the reachability columns, which it reads without a lock.
- **A state report locks the watermarks it covers**, in ID order, and reads the
  sandboxes without a lock. It locks only the sandboxes it would change, in ID
  order, reads them again, and decides again from that read.
- **Lock order.** The report rows come before the `sandboxes` row in the order
  that [REVIEW.md](REVIEW.md) states. A transaction that needs all of a
  sandbox's report rows uses `lockSandboxReportsTx`.
- **Reads.** `SandboxReports` loads the reports of any number of sandboxes in
  a fixed number of queries. Only code that serves a sandbox through the API
  loads them. Everything else reads `agent_facts`.
- **Times with two homes.** The sandbox's last activity is the later of
  `sandboxes.last_active_at` and the report's `last_active_at`. The time its
  name was last observed is the later of the two `meta_observed_at`.

### Reports from before the tables

A server of a release below `model.ServerLevelSandboxReports` keeps the
reports in columns of `sandboxes` (`model.SandboxReportColumns`).

- A sandbox's reports have moved when its report rows exist. Nothing else
  records it.
- While an older server is live, a sandbox that has not moved is written and
  read through the old columns, and its facts are computed from `agent_status`
  on each read (`loadUnmovedFacts`).
- Once no older server is live, the sandbox's next report or the next pass
  moves it, whichever is first (`moveSandboxReports`). The move locks the
  sandbox and then inserts the rows. This is the only transaction that locks
  them in that order. A write that finds the rows were made meanwhile ends with
  `ErrSandboxReportsMoved` and starts again.
- An older server that returns writes the old columns of sandboxes that have
  moved. `mergeSandboxReports` keeps the later copy of each report. The startup
  migration merges too, before it compares events.
- `SettleSandboxReports` is the pass that one server makes every minute, as the
  reconcile resource `sandboxReports` (`resources/sandboxes/reports.go`). It
  moves, merges, deletes report rows whose sandbox is gone, corrects events,
  and drops `sandbox_inventories`, a table that older servers write
  (`dropSandboxInventories`). While an older server is live it moves nothing,
  corrects no event, and drops nothing.
- The old columns are kept because an older server beside this one still uses
  them. ADR 26-12-31-025 §5 says when they go.

### Sandbox agent reachability and teardown errors

The pool status channel stores sustained transport errors in the sandbox's
row (`agent_unreachable`), and the last successful agent payload in
`sandbox_agent_reports`. An owned running box with that error displays as
degraded. A successful sample or a power-state transition clears the error.
A transition out of `running` marks the stored payload as an earlier run's
(`agent_status_earlier_run`), and the next successful sample clears the mark.
A power transition also writes `agent_probe_at`, its time, and a sample of a
probe from before it is refused;
the power reconcile acts on no power-down a marked payload asks for.
Reachability writes participate in event projection. An unanswered archive or
repair teardown records its latest message against the still-pending
generation. This keeps retry notices out of settled lifecycle failures.

## Managed skills

A separate per-sandbox row stores the desired snapshot, its revision and
the last observed applied revision. Ordinary sandbox rows and bulk reads
exclude its content. Mutations lock the sandbox, check authority in that
transaction and append metadata-only audit events through the sandbox
event batch. Application records use the same transaction and event
sequence. The pool can check its cached revision with a narrow query
before the store reads a newer snapshot.

Work-source resets use a separate per-source row with a desired revision,
the published commit and an applied acknowledgement. The sandbox row lock
serializes admission and live authorization. The hosting pool reads resets
with runtime intent and reports the applied revisions with agent status.
