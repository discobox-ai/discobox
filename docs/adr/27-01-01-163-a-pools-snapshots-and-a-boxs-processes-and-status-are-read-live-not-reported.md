# 27-01-01-163 — A pool's snapshots, and a box's processes and status, are read live and not reported

- **Status**: Proposed. It would amend
  [26-11-17-316](26-11-17-316-a-pool-reports-its-snapshots-and-each-box-what-it-started-from.md)
  §§1, 4 and 7 and
  [26-11-23-004](26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
  §§2 and 7, which put a pool's snapshots and builds on its resource report.
  It would amend
  [0071](0071-resource-accounting-is-a-pool-agent-differenced-report.md) §3,
  which puts each sandbox's busiest processes on the same report.
- **Date**: 2027-01-01
- **Issue**: [#3109](https://github.com/discobox-ai/discobox/issues/3109)
- **Relates to**:
  [26-12-15-192](26-12-15-192-a-box-streams-its-execs-and-hooks-to-a-watcher.md),
  the live stream of one box, which this leaves as it is;
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md),
  which defines a read that never starts a box;
  [26-11-18-571](26-11-18-571-a-server-routes-path-says-who-answers-it-and-nothing-is-under-api.md),
  which decides where a route goes;
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
  and
  [27-01-01-612](27-01-01-612-a-cli-asks-for-a-compact-sandbox-listing-and-an-older-cli-keeps-the-full-one.md),
  which cover the agent status report, the inventory, and the listing.

## Context

Pools send the server data that is shown for one box or one pool at a time,
and the server stores all of it. Issue #3109 measured this on a server with
448 boxes and 4 pools. The agent status report and the inventory are the
largest part. #3105 is reducing both, and #3104 is reducing the listing. This
ADR covers what those two pull requests leave. The code described here is at
`4b357115d`.

**Snapshots.** Every 30 seconds, `poolResourceReporter.report`
(`pool-agent/resourcereport.go`) lists the pool's snapshots and adds them to
the resource report. They are 97% of the pool's part of that report, which is
17 to 32 KB. For 4 pools that is about 2 to 4 KB/s, so the traffic is small.
The larger cost is on the server. It rewrites the whole document on the pool's
row at every report, and returns it from every read of a pool. The console
reads the list of pools on each refresh to draw its CPU, memory and disk
totals, and uses none of the snapshots in it.

The server makes no decision from the snapshots. Their readers are:

- `discobox admin pool get`
- `discobox admin box ls --snapshot-builds`
- `discobox admin pool snapshot logs` and `exec`, which find a build's full
  key from the short one that a person types
- the console's "pool snapshots" and "started from" cards
- `discobox admin box get`, which names the plan of the snapshot that the box
  started from

**Processes.** The same report carries up to five processes by CPU and five by
memory for each box, with their command lines. `discobox admin pool resources
--processes` and `discobox admin box resources` print them. Nothing else reads
them.

The sandbox agent reports each process's total CPU time since it started, not
a rate. One read of a box therefore cannot say which process is busy now. The
pool agent polls every running box's status each 15 seconds and keeps the
newest sample. At each resource report it compares that sample with the one
from the previous report, computes the rates, and ranks the processes. It does
this to compute each box's CPU rate too, which the report keeps. The ranked list
already exists in the pool agent's memory, whether or not it is sent.

**The rest of a box's status.** The console's header shows the ports of the box
in focus. The create and attach commands show which feature is being
provisioned. Both read a copy of the sandbox agent's `/status` that the server
stored. #3109 asks for that detail to stop being reported. The sandbox agent
serves `/status` to the pool agent only, so a client has no other way to get
it.

## Decision

### 1. A box's status can be read through the relay

The server adds `GET /projects/{p}/sandboxes/{s}/agent/status`. It forwards to
the sandbox agent's existing `/status`, through the pool agent, in the same way
as `agent/watch`.

- **It never starts a box.** It is an `observe` read. A box that is stopped, or
  whose agent is not answering yet, returns 409. A box whose agent is up and is
  still provisioning its features can be read.
- **It returns the box's document as the box wrote it.** The server's API
  describes the document as an open object, as it does for
  `runtime.agentStatus`. Boxes keep the agent version they were made with, so a
  closed schema would make a client reject a field from a newer agent.
- **It needs the same permission as `agent/watch`**: a member on their own
  box, or an admin on any box. A box may read the status of a box it created, as it may read that
  box's execs.
- **The server asks for the `status:read` scope**, which the sandbox agent
  already requires for `/status`. No sandbox agent changes, so the route works
  for every running box as soon as the pool agent forwards it.

A client that shows one running box reads its ports, the progress of each
feature, and the state of each source here. ADR 26-12-31-025 decides which of
those fields leave the report. This ADR decides where a client reads the ones
that do.

### 2. The pool agent keeps the ranked processes and answers for them

The pool agent goes on computing the process ranking at each resource report,
as ADR 0071 §§2 and 3 describe. It keeps the latest result in memory and stops
sending it. CPU, memory, disk and the process count stay in the report.

The server adds two routes and answers both by asking the pool agent:

| Route | Returns | Who may read it |
| --- | --- | --- |
| `GET /projects/{p}/sandboxes/{s}/processes` | One box's ranked processes | A member on their own box, an admin on any |
| `GET /projects/{p}/pools/{pool}/processes` | The same for every running box in the pool, in one response | An admin |

Each box's entry carries the time of its sample and the length of the window
that its rates cover. The figures are as old as the ones shown today, or
newer. The sample is at most about 45 seconds old, and there is no delay to
store it. The CLI shows the sample's age, as it does now.

These reads do not reach the box and do not start it. A box that is not running
returns 409 from the first route and is left out of the second. After a pool
agent restarts, a box has no entry until the first report, and has no rates
until the second. Both are shown as "not measured yet", never as zero.

`discobox admin box resources` uses the first route and `discobox admin pool
resources --processes` uses the second. Their totals still come from the
report, so they still print for a pool that cannot be reached.

### 3. Snapshots are read from the pool when someone asks

The pool agent stops putting `snapshots` on its report. The server adds `GET
/projects/{p}/pools/{pool}/snapshots`, which asks the pool agent to list them
at that moment. The response is the object that the report carries today:
`held`, `building` and `failed`, with the same fields. The permission is the
one for reading a pool today, which is view.

The server stores none of it. If the pool agent cannot list its snapshots, the
route returns the error.

Each reader named in Context moves to this route:

- A command or card about one pool makes one extra request.
- `discobox admin box ls --snapshot-builds` asks the project's pools at the
  same time. It prints the builds it gets and names each pool that did not
  answer.
- `discobox admin pool get` prints the rest of the pool when this request
  fails, and gives the reason on its `SNAPSHOTS` line. With `-o json`, the CLI
  puts the response at `resources.snapshots`, where scripts read it today.

What each box started from stays on the state report (ADR 26-11-17-316 §5).

### 4. The server drops both fields from a report that still has them

A server that has the new routes removes `snapshots` and each box's
`processes` from a resource report before storing it. It therefore stops
storing them at once, without waiting for its pool agents to be upgraded. The
next report replaces the stored copies, so there is no migration.

| Combination | Result |
| --- | --- |
| New CLI, older server | The routes return 404. The CLI reads the fields from the stored report, as it does today. |
| New server, pool agent not upgraded yet | The server says that the pool's agent does not support the read yet. The server upgrades its pools' agents itself, so this is short. |
| Older CLI, new server | Snapshots show as "not reported" and processes are missing. `admin pool snapshot logs` and `exec` fail, because the older CLI finds the build's key in the report. Upgrading the CLI fixes all of these. |

## Alternatives rejected

**Send status and resource events on `agent/watch`.** The client would hold one
stream. Rejected for three reasons. A command that prints once needs one
answer, not a stream. Boxes keep their agent version, so every existing box
would lack the events until it was upgraded, while all of them already serve
`/status`. The events would also carry CPU totals, so they would not give a
process's rate without a second event.

**Have the pool agent take two new samples for each request.** The issue's
comments recommended this. The figures would be newer. Rejected because the
caller would wait for the time between the samples, and a short wait gives
noisy rates. Each box would also be measured over its own window, so a
pool-wide ranking would not compare like with like, which is the reason for ADR
0071 §2. The ranking that the pool agent already holds has neither problem.

**Have the client take the two samples through `agent/status`.** This needs no
new route for processes. Rejected because `admin pool resources --processes`
would make two requests to every box in the pool, and every client would need
its own copy of the ranking code.

**Have the sandbox agent compute the rates.** One `/status` would then be
enough. Rejected because the sandbox agent would have to keep samples between
requests, which ADR 0071 §3 avoids, and because existing boxes would not have
it until they were upgraded.

**Send snapshots only when they change.** The server would keep a copy to show
while the pool is unreachable. Rejected because the list changes for reasons
that matter to nobody: a count of boxes, a last-used time, and each step of a
build. The pool agent would need rules for which changes count, and a way to
send the list again after a lost report. The server would still store a document
that it never uses.

**Have the server fill `Pool.resources.snapshots` with a live read.** No client
would change. Rejected because reading a pool would then fail or wait whenever
the pool agent did not answer. That is when a person most needs to read the
pool's row.

## Consequences

- The pool's part of the resource report falls from 17 to 32 KB to about 1 KB,
  and the server no longer writes or returns the rest.
- **Snapshots and processes cannot be seen while the pool is unreachable.**
  Today the server shows the last report. A stopped box no longer shows the
  processes it had when it stopped.
- **Fewer people can read a box's processes and live status.** Today anyone who
  can view the project can read both for any box, process command lines
  included. A command line can contain a secret. After this change a member
  reads them for their own boxes, and an admin for every box. Someone who can
  only view the project no longer sees a box's ports in the console, once ADR
  26-12-31-025 takes the ports off the report.
- A snapshot build's state is current when it is read, instead of up to 30
  seconds old.
- Each refresh of the console makes one more request, for the box in focus. It
  runs `git status` in that box. The sandbox agent shares one computation
  between requests that arrive together, including the pool agent's.
- The pool agent answers two kinds of read, snapshots and processes, and
  forwards `/status`. The server gains four routes. `pool-agent/DESIGN.md`,
  `server/DESIGN.md`, and the pools package's `DESIGN.md` change with the code.

## Open for implementation

- The names of the fields in the two process responses.
- How long the server waits for a pool agent, and whether the pool agent shares
  one snapshot listing between requests that arrive together.
- Whether the console reads `agent/status` on every refresh of its list or less
  often.

## Deferred

**Status events on `agent/watch`.** Add them when a client needs to show a
port or a provisioning step within a second of the change, or when the
console's reads of `agent/status` show up as load in the box.
