# 27-01-01-848 — A sandbox's latest event is kept outside its row, and the store takes locks in one order

- **Status**: Accepted. It amends
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §2, which keeps the number of a sandbox's latest event in
  `sandboxes.event_seq` and lets the event recorder lock sandboxes just before
  the commit.
- **Date**: 2027-01-01
- Accepted by merging #3122, 2027-01-01
- **Issue**: [#3120](https://github.com/discobox-ai/discobox/issues/3120)
- **Relates to**:
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md),
  which moves a sandbox's reports into tables of their own and orders their
  locks, and
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7 on upgrading servers one at a time.

## Context

PostgreSQL aborts one of two transactions that wait for each other, with
error `40P01`. Users see it as a 500 from ordinary operations. The known cases
are in #3103, #3117, #3118, and #3119. SQLite has one writer at a time and is
not affected.

### Recording an event writes the sandbox's row twice

A report writes the `sandboxes` row. Just before the commit,
`sandboxEventBatch.record` writes the same row again to set `event_seq`.

`sandboxes` has foreign keys to `projects`, `pools`, and `harness_configs`.
PostgreSQL normally skips the foreign key check when an update leaves the key
unchanged. It does not skip the check when the same transaction already wrote
the row. The second write therefore takes `FOR KEY SHARE` on the sandbox's
project, pool, and harness config.

The report now holds the sandbox and waits for a parent. A delete, a rename,
or a move of the default project holds the parent `FOR UPDATE` and waits for
the sandbox or for one of its reconcile jobs.

This cause was tested for this ADR on PostgreSQL 17.12, at commit `ac60e79a2`.
The tests are the ones posted on #3103, #3117, and #3118. The second column is
a prototype that changes only where the latest event's number is stored. Each
test ran three times.

| A report that records an event, against | `main` | Number stored in another table |
| --- | --- | --- |
| A delete of the sandbox | 3 of 3 deadlock | 0 of 3 |
| Closing the sandbox's open requests | 3 of 3 deadlock | 0 of 3 |
| A pool rename | 3 of 3 deadlock | 0 of 3 |
| A harness config rename | 3 of 3 deadlock | 0 of 3 |
| A move of the default project | 3 of 3 deadlock | 0 of 3 |

The prototype did not help a denial of a secret request against an archive or
a delete. It still deadlocked in 3 of 3 runs, because it has the second cause.

### Transactions take the same locks in different orders

`server/internal/store/REVIEW.md` has a separate ordering rule for each past
deadlock. The rules do not add up to one order:

- An API access or adoption decision locks the request and then the sandbox.
  An archive locks the sandbox and then the request. Only the project lock
  that both take first keeps them apart.
- A denial of a secret request, and both answers to a host trust request,
  write the request first. The recorder then locks the sandbox at the commit.
- `UpdateSecret` and `DeleteSecret` write the secret first. The recorder then
  locks the sandboxes that waited for a new value or showed a refusal. An
  approval locks the sandbox and then the secret.
- Two approvals for one sandbox both hold its row `FOR SHARE`. Each then needs
  `FOR UPDATE` at the commit and waits for the other.
- An approval holds the sandbox and inserts a `secret_bindings` row. The
  insert's foreign key check waits for the project, which an archive holds
  while it waits for the sandbox.

In four of these five, the lock that arrives late is one that no line of the
operation's own code takes. It comes from the recorder or from a foreign key
check.

## Decision

### 1. The number of a sandbox's latest event has its own table

A table, `sandbox_latest_events`, has one row per sandbox: `sandbox_id`, the
primary key, and `seq`, which is indexed for the prune. It has no foreign key,
so writing it locks no parent.

Only the event recorder adds or changes a row. It does so after it has taken
the lock on `sandbox_event_log`, and it deletes the row when it records the
sandbox's deletion. The `sandboxes` row is not written to record an event.

An older server that deletes a sandbox leaves its row in this table behind. So
a row counts only while its sandbox exists:

