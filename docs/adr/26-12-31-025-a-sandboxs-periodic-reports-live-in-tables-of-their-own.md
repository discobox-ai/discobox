# 26-12-31-025 — A sandbox's periodic reports live in tables of their own, and its row changes only when a fact does

- **Status**: Accepted. It supersedes
  [26-12-02-624](26-12-02-624-a-sandboxs-skills-live-in-their-own-table-and-sqlite-reclaims-freed-pages.md)
  §4, which keeps `agent_status` in the `sandboxes` row. It amends
  [26-12-07-683](26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)
  §1, by removing one member from the report that the full view serves. It
  amends
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §2, so that a report that changes no fact is not compared with the
  sandbox's latest event. It amends
  [0030](0030-pool-agent-polls-and-pushes-sandbox-agent-status.md), which
  keeps the reported status on the `Sandbox` row, and
  [26-12-12-853](26-12-12-853-a-power-operation-fails-on-silence-not-elapsed-time-and-an-unknown-outcome-is-stalled-not-failed.md)
  §5, which keeps the order of power operation reports in three columns of
  that row. It narrows
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7 for one release: rolling back past it one server at a time still works,
  but loses the data that §5 names.
- **Date**: 2026-12-31
  Accepted by merging #3032, 2027-01-01
- **Issue**: [#3027](https://github.com/discobox-ai/discobox/issues/3027)
- **Relates to**: [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §10 on the order of state reports, and
  [26-12-18-506](26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
  §3, whose move of old columns also repeats while an older server is live.

## Context

A pool agent sends the server three kinds of periodic report about each
sandbox. Each kind writes the sandbox's row in `sandboxes`, even when it
says the same as the report before it.

| Report | Interval | What it writes on every report |
| --- | --- | --- |
| Agent status (`UpdateSandboxAgentStatus`, then `UpdateSandboxMeta`) | 15 seconds | `agent_status`, `agent_status_observed_at`, `agent_probe_at`, `meta_observed_at`, and `last_active_at` while a client is attached |
| Resources (`UpdateSandboxResources`) | 30 seconds | `resources`, `resources_observed_at` |
| Runtime state (`ApplySandboxStateReports`) | 60 seconds for all of a pool's sandboxes, and on each transition | `state_reported_at`, `state_report_boot`, `state_report_seq`, and the same three values for the power operation |

The resource report also carries model usage, which
`RecordSandboxModelUsage` writes to `sandboxes.model_usage`.
[#3030](https://github.com/discobox-ai/discobox/issues/3030) moves model
usage off the row in its own change. This ADR does not decide it.

#3027 measured a PostgreSQL database with 364 ready sandboxes. The mean
`agent_status` was 13.5 KB, or 4.9 KB as stored after compression. The mean
row was about 23 KB. The table took about 30 updates a second, 18 of them
for model usage. Reports for the same sandbox waited for each other's row
locks. The issue does not give the median `agent_status`.

Two of the causes are not visible in the columns:

- The process list in `agent_status` is a second copy. It is inside the
  report's `resources` member, which holds raw counters for the pool agent.
  The pool agent computes rates from the counters and reports them, with the
  busiest processes, in the resource report. Nothing in the server or the
  CLI reads `agentStatus.resources`.
- A report locks the row even when it only checks for a change. The agent
  status and state writers ask the event recorder to compare the sandbox
  with its latest event, and the recorder reads the row with
  `SELECT ... FOR UPDATE`. A state report that covers a whole pool locks the
  rows of all the pool's sandboxes.

ADR 26-12-02-624 §4 kept `agent_status` in the row because a separate table
would make each report write two rows. It said to revisit that if a typical
status grew past 4 KB. ADR 26-12-07-683 §3 judges "typical" by the median.
The median is unknown, so this ADR does not claim that the condition is met.
It rests on two costs that §4 did not weigh: the lock waits between reports,
and the reads of `sandboxes` that fetch a report they do not use. §4's own
objection does not apply to the decision below, because a report that
changes no fact writes one row, and it is not the `sandboxes` row.

## Decision

### 1. Each kind of report has its own table, with one row per sandbox

Three tables are added. Each has `sandbox_id` as its primary key and no
other index. None has a foreign key, for the reason in ADR 26-12-02-624 §1.

| Table | Holds | Written by |
| --- | --- | --- |
| `sandbox_agent_reports` | The agent status document, when it was observed, when the pool probed for it, when its name, description and tags were observed, and the last client access it reported | The agent status report |
| `sandbox_resource_reports` | The resource document and when it was observed | The resource report |
| `sandbox_state_watermarks` | The time, the agent boot, and the sequence number of the last accepted state report, and the same three for the power operation | The state report |

Each table has one writer, so two kinds of report never wait for each
other. A resource report no longer touches `sandboxes`.

Creating a sandbox inserts its three rows in the same transaction. A report
updates its row and never inserts one, except as §5 describes. A report that
finds no row and no sandbox is skipped, as a report for a deleted sandbox is
today.

### 2. The server does not store the raw process counters

The server removes the `resources` member from an agent status report before
it stores the report. It does this on receipt, so it works with every
version of the sandbox agent and the pool agent.

`runtime.agentStatus.resources` therefore disappears from the API's full
view and from the single-sandbox GET. `runtime.resources` still serves the
sandbox's CPU, memory, and busiest processes. Every other member of
`runtime.agentStatus` is stored and served as it is now.

### 3. The `sandboxes` row keeps the facts the server acts on

The row gains one nullable JSON column, `agent_facts`. It holds only what
the server reads from an agent status to record events, compute the display
state, or decide on a power change:

- the primary terminal's title, only while nobody has named the sandbox,
  because the title is then the sandbox's name
- the primary program's state, its app, and what it is blocked on
- whether provisioning is ready, and whether it failed
- the last out-of-memory kill and the count of kills
- the power-down that the sandbox asks for, and its next wake time

The document holds no observation time, so two reports that say the same
thing produce equal documents. The server writes the column only when the
document differs from the stored one. `agent_unreachable` and
`agent_status_earlier_run` stay in the row, and are also written only when
they change. An edit that removes a sandbox's name computes `agent_facts`
again from the stored report, to bring the title back.

Everything else that reads the agent status needs only the stored report:
the API's own fields, the program's message, the installed skills, and
whether the agent honors sign-ins.

`agent_status` and `resources` leave `model.Sandbox`. Code that serves a
sandbox through the API takes the reports as a separate argument, so a
caller that did not load them fails to compile. A listing loads the reports
of all its sandboxes in a fixed number of queries, never one per sandbox.
Reconcilers and ownership checks do not load them.

### 4. A report that changes no fact neither writes nor locks the `sandboxes` row

**Agent status.** The transaction first updates the sandbox's row in
`sandbox_agent_reports`. That row's lock puts the sandbox's status reports in
order. The transaction then reads `agent_facts` and the related columns from
`sandboxes` without a lock. If they match the report, it commits. If they
differ, it updates `sandboxes` and records an event, as it does today.

**Order against power transitions.** `sandboxes.agent_probe_at` stays, with
a narrower meaning: the time of the last power transition. Only a power
transition writes it. A status is accepted only if its probe is no older
than both that time and the last probe in `sandbox_agent_reports`. A status
that is refused changes neither table.

**Name, description, and tags.** They are recorded in the status report's
transaction, and only when they differ from the row. A report that repeats
them moves the observation time in `sandbox_agent_reports` alone. A report
or an edit is compared with the later of that time and
`sandboxes.meta_observed_at`, so an old poll still cannot undo a newer edit.

**Last activity.** The access time that a report carries is kept in
`sandbox_agent_reports`. `sandboxes.last_active_at` keeps the times that the
reconciler sets when it starts a sandbox. The API serves the later of the
two as `lastActiveAt`.

**State reports.** The transaction locks the `sandbox_state_watermarks` rows
that the report covers, in ID order, in place of the `sandboxes` rows. It
reads the `sandboxes` rows without a lock and finds those that the report
would change. It locks only those, in ID order, reads them again, decides
again from what it read, and writes them. The rule for accepting a report
does not change. A sandbox that is missing from a complete report is still
handed to the reconciler when its row does not change. The API's
`stateReportedAt` is served from the watermark.

**Lock order.** A transaction that needs both a report row and the
`sandboxes` row locks the report row first. One that needs several report
rows locks them in one fixed order of tables. Deleting a sandbox follows the
same rule: it locks the three report rows, then the sandbox, then deletes
all four. The one exception is a transaction that creates the report rows
(§5). It locks the sandbox first. If it then finds that another transaction
has created the rows, it ends and starts again in the usual order.

**Correcting events.** Today the next state report, within about 60 seconds,
corrects an event that does not match its sandbox, because every report is
compared. One known case depends on that. When a binding or a sign-in changes
which harness configs own a secret, the store does not record an event for
the sandboxes whose refusals change (`server/internal/store/DESIGN.md`, on
`noteRejectionsTx`). To keep the correction, one server at a time compares
every sandbox with its latest event once a minute. It uses the comparison
that every server start makes (`BackfillSandboxEvents`), which reads without
locks and locks only the sandboxes that do not match.

### 5. Data moves after the last older server is gone, and the move tolerates one that returns

An older server reads and writes the old columns, so a sandbox's data does
not move while one is live. The release that carries this change raises
`model.ServerLevel`, and `MembersBelow` lists the live servers below it.

That list is true only when it is read. An older server whose lease lapsed is
not on it and can renew the lease later, and an older build can be started
again. So the rules below also cover an older server that returns after
sandboxes have moved.

**What marks a moved sandbox.** A sandbox has moved when its report rows
exist. No other flag records progress, so a server that dies partway loses
nothing.

**At startup**, the migration adds the tables and `agent_facts`, and drops
nothing. It moves no sandbox. For sandboxes that have already moved, it runs
the merge described below, before `BackfillSandboxEvents` reads
`agent_facts`.

**A sandbox that has not moved** is handled as it is today, by old and new
servers alike: both use the old columns, and its events are computed from
`agent_status`. This includes sandboxes created while an older server is
live, by any server.

**The move.** Once no older server is live, a sandbox is moved by its next
report or by the pass described below, whichever is first. The transaction
locks the sandbox, copies the old columns into the three tables without the
raw counters, computes `agent_facts`, and clears the two documents,
`agent_status` and `resources`, with their observation times. It leaves the
old state report columns as they are. They are small, and they stop an older
server that returns from accepting a report from before the move.

**The merge.** An older server that returns writes a moved sandbox's old
columns. For each kind of report, the merge compares the old columns with the
report row and keeps the later copy. A sandbox whose report rows are already
the later copy is not written. The later agent status or resource document is the one with the
later observation time. The later state report is the one that today's rule
for accepting state reports would accept over the other. The merge then
computes `agent_facts` from the document it kept. It clears any old documents
only if no older server is live, so that it does not take them from a server
that still reads them.

**The pass.** One server at a time runs a pass at its start and every minute,
for as long as it runs this release. The pass moves sandboxes if no older
server is live, merges those that need it, and deletes report rows whose
sandbox no longer exists, which is what an older server leaves when it
deletes a moved sandbox. It works in small batches. It is what moves a
stopped sandbox, which sends no more reports. It then makes §4's comparison
of events, but skips it while an older server is live. Otherwise the two
releases would keep replacing each other's events.

**What a returning older server costs.** Until it stops:

- It serves a moved sandbox without its agent status and resources until the
  sandbox's next report reaches it. A stopped sandbox sends none.
- An event that it records can lack the program's state, the title, or the
  last out-of-memory kill. The first pass after it stops corrects the event.
- It may accept a state report that is older than one a new server accepted
  after the move. The next complete report, within 60 seconds, corrects the
  runtime state.
- Reports that it receives reach new servers at the next pass, within a
  minute.

**Rolling back** one server at a time has the same costs. After it, the older
release shows no agent status or resources for a sandbox that was stopped
when it moved, until that sandbox runs again. A second upgrade merges what
the older release wrote, by the rules above.

**The old columns go two releases later.** They are `agent_status`,
`agent_status_observed_at`, `resources`, `resources_observed_at`, and the six
state and power operation report columns.

1. This release reads and writes them as described above.
2. The next release runs the move and the merge once at startup, for any
   sandbox that is left. No other statement in it names the columns.
3. The release after that runs the same startup step, for a server that
   skipped the release before, and drops the columns.

Dropping them in the next release would break servers of this release that
are still running beside it, because their statements name the columns.

SQLite has one server, so its sandboxes move when that server starts.

## Alternatives rejected

- **One table for every report.** It needs one join and one row to create.
  But the status, resource, and state reports of a sandbox would still lock
  the same row, which is one of the problems in #3027. On SQLite, each
  report would also rewrite the other reports' documents.
- **Keep only the summary and discard the full report.** The API serves the
  report's ports, Git sources, provisioning detail, and sessions, including
  for a stopped sandbox, whose agent cannot be asked again.
- **Only remove the raw process counters.** This is the smallest change and
  probably most of the row's size. Every report would still write and lock
  the `sandboxes` row.
- **Skip the write when the status is unchanged, and keep the column.** The
  document contains its own observation time, so it always differs. If the
  comparison ignored that time, the API would show a live sandbox's report
  as old.
- **Move the agent status and leave the report times.** `agent_probe_at`,
  `meta_observed_at`, and the state report's time and sequence number change
  with every report. The row would be smaller but updated as often.
- **One watermark per pool for complete state reports.** It would replace
  one small write per sandbox per minute with one per pool. A sandbox would
  then have two watermarks to compare, and a complete report does not cover
  the sandboxes it names as unread. The saving is about six small updates a
  second for 364 sandboxes.
- **Hold the reports in server memory.** Several servers share the database,
  and a pool's reports can reach any of them. The last report of a stopped
  sandbox must also survive a restart.
- **Write both the old columns and the new tables during the upgrade.** A
  report that reached an older server would update only the old columns.
  Every new server would have to compare the two copies on each read and
  each event. Using only the old columns until the last older server is gone
  keeps one copy at every moment.
- **Move over two releases.** The first release would read moved sandboxes
  and move none, and the next would move them. An older server that returned
  would then always understand what it read, and a rollback would lose
  nothing. But the row would keep its size, its updates, and its locks for
  another release, and the server in #3027 is already close to unusable. The
  costs of one release are short, except that a rollback loses the last
  report of stopped sandboxes.
- **Record events from binding and sign-in changes, with no regular
  comparison.** It would fix the one known case. Any other writer that fails
  to record a change would leave a wrong event until the sandbox changes or a
  server starts.
- **Copy every sandbox in the startup migration.** An older server that is
  still live would then find empty or stale columns, and would record events
  that report the wrong program state.

## Consequences

- An unchanged report updates one row in a table with no secondary index. A
  report that changes a fact updates that row and the `sandboxes` row.
- Updates to `sandboxes` follow real changes. Two real changes to one
  sandbox can still wait for each other, so #3027's check for lock waits may
  very rarely find one.
- An unnamed sandbox whose program keeps changing its window title still
  updates its row with each new title. Each of those updates already records
  an event today, because the title is the sandbox's name.
- The status documents still cause writes to out-of-line storage every 15
  seconds, now in `sandbox_agent_reports`, and without the raw counters.
- Serving sandboxes through the API costs more queries. Every other read of
  a sandbox is cheaper.
- A sandbox and its reports are read by separate queries, so one response
  can combine a row with a report that is slightly newer.
- An event that is missing or wrong is still corrected within about a minute.
  Once a minute, one server reads the event columns of every sandbox to do
  it.
- A state report can miss a change that another transaction commits while
  the report is being applied. The next complete report, up to 60 seconds
  later, applies it.
- The row does not shrink during an upgrade until every older server has
  stopped.
- The old columns stay in the schema for two more releases.
- A new server-side use of the agent status must either add a fact to
  `agent_facts` or load the report. A fact that changes on every report must
  not be added, because it would bring back the constant updates.

## Left to implementation

- How servers of two later releases avoid overwriting each other's
  `agent_facts` when one of them knows a fact that the other does not, and
  how a stopped sandbox gains a new fact. Its stored report has the data.
- The exact column names and the batch size.
- Whether the index on `last_active_at` is dropped. No store query uses it.
- The implementation's pull request records the median and mean size of
  `agent_status` before and after the change, and #3027's three acceptance
  measurements.
