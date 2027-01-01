# 26-12-02-624 — A sandbox's skills live in their own table, and SQLite reclaims the pages it frees

- **Status**: Accepted with #1963 (amends [26-10-09-395](26-10-09-395-a-sandbox-may-be-created-with-skills.md)
  §2: where the server keeps a sandbox's skills, not what they are or how they
  reach the sandbox; §1’s automatic skill-body reads superseded by
  [26-12-07-386](26-12-07-386-sandbox-skill-bodies-are-loaded-on-request.md);
  the rejected alternative "Change the pragma in `discobox-ai/x` `gormdb`", and
  in §3 that the conversion and the vacuum are the server's own code, that
  `PRAGMA incremental_vacuum` is read to its end in one statement, and that a
  new database needs a `VACUUM`, superseded by
  [26-12-21-349](26-12-21-349-gormdb-reclaims-sqlite-free-pages-and-a-files-owner-says-when.md);
  §4, which keeps `agent_status` in the `sandboxes` row, superseded by
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md))
- **Date**: 2026-12-02
- **Issue**: [#1955](https://github.com/discobox-ai/discobox/issues/1955)
- **Relates to**: [26-10-09-395](26-10-09-395-a-sandbox-may-be-created-with-skills.md)
  §2 (skills are create-time spec, in the manifest's fingerprint);
  [26-11-18-649](26-11-18-649-a-boxs-manager-publishes-versioned-skills.md)
  (skills published to a running box, kept in tables of their own);
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §4 (the events' retention, the server's bulk delete).

## Context

`sandboxes.skills` holds a sandbox's create-time skills inline, as JSON: up to
1 MiB a row, ~180 KB on average on a long-running server's database, where it
was 35 MB of the table's 39 MB. A sandbox's row is written many times a
minute: its agent status and `last_active_at` with every report, its observed
state, its generation. SQLite stores a row larger than a page as a chain of
overflow pages and rewrites the record, chain included, whenever an `UPDATE`
changes its size, which nearly every agent-status report does. One report on a
sandbox with ~180 KB of skills writes 48 pages; the same report on one with
none writes 2. `UPDATE`'s column list does not help: the store already leaves
`skills` out of every write but the insert (`sandboxSkillColumns`).

That database file was 1.21 GB, of which 1.12 GB (92%) was free pages. SQLite
runs with `auto_vacuum` off (`discobox-ai/x` `gormdb`), and nothing runs
`VACUUM`, so a page once freed stays in the file for good. Overflow churn
mostly reuses the pages it frees. The free list's bulk more likely comes from
deletes that are not followed by as many inserts: the events' retention
(`PruneSandboxEvents`) and hard-deleted sandboxes. That is not confirmed
against the reporting database. Whatever the cause, nothing gives freed space
back.

## Decision

### 1. A sandbox's skills are a row of `sandbox_skills`, keyed by its id

`sandbox_skills` has two columns: `sandbox_id`, the primary key, and `skills`,
the same JSON `sandboxes.skills` held. A sandbox created with skills gets one
row, inserted in its create's transaction. A sandbox without skills gets none.
Its hard delete removes the row in the same transaction. There is no foreign
key: SQLite rebuilds `sandboxes` for some schema changes, and a cascading key
would empty `sandbox_skills` on such a rebuild.

`SandboxManifest.Skills` stays in the manifest, with no column of its own
(`gorm:"-"`), so the fingerprint is computed from exactly what it was computed
from before and no container is rebuilt. Skills stay fixed at create, as
26-10-09-395 §2 says. Only the place they are kept changes.

A pending harness change, which waits in the sandbox's row as JSON of the
whole proposed manifest, carries no skills: a harness change never changes
them, and applying it keeps the sandbox's own.

A read of one sandbox (`GetSandbox`, `GetSandboxByID`, `GetSandboxByName`,
`FindSandboxByIDPrefix`) loads them from `sandbox_skills`. It does so only when
the row's `skill_names` names any, so a sandbox without skills costs no second
query. A listing leaves them unloaded, as it does now, and answers with
`skill_names`.

### 2. The upgrade moves the column, once

Before `AutoMigrate`, while `sandboxes.skills` still exists, one statement
copies every sandbox's stored skills, as they are, into a `sandbox_skills`
row, keeping a row already there. A sandbox whose `skill_names` were never
recorded gets them; one whose skills do not decode is logged and left without
names, as it read before, and never fails the start. Then the column is
dropped (`dropRetiredColumn`). A start that dies before the drop copies again
and changes nothing, and once the column is gone the step does nothing. A read
gives back the same skills, so the fingerprint of every sandbox created with
them is unchanged.

### 3. A SQLite database runs `auto_vacuum = INCREMENTAL`

`Migrate` ends by checking `PRAGMA auto_vacuum` on a database the `sqlite`
driver opened, and the event prune asks the same question of the same
predicate. Where it is not `INCREMENTAL`, it sets it and runs `VACUUM`
once, which is the only way a file whose first page is written switches
modes. A new database is such a file too: the journal mode set when it is
opened writes that page. On a new database the `VACUUM` copies a schema and
nothing else. On one from before, it rewrites the live data into a fresh file
and copies it back through the WAL, which needs free disk of up to twice the
database's size, part of it in the temporary directory; the WAL is truncated
after, and the switch is logged with the size before and after. It runs once,
on the start that upgrades. A `VACUUM` that fails, on a disk too full to copy
the file, is logged and the start goes on: the database works as it did, only
without its pages given back, and the next start tries again. Failing the
start would fail every start the same way.

From then on, freed pages are given back with `PRAGMA incremental_vacuum`,
read to its end (SQLite frees one page each time the statement is stepped):

- after every event prune that removed rows, the server's one recurring bulk
  delete;
- on every start, at the end of `Migrate`, for what anything else freed (a
  sandbox's hard delete) since the last.

A Turso database, local or synced, is left as it is: it opens through a
driver of its own, over an engine whose vacuum this server does not rely on.
Postgres reclaims space with its own autovacuum.

### 4. `agent_status` stays in the `sandboxes` row

It changes with the row's most frequent write, the agent-status report. In a
table of its own, each report would write two rows instead of one, and the
report already rewrites the status. The state writes that do not change it
rewrite it with the row. Up to 45 KB is a few overflow pages, which is not
the cost the skills were. Revisit if a typical status, rather than the
largest, grows past a page (4 KB).

### 5. `secret_binding_events.binding` keeps its copy

An event records the binding as it stood after the change, or before a delete
or expiry. That snapshot is the history: a reference to the binding would
show its current state, or nothing once it is deleted. An event is inserted
once and never updated, so its size costs space, not write amplification.
Revisit with a retention for binding events if the table's growth matters.

## Alternatives rejected

- **Skills content-addressed by digest, shared between sandboxes.** A person
  who creates every box with `--user-skills` would store one copy rather than
  one per box. But a shared row needs a collector, which deletes a set no
  sandbox names. On Postgres that delete races a create that found the set
  just before it went, unless every create and delete locks the set's row.
  The space it saves (35 MB on the largest database reported) is not the
  problem. Write amplification and an unreclaimed free list are, and a table
  keyed by sandbox fixes both without a collector.
- **Keep the column and rely on `Omit`.** That is what the store does now, and
  it cannot work: SQLite rewrites the whole record when its size changes,
  whichever columns the `UPDATE` names.
- **`auto_vacuum = FULL`.** It truncates on every commit, so the file never
  holds free pages. But it moves pages at every commit that frees any, which
  adds writes to the hot path this ADR is removing writes from. It also
  fragments the file more than an incremental pass run at a quiet moment.
- **A periodic `VACUUM` with no `auto_vacuum` mode.** A full `VACUUM` copies the
  whole database and holds the write lock while it does, which would stall
  every report for as long as it takes. `incremental_vacuum` returns free pages
  from the end of the file only, with a short lock.
- **Change the pragma in `discobox-ai/x` `gormdb`.** Setting `auto_vacuum` at
  open has no effect on an existing file without a `VACUUM`. The switch belongs
  to the upgrade that runs it, and that is `Migrate`'s.

## Consequences

- Every create of a sandbox with skills writes two rows. Every read of one
  sandbox that has skills reads two rows.
- An agent-status report, state report or other write to a sandbox with
  skills writes as many pages as one without them.
- A new read of one sandbox has to load its skills the way the others do. A
  read that does not gets none, with no error, and a fingerprint without them
  would rebuild the sandbox's container.
- The first start after the upgrade runs one `VACUUM` on a SQLite database.
  That start takes longer, more so on a large file, and needs free disk of up
  to twice the database's size.
- A SQLite database's file shrinks back after event retention runs, instead of
  holding every page it ever used.
- Whatever filled and then freed the reporting database's ~1 GB is not
  identified here. Reclamation returns it whatever the cause.