- The replay of a project's current state reads the table together with
  `sandboxes`, and leaves out a row with no sandbox. A deleted sandbox is then
  never replayed as a live one.
- The event prune makes the same check, so a leftover row does not keep an old
  event. The prune also deletes the leftover rows.

`seq` still comes from the counter in `sandbox_event_log`, and the counter is
still the last lock that a transaction waits for. ADR 26-10-29-316 §3 needs
event numbers in commit order, and a PostgreSQL sequence does not give that.

The table is separate from the three report tables of ADR 26-12-31-025. Each
of those has one kind of report as its writer, and a transaction locks them
before the sandbox. This table is written after every other lock. The two
changes can land in either order.

### 2. Every transaction takes row locks in one order

A transaction that locks rows from several of these groups takes them from top
to bottom. It may skip groups. Within a group it locks rows in ID order, and
a group with several tables has the fixed table order shown.

| | Rows |
| --- | --- |
| 1 | `projects` |
| 2 | `sandbox_provider_instances` |
| 3 | `pools` |
| 4 | `harness_configs` |
| 5 | The report tables of ADR 26-12-31-025, in the order that ADR's implementation fixes |
| 6 | `sandboxes` |
| 7 | Other rows that belong to one sandbox, such as its model usage |
| 8 | `secrets` |
| 9 | `secret_bindings`, in ID order except when a tree is deleted, as described below |
| 10 | Requests, host trusts, and refusals: secret requests, refresh requests, host trust requests, host trusts, API access requests, adoption requests, secret rejections |
| 11 | `reconcile_dirty`, by resource type and then resource ID |
| 12 | `sandbox_event_log`, and then the new event rows and `sandbox_latest_events` |

Five rules go with the order, and two exceptions follow them:

- **An `UPDATE` or a `DELETE` is a lock.** It counts at the point where it
  runs, as `SELECT ... FOR UPDATE` does.
- **The first lock on a row is the strongest one the transaction will need.**
  A transaction never takes `FOR SHARE` on a row and then writes it.
- **All the sandboxes are locked before any of them is written.**
- **A foreign key check is a lock on the parent.** A transaction that locks
  any other row and then inserts a row that references a project takes that
  project `FOR KEY SHARE` first. So does one that writes a row twice, unless
  the two writes can be one. `UpdateSecret` can set the revision in its first
  write.
- **A row that the transaction itself inserted is exempt.** No other
  transaction can see it to wait for it. This is also why the exception in ADR
  26-12-31-025 §4, for a transaction that creates the report rows, still
  stands.

**Deleting a tree of bindings.** A binding can be handed on, which makes a
child binding of the same secret. A delete locks a parent before it reads the
children, so that it does not miss a child that is being added. A child's ID
can sort before its parent's, so ID order does not fit. Instead, every
transaction that deletes a binding with its children first locks the secret
`FOR NO KEY UPDATE` or stronger. Then it locks parents before children. This
covers a revocation, the expiry of a binding, and the delete of a secret, a
sandbox, or a harness config. All bindings in a tree have the same secret, and
every other writer of a binding locks the secret at least `FOR SHARE`. So two
transactions never lock bindings of one tree at the same time in different
orders. A transaction that deletes trees of several secrets locks all the
secrets first, in ID order. The rule in `REVIEW.md` to lock a delegation
before listing its children stays.

**Pruning events.** `PruneSandboxEvents` deletes old event rows, and only then
locks `sandbox_event_log` to move the watermark. It keeps that sequence. If it
took the counter first, every transaction that records an event would wait for
the whole delete. The sequence is safe because no other transaction locks an
event row that already exists. The recorder inserts events and reads them
without a lock. One prune runs at a time, as one reconcile job. The same
reasons cover the leftover `sandbox_latest_events` rows, because no recorder
writes the row of a sandbox that is gone.

### 3. Event recording takes no new sandbox lock at the commit

A transaction locks the sandboxes that it will note for an event in group 6,
with the sandboxes it writes, in one ID-ordered statement. Noting a sandbox
that the transaction has neither locked nor inserted is an error, on SQLite
too. At the commit, the recorder reads rows that are already locked, and the
only lock it waits for is the counter.

