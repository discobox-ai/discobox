# Store Review Notes

- A read that decides what the caller writes next is made on the store a `Store.Transaction` callback was handed, never on the root store. With `databaseReadDsn` set, the root store reads from a replica that may not have the write a moment ago, and a decision made from it is silently wrong rather than failed — applying the configuration file's gateways after the default project moved once resolved `default` to the project it had just left. Inside a transaction every read is the transaction's. That includes a provider instance's update, which reads the sealed credentials it keeps and writes them back whole: read on the root store, a key a rotation had just replaced would be written back (ADR 26-10-31-694). A secret's update too: `UpdateSecret` read the row before its transaction, so a harness constraint committed in between was written over, and the routes it judged a route edit against were stale (#1105); it now locks the secret with `LockSecrets` and reads it in the transaction.
- A migration that names provider types as strings matches each to its `ProviderType` constant, the type stored in `sandbox_provider_instances.type`, not the provider's package name. `SealProviderCredentials` first listed the exec provider as `execvm`, its package, where it is stored as `exec`; its rows would never have been sealed, and a restart would never have fixed them.
- A migration names the provider types, fields and secrets it moves by a fixed list written into it, never read from the registry or a provider's definition at run time (`storedProviderCredentials`, `vmDriverUpgrades`). Why: a later definition would change what an old row is migrated to, and a row migrated once is never migrated again (ADR 26-11-11-080 §8).
- A migration that retypes a provider row seals any credential an earlier step left clear in that row, or leaves the row untouched; it never moves a clear key under a type whose secret fields no longer name it. Why: `SealProviderCredentials` logs and skips a row it cannot seal, and under the new type the key is neither stripped from reads nor ever sealed again (#1006 review, `MigrateVMProviders`).
- A migration that leaves rows on a retired provider type checks every reader that re-creates rows from them, not only the reconciler: project copy (`projects.copyProviders`) creates each provider again, and a type the server no longer registers fails the whole copy. Why: the `vm` rows the upgrade disabled broke copying their project until copy skipped them (#1006 review).
- A new writer of a column a sandbox event is projected from (`sandboxEventColumns`: the two state axes, `agent_facts`, `tags`, `power_down`, `pool_restart`, the handle (`name`) and `meta_name` the event's `name` reads, `size_memory_bytes` for the box limit of an out-of-memory kill, the generations and error `displayState` reads, the stall columns and `power_operation` the event's `errorMessage` and `powerOperation` read, the listing fields `created_at`, `source`, `description`, `origin_key` and `origin`, the `pool_id` and `harness_config_id` references, `protected`, and the referenced pool's `name` and harness's `name` and `slug`) notes the sandbox on its transaction (`sandboxChanged`, `inSandboxTx`). A writer that skips the note leaves the change out of the stream for good, because nothing reads the row again (ADR 26-10-29-316 §2).
- A writer of a table an event's `approvals` or `rejections` is read from (every approval request table the inbox lists, `secret_rejections`) notes the sandboxes its write moves on its transaction's store (`attentionChanged`, `noteRejectionsTx`), never on the store outside it, whose batch is nil. A new approval kind adds its table to `approvalSources` and notes its requester, or it never reaches the stream (`TestEveryApprovalKindIsProjected`). Only `UpdateSandboxAgentStatus` notes with `sandboxStatusChanged`: a writer of anything else that used it would leave the approvals and refusals as the last event had them ([ADR 26-12-02-358](../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)).
- Which harness configs own a refused secret has one home, `SecretHarnessOwners`: the rejection listing and the event projection both read it, and a second copy in the listing had already drifted in its tie-break order. Which boxes show a refusal (`rejectionShownOn`) mirrors the console's `rejectionsFor` across the module boundary, with one addition: only a box whose desired state is present shows one. A change to either side's rule changes both.
- A sandbox event never reports an observation past the point its observer stopped reporting it: the pool stops reporting a sandbox at its archive (`ApplySandboxStateReports` skips it), so its runtime state and program are not projected from the archive on, and the complete sync that omits it puts its runtime state down. The first cut keyed only on the `archived` state, and an unarchive brought the pre-archive `running` and program back as new events (ADR 26-10-29-316).
- A batch that decides from a row what it writes over it reads that row locked. `ApplySandboxStateReports` read a pool's sandboxes without a lock and judged from them both whether a report was newer than the recorded one (`acceptSandboxStateReport`) and what the previous state was: on Postgres two batches in flight together both read the row as it was before either, and against a real database an older report overwrote a newer one in 194 of 300 races (ADR 0017 §10), a box that came back up was never handed back for its sentinels and proxy policy, and the latest event was left disagreeing with the row. The batch now locks the `sandbox_state_watermarks` rows it covers, in ID order, which puts the batches about a sandbox in order. It reads the sandboxes without a lock to find those it would change, locks those in ID order (`sandboxesForStateReport`), and decides again from the locked read, all before the event counter (ADR 26-12-31-025 §4). A writer also notes every sandbox row it writes (`sandboxChanged`) rather than a subset it judged changed: the event record compares the locked row with the sandbox's latest event, so a write that changes nothing still records nothing (ADR 26-10-29-316 §2).
- A read outside a transaction that decides a write, and runs often (a token mint loading its issuer key), goes through a store whose read handle is `database.DB.CurrentRead`: not the root store's read pool, a replica that may lag, and not `WithPrimaryRead`, which reads the write handle and on SQLite queues on its one connection behind every write transaction. The pool-agent issuer key was read on the replica, so a server that lost the race to create it failed instead of using the winner's key, and startup could skip sealing it (#1977); the SSH host key's load had the same read-back (#1550). The rule covers an API read that returns a value a later write is conditional on: the sandbox read returns `powerRevision` and is polled every second, so it uses `SandboxFromCurrentRead`, not `SandboxFromPrimary` (#2778). It also covers a polled read that decides no write but must show a write made a moment ago: the console asks for the harness sign-in states every 5 seconds and must see a new sign-in at once, so that listing uses `OnCurrentRead`. It used `WithPrimaryRead` first, which made each poll wait for SQLite's write connection. A read that repeats on a timer while a client stays connected never uses `getWrite`. It uses `getRead`, or `getCurrentRead` when a lagging replica would make it wrong. The event streams' log reads (`eventLogRead`) and the child requests' authority recheck (`ChildAuthorityVersions`) read on `getCurrentRead`, and on the write connection every write in the server waited behind them (#2651).
- The event log and its position are read on the current-read handle (`eventLogRead`), never a read replica. A stream pages the log and then moves its cursor to the head it read; replicas lagging by different amounts let a page and that head disagree and skip events, and let a resume read its own cursor as past the head and be reset.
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

- Every parent write takes the project's lock, including a create and the
  cleanup after a purge. A create authorized before its creator is purged can
  otherwise insert a child after the cleanup, and the child's parent does not
  exist. Check again under that lock that the creator exists.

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
- The projects that the default-project move locks and the projects that a
  configuration file apply resolves come from one function in each service
  (`configuredProjects` in the gateways and providers services). Change what an
  apply resolves from in that function. Otherwise the move stops locking a
  project that the apply then locks, out of order (#2720 review).

- A model usage report does not write the `sandboxes` row, and it locks that
  row only for a sandbox's first usage. Never move the usage back into a column
  of `sandboxes`. Why: it was one, and on a server with 364 sandboxes it caused
  18 of the row's 30 updates each second, and each update held the lock that
  the sandbox's other reports wait for (#3030).
- A periodic report that changes nothing the server acts on neither writes nor locks the `sandboxes` row. With 364 sandboxes, reports that repeated themselves wrote that 23 KB row 30 times a second and waited for each other's locks (#3027). A new column that a report writes every time goes in that report's own table. `TestAnUnchangedReportLeavesTheSandboxRowAlone` checks it ([ADR 26-12-31-025](../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §4).
- A fact in `model.SandboxAgentFacts` never changes on every report: no observation time, no counter, no last keystroke. One that did would bring back a write of the `sandboxes` row on every report.
- A time that came from a sandbox goes through `model.ReportedTime` before it is stored or encoded again. It can arrive in a status, in a resource report, or in the answer to an edit of its name. A sandbox can send a time that decodes and does not encode: `9999-12-31T23:59:59-01:00` is in the year 10000 in UTC, `json.Marshal` refuses it, and SQLite's driver cannot read it back. The first version of `SandboxAgentFacts` took such a `wakeAt`. One sandbox could then end its pool's status report for every sandbox listed after it, stop the move of the pool's reports, and fail a server's start. Any new value taken from a status must not be able to fail the write for another sandbox.
- A sandbox and its reports are read on the same handle, or the reports on the fresher one. `GetSandbox` reads the row on the current-read handle, and its reports were first read on a replica, which could show a failure without its reason.
- The release that adds a fact to `model.SandboxAgentFacts` also computes the facts again for stopped sandboxes, from `sandbox_agent_reports`. A stopped sandbox sends no report, so nothing else would fill in the new fact.

## Lock Order

Every write transaction takes its row locks in the order below
([ADR 27-01-01-848](../../../docs/adr/27-01-01-848-a-sandboxs-latest-event-is-kept-outside-its-row-and-the-store-takes-locks-in-one-order.md)).
Two transactions that each hold a row the other waits for are a deadlock, and
PostgreSQL aborts one of them (`40P01`). `lockorder` checks every statement of
a `Store.Transaction` against the order. A mistake fails the test that makes
it, on SQLite too. A running server logs it once and continues.

A transaction may skip groups. It locks the rows of one table in the order of
their primary key.

| | Rows |
| --- | --- |
| 0 | What belongs to the server: `server_leases`, `server_state`, `users`, `peers`, `verified_bundles`, `o_id_c_issuers` |
| 1 | `projects`, and then the project's settings: `project_members`, `project_gateways`, `project_skills_sources`, `ssh_keys`, `o_id_c_rules` |
| 2 | `sandbox_provider_instances` |
| 3 | `pools` |
| 4 | `harness_configs` |
| 5 | What was last reported about a sandbox: `sandbox_agent_reports`, `sandbox_resource_reports`, `sandbox_state_watermarks` |
| 6 | `sandboxes` |
| 7 | What belongs to one sandbox: `sandbox_model_usage_totals`, `sandbox_model_usages`, `sandbox_skills`, `sandbox_managed_skills`, `sandbox_skill_revisions`, `sandbox_source_resets`, `sandbox_suspend_receipts` |
| 8 | `secrets` |
| 9 | `secret_bindings`, `secret_binding_events`, `sandbox_secrets`, `secret_plan_observations` |
| 10 | `secret_requests`, `secret_refresh_requests`, `host_trust_requests`, `host_trusts`, `api_access_requests`, `adoption_requests`, `secret_rejections`, and then `encryption_keys` |
| 11 | `reconcile_dirty`, by resource type and then resource ID |
| 12 | `sandbox_event_log`, `sandbox_events`, `sandbox_latest_events` |

The list `order` in `lockorder/lockorder.go` is the same order, table by table.
A table that a transaction locks and that has no place fails the test. Give it
a place in both lists. `child_authority_versions` is in the code's list alone,
because only triggers write it, and the lock on the row that fires a trigger
covers the row that the trigger writes.

### Rules

- **An `UPDATE` or a `DELETE` is a lock.** One that matches several rows locks
  them in no order. Lock the rows first, with `lockIDs` or `lockMatching`.
- **The first lock on a row is the strongest that the transaction will need.**
  Two transactions that both hold a row `FOR SHARE` and then write it wait for
  each other.
- **Lock every sandbox before you write one.** That includes the sandboxes that
  the transaction only notes for an event. The recorder takes no lock on a
  sandbox. Noting one that is neither locked nor inserted is a mistake.
- **A foreign key check is a lock on the parent.** Before you insert a row that
  names a project, or write one row twice, take the project with
  `holdProject` if the transaction holds any other lock. PostgreSQL checks the
  foreign keys of a row again at its second write in a transaction, even when
  they did not change.
- **A row that the transaction inserted needs no lock.** No other transaction
  can see it.
- **Lock a project, a provider instance, a pool, or a harness config
  `FOR UPDATE` only to delete it.** Use `FOR NO KEY UPDATE` for everything
  else, because a foreign key check waits for `FOR UPDATE`. An older server's
  insert has no other lock than that check. So while one shares the database,
  `parentStrength` answers `FOR UPDATE` for the locks that must keep its
  inserts out, such as `LockProject` and the first lock of a rename.
- **Whoever adds a child takes a lock that says so.** `CreatePool` takes the
  project's lock. A create, or a change of pool or harness config, locks the
  pool and the harness configs `FOR SHARE` before the sandbox. So does an
  unarchive, for the harness configs.
- **A rename locks the pool or harness config, then its sandboxes, and then
  writes the name.** `name` is in a unique index, so writing it takes a lock
  that a foreign key check waits for.
- **An operation that finds its sandboxes through lower rows restarts when they
  move.** An answer to a request starts from the request, and a new value starts
  from the secret. Such an operation reads the lower rows without a lock, locks
  from the top of the order, and reads them again. When the second read names a
  sandbox or a harness config that it has not locked, it returns an error that
  `LocksMoved` reports. Open its transaction with `RestartingTransaction`,
  which runs it at most 5 times and then answers 503. Do not answer 409: the
  console and the CLI read a 409 from a renewal as "somebody else renewed it".
- **The callback of `RestartingTransaction` runs again from the start.** Set
  every variable that it captures at its beginning. `Transaction` never runs
  its callback twice, and `RestartingTransaction` inside another transaction
  does not either. Only the operation that opened the transaction restarts it.
- **Whoever adds a request or a refusal to a secret locks the secret
  `FOR SHARE` first.** Filing a refresh request, moving it to another sandbox,
  and recording a refusal all do. Adding or clearing a refusal of a secret that
  a harness config owns also locks the harness config, because every present
  sandbox on it shows the refusal.
- **A transaction that works through several projects locks all of them
  first**, with `LockProjects` or `LockProjectProviders`.
- **Two holders of a `FOR SHARE` lock do not wait for each other.** A
  transaction that adds a row under such a lock can find that another one just
  added the same row. Insert with `DO NOTHING`, lock the row that stands, and
  only then decide what the write changes, as `RecordSecretRejection` does.
- **An `UPDATE` that matches no row may still hold one.** PostgreSQL waits for
  the row, locks it, and then checks the condition again. Do not take a lock
  from higher in the order after such an `UPDATE`. Return `errLocksMoved`.
- **Lock a sandbox by its full ID.** `GetSandbox` takes a unique prefix of an
  ID, and the API passes one on. `lockIDs` finds no row for a prefix, and it
  locks nothing without an error. Read the sandbox and lock its `ID`.
- **Decide from `held` and `settled` only after a locking `SELECT` or an
  `INSERT`.** A running server may not know every row that an `UPDATE` or a
  `DELETE` locked. A store that takes locks needs a write handle with
  `lockorder.Watch`.
- **A step of `database.Migrate` that records sandbox events writes
  `event_seq`.** It runs before the server knows whether an older one is live,
  so it sets `older` on its store. `BackfillSandboxEvents` missed this first,
  and `MergeSandboxReports` missed it after that.
- **A write that brings `sandboxes.event_seq` up to date compares in the
  statement itself.** An older server may have written a newer number after the
  sandbox was read. A lower number would hide that server's event.
- **Mark reconcile jobs at any point.** `reconcile.Engine` puts a mark off until
  the transaction's other locks are taken, and writes the marks in order.

### Which call to start with

Each of these locks everything from the top of the order down to the rows it
is named for. Call the one that fits before the transaction locks anything
else.

| The transaction writes | Call |
| --- | --- |
| A project's gateways, members, or providers | `LockProject`, `LockProjects`, `LockProjectProviders` |
| A sandbox | `LockSandbox` |
| A sandbox and its sentinels | `LockSandboxSentinels` |
| Bindings on one target, or an answer to a secret request | `LockBindings` |
| A secret, or its refusals | `LockSecrets` |
| A harness config with the secrets it signs in with or has bound | `LockHarnessConfigs` |

### Exceptions

`moveSandboxReports` is the only transaction that locks an existing sandbox
before its report rows. It inserts those rows, so there are none to lock. It
checks that they do not exist after it has locked the sandbox, and changes
nothing when they do.

The other side of that exception is a rule for a transaction that locks the
report rows first. It may find none of a sandbox's three report rows, or only
the later ones, because the rows were inserted while it waited. It must not
lock a missing row after the sandbox. `lockSandboxReportsTx` answers true only
when it holds all three. After any other answer, a transaction that must still
write the sandbox locks it, calls `requireUnmovedTx`, and starts again on
`ErrSandboxReportsMoved`, as `DeleteSandbox` does. One that has nothing to do
without the report rows ends there, as `mergeSandboxReports` does.

`AnyOrder` lets a transaction lock the rest of a table's rows in any order. It
is right only when the transaction already holds a lock that every other
transaction takes before it locks those rows. Say at the call which lock that
is. The uses are:

- `secret_bindings`: a delete of a binding deletes the bindings handed on under
  it, parents before children, and a child's ID can sort first. The transaction
  holds the secret at least `FOR NO KEY UPDATE`, and every other writer of a
  binding holds it at least `FOR SHARE`.
- `sandbox_secrets`, `secret_rejections`, `sandbox_model_usages`,
  `project_gateways`, `project_members`, and the rows that a sandbox's delete
  removes: the transaction holds the secret, the sandbox, or the project that
  guards them.

`Uncontended` marks a statement whose rows no other transaction locks. The uses
are the event prune, which runs as one job, deletes old events and leftover
`sandbox_latest_events` rows, and only then locks the counter, and the write of
`sandboxes.event_seq` while an older server shares the database.

### Races need a test of their own

The order check sees one transaction. It cannot see a transaction that read a
row before it locked the row that guards it. When two operations write the same
sandbox, secret, or parent, add a race to `store/lockrace`, or to
`store/lock_race_test.go` for two store methods. `lockrace.Run` stops each
operation before each of its locks in turn, runs the other, and then compares
every sandbox with its latest event. `go tool task test:postgres` runs them.

### What went wrong before

- A report that recorded an event wrote its sandbox's row twice. The second
  write checked the project, which a delete held `FOR UPDATE` while it waited
  for the sandbox (#3103). The latest event's number now has a table of its own
  with no foreign key.
- `RecordPoolRestart` wrote its sandboxes before the pool, and a pool rename
  locks them the other way round.
- `ApplySandboxProgressReports` updated rows in the order the agent listed
  them, against a state report that locked them in ID order.
- `DenySandboxOpenRequestsTx` locked the archived sandbox and then noted the
  sandboxes that had asked to adopt it. A state report held one of those.
- Closing a sandbox's requests on archive deadlocked twice: once against an API
  access approval, which locked the request first, and once against a person's
  approval of a secret request, which locked the sandbox first (#1786 review).
- A create held its secrets `FOR SHARE` in the order the request named them,
  against a writer that locked the same secrets in another order (#1171
  review).
- The default-project move updated the old and new default before the
  configuration file's applies locked the other projects, against another
  server's start, which locks them in ID order (#2720 review).
