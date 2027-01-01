# 27-01-01-163 — A pool's snapshots, and a box's processes and status, are read live and not reported

- **Status**: Accepted. It amends
  [26-11-17-316](26-11-17-316-a-pool-reports-its-snapshots-and-each-box-what-it-started-from.md)
  §§1, 4 and 7 and
  [26-11-23-004](26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
  §§2 and 7, which put a pool's snapshots and builds on its resource report.
  It amends
  [0071](0071-resource-accounting-is-a-pool-agent-differenced-report.md) §3,
  which puts each sandbox's busiest processes on the same report.
- **Date**: 2027-01-01

  Accepted by merging #3110, 2027-01-01. Amended the same day, before any of it
  was built: §1 is not built ([Amendment](#amendment-1-is-not-built)).

- **Issue**: [#3109](https://github.com/discobox-ai/discobox/issues/3109)
- **Relates to**:
  [26-12-15-192](26-12-15-192-a-box-streams-its-execs-and-hooks-to-a-watcher.md),
  the live stream of one box, which this leaves as it is;
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md),
  which defines a read that never starts a box;
  [26-11-18-571](26-11-18-571-a-server-routes-path-says-who-answers-it-and-nothing-is-under-api.md)
  and
  [26-12-18-589](26-12-18-589-every-server-api-route-is-under-one-api-prefix.md),
  which decide where a route goes;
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

**The rest of a box's status.** The server also stores the sandbox agent's whole
`/status` document. #3109 asks for most of it to stop being reported, and the
owner asked for ADR 26-12-31-025 to be amended to that in #3105. As that ADR
stands today, it keeps the document. These clients read more of it than the
summaries that a listing needs:

| Reader | Uses | How often |
| --- | --- | --- |
| The console's header, for the box in focus | Ports | Every 5 seconds |
| `discobox proxy`, and the console's port forward | Ports | Every 2 seconds |
| `discobox admin box get -o json` | The whole document | Once |
| The create and attach commands, while they wait | Each feature's provisioning | Every 500 milliseconds |
| `discobox ls`, and the console's list | The features that are provisioning or failed | Every 5 seconds in the console |
| `discobox provision` on a stopped box | Each feature's provisioning | Once |
| `discobox admin box reprovision`, and `scripts/live-run.sh` | Each feature's provisioning | Until it ends |

The sandbox agent serves `/status` to the pool agent only, so a client cannot
ask the box.

Each answer to `/status` runs `git status` on every source in the box. The
pool agent therefore limits its own reads. It reads every running box each 15
seconds. It also holds a `/status/wait` request open on each box, which the box
answers when a port or the state of its provisioning changes. The pool agent
then reads that box at once, but leaves at least 2 seconds between such reads
(`pool-agent/statuswait.go`).

## Decision

### 1. The pool agent keeps each box's last status and answers from it

The pool agent keeps in memory the last `/status` document that it read from
each running box. The server adds `GET
/api/projects/{p}/sandboxes/{s}/live-status` and answers it by asking the pool
agent for that copy. The console's header, `discobox proxy` and the console's
port forward read ports from it. `discobox admin box get -o json` adds it to
`runtime.agentStatus` for a running box, so scripts find each field where it is
today.

- **A read costs the box nothing.** It does not reach the box, so no extra `git
  status` runs however often a client asks.
- **It is as current as the pool agent's own reads.** A new port usually shows
  after about 2 seconds, and a change to a source after up to 15. These are the
  delays that the stored copy has today. The response says when the box was
  read.
- **It never starts a box.** A box that is not running returns 409, and the
  pool agent drops its copy when the box stops. A running box that the pool
  agent has not read yet, as just after either one starts, returns an answer
  that says so.
- **The document is an open object**, as `runtime.agentStatus` is. Boxes keep
  the agent version they were made with, so a closed schema would make a client
  reject a field from a newer agent. The pool agent removes `resources`, which
  holds command lines and which §2 covers.

**The state of each feature's provisioning stays in the report.** #3109 proposes
to keep only ready, failed, and the error text. Too many readers need the rest,
and a live read cannot serve two of them: `discobox provision` shows what failed
on a box that has since stopped, and a listing covers every box. Once a report
is sent only when it changes, this detail costs nothing after provisioning ends.

This section depends on the amendment of ADR 26-12-31-025 that #3105 is making.
That ADR decides which fields leave the report. If ports stay in it, this
section is not built, and the rest of this ADR stands without it.

### 2. The pool agent keeps the ranked processes and answers for them

The pool agent goes on computing the process ranking at each resource report,
as ADR 0071 §§2 and 3 describe. It keeps the latest result in memory and stops
sending it. CPU, memory, disk and the process count stay in the report.

The server adds two routes and answers both by asking the pool agent:

- `GET /api/projects/{p}/sandboxes/{s}/processes` returns one box's ranked
  processes.
- `GET /api/projects/{p}/pools/{pool}/processes` returns them for every running box
  in the pool, in one response.

Each box's entry carries the time of its sample and the length of the window
that its rates cover. While a box's agent answers, the sample is at most about
45 seconds old, as the figures shown today are. If the agent stops answering,
the sample gets older, and the CLI shows its age, as it does now.

The pool agent drops a box's sample and its ranking when the box stops. It does
not drop samples today, so without this rule a box that was started again would
show the processes of its previous run.

These reads do not reach the box and do not start it. A box that is not running
returns 409 from the first route and is left out of the second. After a pool
agent restarts, a box has no entry until the first report, and has no rates
until the second. Both are shown as "not measured yet", never as zero.

`discobox admin box resources` uses the first route and `discobox admin pool
resources --processes` uses the second, with `-o json` too. Their totals still
come from the report, so they still print for a pool that cannot be reached.
`discobox admin box get -o json` no longer carries processes.

### 3. Snapshots are read from the pool when someone asks

The pool agent stops putting `snapshots` on its report. The server adds `GET
/api/projects/{p}/pools/{pool}/snapshots`, which asks the pool agent to list them
at that moment. The response is the object that the report carries today:
`held`, `building` and `failed`, with the same fields.

The server stores none of it. If the pool agent cannot list its snapshots, the
route returns the error.

Each reader named in Context moves to this route:

- A command or card about one pool makes one extra request.
- `discobox admin box ls --snapshot-builds` and the console's "pool snapshots"
  card cover every pool in the project. They ask the pools at the same time,
  show each answer they get, and name each pool that did not answer. One
  unreachable pool does not hide the others.
- `discobox admin pool get` prints the rest of the pool when this request
  fails, and gives the reason on its `SNAPSHOTS` line. With `-o json`, the CLI
  puts the response at `resources.snapshots`, where scripts read it today.

What each box started from stays on the state report (ADR 26-11-17-316 §5).

### 4. Who may read each route

| Route | A person | A box | A workload |
| --- | --- | --- | --- |
| `sandboxes/{s}/live-status` | A member on their own box, an admin on any | A box it leads | A box it created |
| `sandboxes/{s}/processes` | A member on their own box, an admin on any | No | No |
| `pools/{pool}/processes` | An admin | No | No |
| `pools/{pool}/snapshots` | Anyone who can view the project | No | No |

A box leads the boxes whose parent it is now, which changes when one is adopted
or released. A box and a workload need `live-status` to forward the ports of
those boxes. They are refused processes because a command line can contain a
secret. They are refused snapshots because the server already removes
`resources` from a pool that it sends them (`sandboxPoolView`), and a new route
must not give that data back.

**The stored copies follow the same table.** Process command lines are stored in
two places: `processes` in `runtime.resources`, and `resources` in
`runtime.agentStatus`, which no client reads. §5 keeps the first for as long as
a pool runs an older agent. ADR 26-12-31-025 §2 would stop storing the second,
but this rule does not wait for it. For a caller whom the table refuses, the
server removes both from every response.

**Error text needs the member role.** A snapshot's errors, and the errors in its
build progress, can end with the build's own output. Someone who can only view
the project gets the text that says it is withheld (`FailureTextFor`), from the
new route and from the stored copy. The rest of the snapshot list is the same
for everyone.

### 5. A pool agent says that it answers these reads

A pool agent that answers the new reads says so in the status that it sends the
server. The server passes this on as a new field of `Pool`, and nowhere else. A
read of one box already contains its pool. The field cannot be on the box
itself: released CLIs reject a box that has a field they do not know, and they
ignore one on a pool. `sandboxPoolView` copies the field, so boxes and workloads
see it too. The pool agent then stops sending `snapshots` and `processes`, and
its next report replaces the stored copies, so there is no migration.

A client calls the routes only when it sees that signal. Without it, the client
reads the stored report, and shows a missing field as it does today. The server
goes on storing and serving what an older pool agent sends.

A missing field is not a signal. Fields are also missing before a pool agent
first reads a new box, when a listing of snapshots fails, and from a response to
someone who may not read them. A failed call is not one either, because its
status code can also mean a real refusal or a box that is not running.

| Combination | Result |
| --- | --- |
| New CLI, older server | No signal, so the CLI reads the report as it does today. |
| New server, older pool agent | The same. This can last: an update of the pool can keep failing, and `poolAgentBundle` can name an older agent. |
| Older CLI, new pool agent | Snapshots show as "not reported", and processes and ports are missing. `admin pool snapshot logs` and `exec` fail, because the older CLI finds the build's key in the report. Upgrading the CLI fixes all of these. |

The same rule limits ADR 26-12-31-025. **The server must not remove a status
field that a client reads from the report of a pool agent without the signal.**
Nothing could then show that field.

If a call fails on a pool that has the signal, the client says why and shows the
rest of its output.

## Amendment: §1 is not built

2027-01-01. The owner decided this on
[#3109](https://github.com/discobox-ai/discobox/issues/3109#issuecomment-8277499586).

§1 adds a `live-status` route, which the pool agent answers from its copy of a
box's status. This ADR was merged after #3105, and #3105 had already added a live
read of the same status. `GET .../sandboxes/{s}/agent/status` is forwarded to the
box. `only=ports` asks for the ports alone, and that request runs no `git
status`. Ports are what clients read repeatedly, so the cost that §1 avoids is
already gone. Two routes for one document would also be two answers that can
differ.

- **`live-status` is not added**, and the pool agent keeps no copy of a box's
  status to answer from. The `live-status` row of §4's table does not apply.
  Access to `agent/status` stays as it is.
- **§4's rule covers `agent/status`.** The server removes `resources` from the
  answer for a box or a workload, because `resources` holds command lines. A
  person who may read a box's status may also read its processes, and gets the
  whole document.
- **The server gains three routes, not four**, and the pool agent answers two
  kinds of read, not three.
- **The deferred wait on `live-status` is dropped** with the route.

§§2, 3, 4 and 5 are built as written.

One effect of §3 is not in its text. `discobox admin pool ls -o json` prints the
pools as the server stores them, so it has no `resources.snapshots` for a pool
whose agent answers live reads. The command does not ask each pool, because one
pool that is away would delay the whole listing by 10 seconds. A script reads the
snapshots with `discobox admin pool get <pool> -o json`, which has them at the
same path.

## Alternatives rejected

**Forward `/status` to the box through the relay.** This is one of the two
designs that #3109 offers. The answer would be as new as the request. Rejected
because every read would run `git status` on every source in the box. One open
port forward would do that every 2 seconds. The pool agent's copy is renewed
early when a port changes, which is what that reader needs.

**Keep ports in the report, sent when they change.** No new route would be
needed for them. Rejected because a test run can open and close ports twice a
second. Each change would be a write on the server for a figure that is shown
only for the box someone has open.

**Keep a stopped box's last document in the pool agent.** `discobox provision`
could then show a stopped box's failure without the report. Rejected because the
pool agent would have to write it to disk to survive a restart, and the copy
could not be read while the pool is unreachable.

**Send status and resource events on `agent/watch`.** This is the other design
in #3109. The client would hold one stream. Rejected for three reasons. A
command that prints once needs one answer, not a stream. Boxes keep their agent
version, so every existing box would lack the events until it was upgraded. The
events would also carry CPU totals, so they would not give a process's rate
without a second event.

**Have the pool agent take two new samples for each request.** The issue's
comments recommended this. The figures would be newer. Rejected because the
caller would wait for the time between the samples, and a short wait gives
noisy rates. Each box would also be measured over its own window, so a
pool-wide ranking would not compare like with like, which is the reason for ADR
0071 §2. The ranking that the pool agent already holds has neither problem.

**Have the client take two samples of a box's status.** This needs no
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

**Have the server remove `snapshots` and `processes` from every report.** The
server would stop storing them at once. Rejected because a pool can stay on an
older agent for a long time. Its snapshots, its processes, and the build keys
that `snapshot logs` and `exec` need could not be read from anywhere.

**Have the server fill `Pool.resources.snapshots` with a live read.** No client
would change. Rejected because reading a pool would then fail or wait whenever
the pool agent did not answer. That is when a person most needs to read the
pool's row.

## Consequences

- The pool's part of the resource report falls from 17 to 32 KB to about 1 KB,
  and the server no longer writes or returns the rest.
- **None of this can be seen while the pool is unreachable.** Today the server
  shows the last report. `discobox proxy` keeps the ports that it already
  forwards, and finds no new ones until the pool answers.
- **A stopped box no longer shows its last processes, its ports, or the detail
  of its sources.** Its provisioning stays readable.
- **Fewer callers can read a box's processes.** Today anyone who can view the
  project can read the command lines of every box in it. So can any box or
  workload that may call the API, through the list of boxes. §4 ends that as soon
  as the server is upgraded, for every version of the pool agent.
- **View-only users lose the error text of snapshot builds**, which they can read
  today. They already cannot read a box's status, so nothing changes for them
  there.
- A snapshot build's state is current when it is read, instead of up to 30
  seconds old.
- The readers of ports send their requests on to the pool agent, where today the
  server answers from its database. Each open port forward is one small request
  every 2 seconds.
- The pool agent holds one status document for each running box. At the 13.7 KB
  that #3109 measured, 448 boxes need about 6 MB across their pools.
- The pool agent answers three new kinds of read, and the server gains four
  routes. `pool-agent/DESIGN.md`, `server/DESIGN.md`, and the pools package's
  `DESIGN.md` change with the code.

## Open for implementation

- The names of the fields in the two process responses.
- How long the server waits for a pool agent, and whether the pool agent shares
  one snapshot listing between requests that arrive together.
- How the response marks a running box that the pool agent has not read yet.
- The name of the field in §5.

## Deferred

**A wait on `live-status`.** The pool agent could hold a request until the
status changes, so that a client does not have to ask repeatedly. Add it when
the repeated requests show up as load on the server or the pool agent.