The sandboxes are locked `FOR UPDATE`, or `FOR NO KEY UPDATE` where the
transaction does not delete them. Two answers to requests of one sandbox
therefore run one after the other.

Some operations learn which sandboxes they affect from rows further down the
order. An answer to a request starts from the request's ID. A new secret value
starts from the secret, and its sandboxes are found through refresh requests
and refusals. These operations do the following:

1. Read the lower rows without a lock to find the sandboxes, and the harness
   configs where the paragraphs below need them.
2. Lock the harness configs, the sandboxes, and then the lower rows, in order.
3. Read the lower rows again under the locks, and decide from that read.
4. If the second read names a sandbox or a harness config that is not locked,
   roll back and start again. After a few attempts, answer 503 and ask the
   caller to retry. Nothing has been written.

The answer is 503 and not 409 because clients already give a 409 a meaning.
The console takes any 409 from the route that renews a secret's value as
"somebody else renewed it first". It would drop the new value and report a
success, and released CLIs would do the same. The console shows a 503 from
that route as a failed renewal, and the request stays open.

The set of sandboxes must also not grow after the second read. It has two
sources, and each needs a lock:

- **Requests and refusals of the secret.** Filing a refresh request, moving
  one to another sandbox, and recording a refusal lock the secret `FOR SHARE`
  before they write.
- **Sandboxes that show a refusal because of their harness config.** When a
  harness config owns a refused secret, every present sandbox on that config
  shows the refusal. An operation that adds or clears such a refusal locks the
  owning harness configs `FOR NO KEY UPDATE`, in group 4.
  A sandbox joins the set when it is created, when it changes its harness
  config, or when it is unarchived. Each of those locks the harness config
  `FOR SHARE` first, so it waits. §4 already requires that lock for the first
  two, and an unarchive now takes it too.

An operation on a secret with no refusal locks no harness config. Neither does
a repeated refusal that only raises a count. The sweep that clears old
refusals handles one secret in each transaction, so that it does not hold the
harness configs of many projects at once.

Only the operation that opened the transaction starts it again.
`Store.Transaction` never reruns its callback, because callbacks change
values that they captured.

### 4. A parent is locked `FOR UPDATE` only to delete it

Foreign key checks conflict with `FOR UPDATE` and do not conflict with
`FOR NO KEY UPDATE`. Two transactions that both take `FOR NO KEY UPDATE` still
wait for each other. So `projects`, `sandbox_provider_instances`, `pools`, and
`harness_configs` are locked `FOR NO KEY UPDATE` everywhere except in the
transaction that deletes the row. This includes `lockProject`,
`Store.LockProject`, `lockProjectRow`, `SetDefaultProjectForUser`,
`LockHarnessConfig`, the pool heartbeat, and `GetPool` in a transaction.

Some callers relied on `FOR UPDATE` to keep new child rows out. A writer that
adds a child now takes a lock that says so:

- `CreatePool` takes the project lock. The configuration file's apply decides
  from a provider's pools whether it may change the provider, and a pool must
  not appear in between.
- `CreateSandbox` locks its pool and its harness configs `FOR SHARE` before
  the insert. So does a change of a sandbox's pool or harness config, before
  it locks the sandbox. That change no longer needs `NOWAIT`, or the 409 that
  `NOWAIT` can return today.

§6 keeps `FOR UPDATE` in two of these places during an upgrade.

**A rename** of a pool or a harness config needs one more step. `name` is in a
unique index, so an update that changes it takes a lock as strong as
`FOR UPDATE`, whatever lock was requested before. The rename does this:

1. Lock the pool or harness config `FOR NO KEY UPDATE`. From here no sandbox
   can join it, because joining needs `FOR SHARE`.
2. Lock its sandboxes in ID order.
3. Write the name, and then mark reconcile jobs.

