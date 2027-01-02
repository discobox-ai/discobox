# Store Review Notes

- A read that decides what the caller writes next is made on the store a `Store.Transaction` callback was handed, never on the root store. With `databaseReadDsn` set, the root store reads from a replica that may not have the write a moment ago, and a decision made from it is silently wrong rather than failed — applying the configuration file's gateways after the default project moved once resolved `default` to the project it had just left. Inside a transaction every read is the transaction's. That includes a provider instance's update, which reads the sealed credentials it keeps and writes them back whole: read on the root store, a key a rotation had just replaced would be written back (ADR 26-10-31-694). A secret's update too: `UpdateSecret` read the row before its transaction, so a harness constraint committed in between was written over, and the routes it judged a route edit against were stale (#1105); it now reads the row with `LockSecret` in the transaction.
- A migration that names provider types as strings matches each to its `ProviderType` constant, the type stored in `sandbox_provider_instances.type`, not the provider's package name. `SealProviderCredentials` first listed the exec provider as `execvm`, its package, where it is stored as `exec`; its rows would never have been sealed, and a restart would never have fixed them.
- A migration names the provider types, fields and secrets it moves by a fixed list written into it, never read from the registry or a provider's definition at run time (`storedProviderCredentials`, `vmDriverUpgrades`). Why: a later definition would change what an old row is migrated to, and a row migrated once is never migrated again (ADR 26-11-11-080 §8).
- A migration that retypes a provider row seals any credential an earlier step left clear in that row, or leaves the row untouched; it never moves a clear key under a type whose secret fields no longer name it. Why: `SealProviderCredentials` logs and skips a row it cannot seal, and under the new type the key is neither stripped from reads nor ever sealed again (#1006 review, `MigrateVMProviders`).
- A migration that leaves rows on a retired provider type checks every reader that re-creates rows from them, not only the reconciler: project copy (`projects.copyProviders`) creates each provider again, and a type the server no longer registers fails the whole copy. Why: the `vm` rows the upgrade disabled broke copying their project until copy skipped them (#1006 review).
- A new writer of a column a sandbox event is projected from (`sandboxEventColumns`: the two state axes, `agent_facts`, `tags`, `power_down`, `pool_restart`, the handle (`name`) and `meta_name` the event's `name` reads, `size_memory_bytes` for the box limit of an out-of-memory kill, the generations and error `displayState` reads, the stall columns and `power_operation` the event's `errorMessage` and `powerOperation` read, the listing fields `created_at`, `source`, `description`, `origin_key` and `origin`, the `pool_id` and `harness_config_id` references, `protected`, and the referenced pool's `name` and harness's `name` and `slug`) notes the sandbox on its transaction (`sandboxChanged`, `inSandboxTx`), and the event counter's row is the last lock any transaction takes: `sandboxEventBatch.record` takes it after locking every sandbox it projects, and `PruneSandboxEvents` writes the watermark on it after its delete. A writer that skips the note leaves the change out of the stream for good, since nothing re-reads it; a lock taken after the counter can deadlock two servers on one Postgres, which the first cut of the backfill could have done against a heartbeat (ADR 26-10-29-316 §§2–3).
- A writer of a table an event's `approvals` or `rejections` is read from (every approval request table the inbox lists, `secret_rejections`) notes the sandboxes its write moves on its transaction's store (`attentionChanged`, `noteRejectionsTx`), never on the store outside it, whose batch is nil. A new approval kind adds its table to `approvalSources` and notes its requester, or it never reaches the stream (`TestEveryApprovalKindIsProjected`). Only `UpdateSandboxAgentStatus` notes with `sandboxStatusChanged`: a writer of anything else that used it would leave the approvals and refusals as the last event had them ([ADR 26-12-02-358](../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)).
- A writer that notes a sandbox it has not locked, while holding another sandbox's row, locks the noted one first, with the rows it holds, in one ID-ordered statement. The event record locks every noted row at commit, after whatever the transaction already holds, so a row noted late is a row locked out of order. `DenySandboxOpenRequestsTx` first locked the archived box and then noted the boxes asking to adopt it, which a pool's ID-ordered state report could hold, and the two deadlocked on Postgres (ADR 26-12-02-358 §2).
- Which harness configs own a refused secret has one home, `SecretHarnessOwners`: the rejection listing and the event projection both read it, and a second copy in the listing had already drifted in its tie-break order. Which boxes show a refusal (`rejectionShownOn`) mirrors the console's `rejectionsFor` across the module boundary, with one addition: only a box whose desired state is present shows one. A change to either side's rule changes both.
- A sandbox event never reports an observation past the point its observer stopped reporting it: the pool stops reporting a sandbox at its archive (`ApplySandboxStateReports` skips it), so its runtime state and program are not projected from the archive on, and the complete sync that omits it puts its runtime state down. The first cut keyed only on the `archived` state, and an unarchive brought the pre-archive `running` and program back as new events (ADR 26-10-29-316).
- A batch that decides from a row what it writes over it reads that row locked. `ApplySandboxStateReports` read a pool's sandboxes without a lock and judged from them both whether a report was newer than the recorded one (`acceptSandboxStateReport`) and what the previous state was: on Postgres two batches in flight together both read the row as it was before either, and against a real database an older report overwrote a newer one in 194 of 300 races (ADR 0017 §10), a box that came back up was never handed back for its sentinels and proxy policy, and the latest event was left disagreeing with the row. The batch now locks the `sandbox_state_watermarks` rows it covers, in ID order, which puts the batches about a sandbox in order. It reads the sandboxes without a lock to find those it would change, locks those in ID order (`sandboxesForStateReport`), and decides again from the locked read, all before the event counter (ADR 26-12-31-025 §4). A writer also notes every sandbox row it writes (`sandboxChanged`) rather than a subset it judged changed: the event record compares the locked row with the sandbox's latest event, so a write that changes nothing still records nothing (ADR 26-10-29-316 §2).
- A read outside a transaction that decides a write, and runs often (a token mint loading its issuer key), goes through a store whose read handle is `database.DB.CurrentRead`: not the root store's read pool, a replica that may lag, and not `WithPrimaryRead`, which reads the write handle and on SQLite queues on its one connection behind every write transaction. The pool-agent issuer key was read on the replica, so a server that lost the race to create it failed instead of using the winner's key, and startup could skip sealing it (#1977); the SSH host key's load had the same read-back (#1550). The rule covers an API read that returns a value a later write is conditional on: the sandbox read returns `powerRevision` and is polled every second, so it uses `SandboxFromCurrentRead`, not `SandboxFromPrimary` (#2778). It also covers a polled read that decides no write but must show a write made a moment ago: the console asks for the harness sign-in states every 5 seconds and must see a new sign-in at once, so that listing uses `OnCurrentRead`. It used `WithPrimaryRead` first, which made each poll wait for SQLite's write connection. A read that repeats on a timer while a client stays connected never uses `getWrite`. It uses `getRead`, or `getCurrentRead` when a lagging replica would make it wrong. The event streams' log reads (`eventLogRead`) and the child requests' authority recheck (`ChildAuthorityVersions`) read on `getCurrentRead`, and on the write connection every write in the server waited behind them (#2651).
- A transaction that writes a pool or harness row and a sandbox row writes or locks the pool or harness row first: a rename (`UpdatePool`, `UpdateHarnessConfig`) locks the reference and then its boxes, so a writer taking a box first and then the reference deadlocks with it on Postgres (40P01). `RecordPoolRestart` wrote its boxes before the pool's `last_restart`, and a concurrent pool rename could deadlock with it.
- A sandbox update acquiring a pool, current harness, or pending harness association takes its key-share lock with NOWAIT on Postgres. A rename takes the same reference lock exclusively before finding affected sandboxes, then locks the boxes in ID order before marking reconcile jobs. Waiting for a reference while holding a box can deadlock a rename's fan-out. Ordinary sandbox observations take no reference locks. The existing harness project mutex permits foreign-key checks, which can arrive after an insert takes a key-share lock on a harness (ADR 26-12-07-186).
- The event log and its position are read on the current-read handle (`eventLogRead`), never a read replica. A stream pages the log and then moves its cursor to the head it read; replicas lagging by different amounts let a page and that head disagree and skip events, and let a resume read its own cursor as past the head and be reset.
- Every transaction that locks more than one sandbox row locks them in sandbox ID order. A state report locks the rows it changes in ID order (`sandboxesForStateReport`); `ApplySandboxProgressReports` updated rows in the order the agent listed them, so a progress batch naming B then A and a state batch on the same pool could each hold one row and wait for the other, and Postgres fails one with a deadlock (40P01). It now writes in ID order. The event counter stays the last lock of all.
- A value another server, or a check, compares as a row's version is a `revision` column advanced in SQL, never `updated_at`, and every write that changes what the row resolves to advances it: a whole-row save goes through the table's own save (`saveSandboxProviderInstance`), and a column update adds `revision + 1`. A key rotation's re-seal of the same values (`store/encryption.go`) does not, and must not: it changes nothing a reader acts on, and advancing it would send every server re-resolving every instance at each rotation. Why: secrets and bindings already did, and provider instances were still polled by `updated_at` until a coarse Windows clock gave an instance's create and its update one stamp, so the other servers never saw the update (#2247, its `windows` job).
- A column `UpdateSecretBinding` saves is one every caller must carry
  forward: once `raw` was saved, a writer that built its binding from
  scratch (save-back's `PutTargetUseBinding`, since removed) would have reset a person's raw
  delivery to a sentinel. A writer that does not decide a field copies it from
  the standing binding. The list itself is the first thing to check: an
  update that writes through `Select(...)` gets every column the model gains
  that it is meant to save, with a test that it round-trips. `raw` was added
  without joining it, so a raw approval over a sentinel binding and `admin
  binding update --raw` reported success and saved nothing.

- Every parent write takes the project row lock before sandbox locks, including
  creation and purge cleanup. A create authorized before its creator is purged
  can otherwise insert a child after cleanup, leaving a dangling parent. Recheck
  the creator's existence under that lock before inserting.

- A new writer of a sandbox's request rows (secret, host trust, API access,
  adoption) keeps the order of every decider of each kind, checked against
  each, as `DenySandboxOpenRequestsTx` does: project lock, then the sandbox
  row, then the requests. Why: the deciders differ. API access and adoption
  decisions lock project, request, sandbox; a person's secret approval takes
  no project lock and locks the sandbox before it writes the request; a host
  trust approval inserts the trust and then writes only the request row. Closing a sandbox's
  requests on archive deadlocked on Postgres against one or the other twice:
  written after the intent locked the sandbox, against an API access
  approval; then before the sandbox, against a secret approval (#1786 review).

- Every harness relationship writer, including project copy, takes the project
  lock through `HarnessConfigsTransaction` before reading the destination parent
  and inserting or converting its child. A cached parent snapshot can become
  stale, or its row disappear, before a later unlocked insert commits.

- Lock a delegation before enumerating its children for a cascade or expiry.
  A handoff holds that row through insert; enumerating first can miss the new
  child after waiting to delete its parent, leaving its pool uninformed.

- A pool's agent report of its platform is a check, not the source, for a pool
  that names its sandboxes' OS (`SandboxOS`, ADR 26-11-11-963 §1):
  `recordPoolPlatform` records only a declaration of that OS, and
  `UpdatePoolStatus` writes `schedulable` false until the agent makes one.
  Never let a heartbeat, a registration or any other writer overwrite
  `platform` with another OS, or set `schedulable` without that check: an
  agent left over from before an upgrade, or one a provider-override bundle
  brings, still reports its own platform, and recording it would turn a darwin
  pool into a linux one and place sandboxes by the wrong platform. Nor does
  `UpdatePool` write `sandbox_os`: it is immutable after create.

- A transaction that locks more than one secret row locks them in secret ID
  order, after any target (sandbox or harness config) it locks. Why: a
  person's create held each of its secrets `FOR SHARE`, while a harness
  save-back held every secret bound to its config `FOR UPDATE`. Save-back has
  since been removed. Each transaction locked the secrets in the order it
  happened to list them. A create naming B then A and a save-back holding A
  then B each waited on the other, and Postgres failed one of them with a
  deadlock (#1171 review).
- Whether a write changes a secret's value is decided on plaintexts, opened from both sides, never on the bytes stored and handed over. Why: a sealed row is ciphertext, and sealing is not deterministic, so writing back the value already stored compared unequal on a sealed server only: the write was taken as a replacement, cleared the value's rejections and restarted its lifetime, which an unsealed server never did (#880). The one exception is a stored value that does not open (its key has moved on): it has no plaintext, so its bytes are compared, and a new value still replaces it. Never refuse that write instead, or the secret can no longer be mended and the start that retires exchange secrets fails.
- New intent on a pool (a generation bump) is written with
  `UpdatePoolIntentWithGeneration`, never `UpdatePoolWithGeneration`, which
  is the reconciler's. Why: `runtime_state`, `host_credential` and
  `pool_machine_size` are saved
  mid-pass with no generation guard (`RecordPoolHost`), so an intent write of
  the whole row from a copy read before that save passes the guard and puts
  the old record back: on Postgres it would drop the sentinel record a pool's
  proxy is about to ask for (#1586 review).

- A sandbox read that delivers, exports, or fingerprints its manifest uses
  `WithSandboxSkills()`. The store uses `skill_names` to find the create-time
  bodies in `sandbox_skills`. A fingerprint computed without those bodies
  differs from the container's and can trigger a rebuild. Ordinary reads
  expose the names without loading the bodies.
- A whole-row `Save` of a pool (`EnrollPool`, `UpdatePoolStatus`) reads the
  row it saves under a row lock in the same transaction. Why: it writes back
  every column, the ones other writers own included (`resources`,
  `provision_progress`, `host_memory_pressure`), so a copy read before the
  transaction would put an older value back over theirs. A new writer of a
  pool column that does not want to rely on that writes it narrowly
  (`RecordHostMemoryPressure`), and a new whole-row writer reads locked.
- A table keyed by a secret is deleted on every path that deletes secrets:
  `DeleteSecret`, `DeleteProject`'s scoped list, and a sandbox's anonymous
  secrets (`deleteSandboxSecretsTx`). The plan windows a pool observed
  (`secret_plan_observations`) were first deleted only by `DeleteSecret`, so a
  project's delete or a sandbox's inline credentials left them behind under
  secret IDs nothing named.

- A new store-owned error is added to the Error Contract section of
  `DESIGN.md` in the same change, and a unique index's refusal is recognised
  with `gormdb.IsUniqueViolation`, never by matching an error's text of its
  own.
  Why: `ErrSandboxNameTaken` was left out of that section, and
  `ErrPoolNameTaken` nearly was too, with a second copy of the SQLite and
  Postgres wording (#2593 review).
- A test of a unique index's refusal runs on every driver the store supports:
  SQLite, Postgres and Turso. Why: the text match the store first used
  missed Turso's insert refusal, which writes the columns as
  `pools.(project_id, name)`, so a taken pool name or sandbox handle answered
  500 on Turso, and no test ran there (#2649 review).
- Every transaction that locks more than one project row locks them in
  project ID order, before it writes any of them. An `UPDATE` of a project
  row locks it too. The configuration file's startup applies lock projects in
  ID order. The default-project move once updated the old and new default
  first and then let its applies lock the rest, and on PostgreSQL that
  deadlocked with another server's startup apply, so the move or the start
  failed. `SetDefaultProjectForUser` now locks every project the move's
  applies touch, with both defaults, in ID order, and
  `TestADefaultProjectMoveAndAPeersApplyDoNotDeadlock` (`task test:postgres`)
  holds it there (#2720 review). The projects the move locks and the
  projects the apply resolves come from one function in each service
  (`configuredProjects` in the gateways and providers services). A change
  to what an apply resolves from goes there, or the move stops locking a
  project the apply then locks, and the deadlock is back with nothing but
  that PostgreSQL test to catch it.

- A model usage report does not write the `sandboxes` row, and it locks that
  row only for a sandbox's first usage. Never move the usage back into a column
  of `sandboxes`. Why: it was one, and on a server with 364 sandboxes it caused
  18 of the row's 30 updates each second, and each update held the lock that
  the sandbox's other reports wait for (#3030).
- A periodic report that changes nothing the server acts on neither writes nor locks the `sandboxes` row. With 364 sandboxes, reports that repeated themselves wrote that 23 KB row 30 times a second and waited for each other's locks (#3027). A new column that a report writes every time goes in that report's own table. `TestAnUnchangedReportLeavesTheSandboxRowAlone` checks it ([ADR 26-12-31-025](../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §4).
- A fact in `model.SandboxAgentFacts` never changes on every report: no observation time, no counter, no last keystroke. One that did would bring back a write of the `sandboxes` row on every report.
- A time that came from a sandbox goes through `model.ReportedTime` before it is stored or encoded again. It can arrive in a status, in a resource report, or in the answer to an edit of its name. A sandbox can send a time that decodes and does not encode: `9999-12-31T23:59:59-01:00` is in the year 10000 in UTC, `json.Marshal` refuses it, and SQLite's driver cannot read it back. The first version of `SandboxAgentFacts` took such a `wakeAt`. One sandbox could then end its pool's status report for every sandbox listed after it, stop the move of the pool's reports, and fail a server's start. Any new value taken from a status must not be able to fail the write for another sandbox.
- A sandbox and its reports are read on the same handle, or the reports on the fresher one. `GetSandbox` reads the row on the current-read handle, and its reports were first read on a replica, which could show a failure without its reason.
- The release that adds a fact to `model.SandboxAgentFacts`, or changes what an existing one holds (the title kept for a name that is not shown, `RefreshHiddenNameFacts`), also computes the facts again for stopped sandboxes, from `sandbox_agent_reports`. A stopped sandbox sends no report, so nothing else would fill in the new fact.
- A transaction that needs both a report row and the `sandboxes` row locks the report row first, as an agent status report does. Only a transaction that creates the report rows locks the sandbox first. It starts again when it finds that they exist (`ErrSandboxReportsMoved`).