A transaction that holds one of those sandboxes has finished before step 3, so
nothing that the rename waits for is waiting for the rename. A change to a
harness config's `slug` follows the same steps.

### 5. Tests check the order, not only the races

The store records the position of each lock that a transaction takes. A
transaction that goes back up the order fails its test, on every database,
SQLite included. A deadlock needs two transactions to meet at the right
moment, and an order mistake shows in one transaction alone.

A running server logs the mistake and continues. Failing the operation would
turn a rare deadlock into a certain error.

PostgreSQL race tests cover what one transaction cannot show. There is one for
each of these pairs, and each must pass without `40P01`:

- a report that records an event, against a delete of its sandbox, a pool
  rename, a harness config rename, and a move of the default project
- a denial of a secret request, against an archive and a delete
- a person's approval of a secret request, against an archive
- two approvals for one sandbox
- a new value for a secret, and a delete of the secret, against an approval
  that uses it
- both answers to a host trust request, against a delete
- a delete of a secret, against a revocation of a binding whose child has the
  lower ID
- a new value for a refused secret, against a create and an unarchive of a
  sandbox on the harness config that owns it, where the sandbox's latest event
  must not show the refusal
- a sandbox create, against a rename, where the new sandbox's latest event
  must have the new name
- a pool create, against a transaction that holds `Store.LockProject`

`server/internal/store/REVIEW.md` states the order of §2 and the rules of §2
to §4 once. They replace its separate ordering rules, except the rule on
delegations that §2 keeps. The reasons and past failures recorded there stay
where they still explain a rule.

### 6. Older servers keep working during an upgrade

An older server reads and writes `sandboxes.event_seq`. The column is handled
over three releases, on the schedule that ADR 26-12-31-025 §5 uses for the old
report columns:

1. This release adds the table. It takes the larger of the table's `seq` and
   the column as the latest event. Event numbers only grow, so the larger one
   is always the newer one, whichever server wrote it. While an older server
   is live, a new server also writes the column. It knows from
   `MembersBelow`, for which this release raises `model.ServerLevel`. If ADR
   26-12-31-025 ships in the same release, one new level covers both.
2. The next release copies the column into the table once at startup, where the
   column is larger. No other statement in it names the column.
3. The release after that runs the same copy, for a server that skipped a
   release, and drops the column.

Writing the column is the second write that §1 removes. So the deadlocks can
still happen until the last older server stops, as they can today. Older
servers also keep their old lock order until then.

Older servers do not take the explicit locks of §4 either. Their
`CreateSandbox` and `CreatePool` have only the foreign key check, which
`FOR UPDATE` blocks and `FOR NO KEY UPDATE` does not. So while an older server
is live, `Store.LockProject` and the first step of a rename still lock
`FOR UPDATE`. An older server then cannot add a pool while the configuration
file is applied, or a sandbox that a rename misses. An older server's
unarchive takes no lock on the harness config, so its sandbox's event can show
a refusal that was just cleared, until the next comparison described below.

An older server can return after the new servers have stopped writing the
column. When new servers see it, they bring the column up to date for all
sandboxes and write it again. Before that, the older server can replay an old
event as a sandbox's current state, skip an event because the sandbox matches
an old one, or prune a sandbox's latest event once it is a day old. The
comparison of sandboxes with their latest events, which every server start
makes, repairs a wrong or missing latest event. ADR 26-12-31-025 §4 makes the
same comparison every minute. A rollback has the same costs.

Before new servers see the returning one, they also use the weaker parent
locks. A sandbox that it creates during a rename can keep the old name in its
latest event until the same comparison. A pool that it creates while the
configuration file is applied can end up on a provider that the file has just
changed. That needs a server to return, and a pool create to meet an apply,
within the same moment, and it is accepted.

## Alternatives rejected

- **Fix each pair of transactions on its own.** This was the plan in #3103,
  #3117, #3118, and #3119. Each fix was tested and worked. But #3117 and #3119
  were found while fixing other pairs, and review found more. Each new writer
  would have to be checked against every other writer.
- **Only store the latest event elsewhere.** It fixes the five races in the
  table above and none that involve a request or a secret.
- **Only weaken the project lock.** Triage of #3103 showed that
  `FOR NO KEY UPDATE` alone makes a host trust approval deadlock with a
  delete, and lets a pool appear under `Store.LockProject`. It also cannot fix
  a rename, which takes the stronger lock when it writes `name`.
- **Run a transaction again after `40P01`.** PostgreSQL waits one second by
  default before it looks for a deadlock, so every case would cost the user
  that second. Callbacks change captured values and are not safe to run twice.
  It would also hide new order mistakes.
- **One lock per project for every write.** A project lock or an advisory lock
  taken first by every transaction would remove these deadlocks. Every report
  of every sandbox in a project would then wait for every other write in it.
  #3027 is about waits of that kind on a single sandbox.
- **Remove the foreign keys from `sandboxes`.** The second write would then
  lock nothing. The keys are also what stops a sandbox from being created in a
  project or pool that is being deleted.
- **Find the latest event from `sandbox_events` instead of storing its
  number.** A skill change is also an event of the sandbox, and it is not a
  snapshot of its state. The query would need a new column to tell them apart,
  and the replay, the prune, and the startup comparison would each search for
  the newest event of every sandbox.
- **Record events after the commit, or in a background job.** A server that
  stops in between would lose the event. ADR 26-10-29-316 §2 writes the event
  in the transaction of the change for that reason.
- **Rename first, and update the sandboxes' events in a later job.** It would
  shorten the rename's locks. The stream would show the old name for a time,
  and the other races would still need the order.

## Consequences

- Recording an event writes one small row in place of the wide `sandboxes`
  row.
- A new writer has one order to follow. A mistake in it fails an ordinary test
  on SQLite, without PostgreSQL and without a race.
- The order check sees only the code that tests run. A path with no test can
  still deadlock, and then the server's log is what shows it.
- Changing a secret's value locks every sandbox that waits for the value or
  shows a refusal of it, for the whole transaction. Today the locks are held
  only for the commit. Reports that change one of those sandboxes wait longer.
- A sandbox create waits for a transaction that writes its pool or harness
  config. Today it already waits for a heartbeat, which holds the pool
  `FOR UPDATE`. It will now also wait for the plain updates of a pool.
- A change to a sandbox's pool or harness config waits for a rename, where it
  could return 409 before.
- An operation on a secret can return 503 if the sandboxes or harness configs
  that it affects keep changing while it takes its locks. Refresh requests
  from new sandboxes, and new bindings of a refused secret to harness configs,
  can cause it. The person has to retry, and a value made by a command has to
  be made again.
- A new value for a refused secret makes creates, unarchives, and harness
  changes on the harness configs that own it wait until the value is saved.
- Revoking one binding of a secret waits for other writes of that secret and
  its bindings. Today only writes of the same tree wait.
- A delete of a sandbox takes its steps in a new order. It locks the secrets
  before it deletes the bindings, where it deletes the bindings first today,
  and it marks reconcile jobs last.
- `event_seq` stays in the schema for two more releases.

## Left to implementation

- How the store learns the position of a lock, and how it covers updates,
  deletes, and raw SQL. Foreign key checks are not visible to it as
  statements.
- The place in the order of any table that §2 does not name, such as
  `sandbox_secrets`. Each one that is locked together with others gets a place
  in `REVIEW.md`.
- How reconcile marks made at several points of one transaction end up in
  order.
- How often a server checks for older servers, and how it updates the column
  for one that returns.
- The number of attempts before the 503.
- How a transaction that works through several projects one by one, as the
  apply of the configuration file's providers does, locks all of them first.
- How `DeleteSecret` and `DeleteHarnessConfig` find their sandboxes before the
  first lock when they run inside a larger transaction.

## Revisit when

A `40P01` error appears on a deployment where every server runs the release
that carries this change. If its cause is not a mistake in the order, running
the transaction again is the option to reconsider.
