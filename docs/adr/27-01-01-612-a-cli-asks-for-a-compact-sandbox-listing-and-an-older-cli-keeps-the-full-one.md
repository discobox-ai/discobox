# 27-01-01-612 — A CLI asks for a compact sandbox listing, and an older CLI keeps the full one

- **Status**: Accepted
- **Date**: 2027-01-01
  Accepted by merging #3097, 2027-01-01. Amended the same day in #3104, before
  any release had it. The owner
  [measured the listing](https://github.com/discobox-ai/discobox/pull/3104#issuecomment-8271329979)
  on `dev:ha` and asked for a smaller row. A compact row now has a summary of the
  agent report, whether an upgrade is available, and no token counts by model.
  §6 has the measurements. [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
  merged before this decision did, so §2 no longer has to remove anything.
- **Issue**: [#3096](https://github.com/discobox-ai/discobox/issues/3096),
  part of [#3026](https://github.com/discobox-ai/discobox/issues/3026)
- **Supersedes in part**:
  [26-12-07-683](26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md),
  in one rule. §2 says that JSON output keeps the full listing. It now prints
  references to the pool and harness config, and the summary in place of the
  agent report. The rest stands: the default view is `full`, `view=summary` keeps
  its current fields, and the console, pickers, and name lookups still use
  `view=summary`.
- **Relates to**:
  [0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md)
  on strict response decoding, and
  [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md) §1,
  whose pool and harness config references this decision reuses in JSON output.

## Context

`discobox ls` took about 13 seconds on a server with 382 boxes (#3026).
`discobox ls -o json` printed 32 MB. That figure is the CLI's indented output,
not the size of the HTTP response. The issue attributes about 17 MB of it:

| Field, summed over 382 boxes | Size |
| --- | --- |
| `pool.resources` | 7.7 MB |
| `runtime.agentStatus` | 5.4 MB |
| `harnessConfig` | about 3.3 MB |
| `runtime.resources` | 0.5 MB |

The other 15 MB is not attributed to any field. Part of it may be indentation,
because #3026 does not say whether its field sizes include any.

**The pool and the harness config repeat.** Every row embeds the whole pool and
the whole harness config, so boxes that share a pool each carry a copy of it.
`view=summary` leaves out `runtime.agentStatus`, but it still embeds both
objects. The console and the name lookups use that view.

**The database does not repeat them.** `ListSandboxes` in
`server/internal/store/sandboxes.go` preloads the pools and harness configs.
GORM loads each association with one query for the whole listing and gives every
row on a pool the same record. The repeated work is in conversion and encoding.
[#3033](https://github.com/discobox-ai/discobox/pull/3033), open when this was
written, converts each shared record once. The encoder still writes it once per
row.

**The CLI needs more of a pool than its name.** The console divides a box's CPU
and memory use by the capacity in `pool.resources` (`toTUIUsage` in
`cli/internal/cli/tui.go`). `discobox ls` warns when `pool.hostMemoryPressure`
is set (`cli/internal/cli/host_memory.go`).

**The table needs more of the agent report than the summary has.** The AGENT
column shows how a primary terminal ended. The ERROR column names the feature
that is provisioning or that failed. An out-of-memory message says whether the
kill was in the primary terminal. `view=summary` carries none of these values, so
`discobox ls` uses the full view.

**Older CLIs limit what a response may contain.** The generated decoder rejects
the whole response in either of these cases:

- A strict type has a field that the CLI does not know. A type is strict when its
  schema sets `additionalProperties: false`. `ListSandboxesBody`, `Sandbox`,
  `SandboxRuntime`, `SandboxAgentSummary`, and `HarnessConfig` are strict. `Pool`
  is not, on purpose, and its decoder skips unknown fields.
- A `pool` or `harnessConfig` object lacks a required field. A `Pool` requires
  19 fields, and a `HarnessConfig` requires 7.

A row with no `pool` or `harnessConfig` does decode, because both fields are
optional on `Sandbox`. An older CLI would then print `-` in the HARNESS column
and would stop printing memory warnings, with no error.

`runtime.agentStatus` is different. Its schema accepts any key and requires
none, so an older CLI still decodes the report when a key is missing.

**No CLI code reads the agent report's process list.** The list is
`runtime.agentStatus.resources.processes`. It holds the command lines of a box's
busiest processes at one moment. `discobox admin pool resources --processes`
prints a different list, from `runtime.resources`, and that list does not change.

**A box can read less than a person can.** A box with access to the discobox API
can list the project's boxes and pools. It can get a single box only when it
leads that box. It cannot call the harness config routes at all (`sandboxRole`
in `server/internal/auth/authorizers.go`).

In the other direction, a server ignores a query parameter that it does not
know. It rejects an unknown `view` value with HTTP 400.

## Decision

### 1. A new `compact` parameter asks for a smaller listing

The project sandbox list gains an optional boolean query parameter, `compact`.
With `compact=true`, the response differs in four ways:

- **Each pool and harness config is sent once.** The response has two new
  top-level arrays, `pools` and `harnessConfigs`. They hold each object that a
  listed box uses, in the form that the listing embeds today. Rows have no `pool`
  or `harnessConfig`. A reader finds them by the row's existing `poolId` and
  `config.harnessConfigId`.
- **`runtime.agentSummary` replaces `runtime.agentStatus` in the full view too.**
  The summary has the fields that `view=summary` already sends. In the full view
  it gains two fields, because the table prints them. `primary` has the ID, the
  process status, and the start time of the newest primary terminal. `provision`
  has the features of a running box that are not ready, each with its state,
  error, and progress. It is absent when every feature is ready.
- **`runtime.upgrade` has only `available`.**
- **`usage` has no counts by model.** `usage.models` and `usage.task.models` are
  absent. The totals stay.

Filters, row order, row membership, and authorization do not change. A
`view=summary` listing with `compact` has the same summary fields as today, so the
console shows what it shows today.

The server applies its existing redaction before it builds the arrays. A caller
who gets a reduced pool or harness config in a row today gets the same reduced
object in the arrays.

Without `compact`, rows embed both objects as they do today. The response has
neither array, and the summary has neither new field.

### 2. A listing without `compact` keeps the reduced agent report

A listing without `compact` and with `view=full` still sends the agent report.
This ADR first had the server leave the report's process list out of every
listing. [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
§2 does more. The server now keeps, and sends in every response, only what it acts
on and what a listing shows: the sessions, the Git state of the sources, the
provisioning, and a few other facts. The process list, the ports, and the process
counters are not in the report of any listing, or in the report of one box.

An older CLI decodes the reduced report. The changes in §1 need a CLI that sends
`compact`.

### 3. A new CLI needs no probe for an older server

A new CLI sends `compact=true` on every sandbox listing, except for the `--full`
flag in §5. It sends the same `view` as today. An older server ignores `compact`
and answers with embedded objects.

The CLI turns either response into the same rows before anything reads them. For
an older server's response, it takes the pool and harness config from the row. It
then reduces the row with the function that the server uses for §1, so the table
and the JSON output are the same whichever server answered. With `--full`, it
reduces an older server's report as 26-12-31-025 §2 does, for the same reason.

### 4. The listing's main types ignore unknown fields

`ListSandboxesBody`, `Sandbox`, `SandboxRuntime`, `SandboxAgentSummary`, and
`HarnessConfig` stop setting `additionalProperties: false`, as `Pool` already does. A CLI built with this change
skips a field that it does not know in those types. The first CLI that sends
`compact` must include this change, so every CLI that asks for a compact listing
accepts fields added to those types later.

No request body uses any of the five types, so the server still rejects unknown
fields in requests. The other strict types in the listing stay strict. Some of
them, such as `GitSource` and `EgressPolicy`, are also request types. ADR 0118,
which is deferred, covers those.

A field added to one of the five types must still stay out of the listing without
`compact`, and out of every other response that released CLIs read, for as long as
those strict CLIs are supported.

### 5. `ls -o json` prints references, and `--full` prints the whole objects

In `discobox ls -o json` and `discobox admin box ls -o json`, the CLI prints a
reference in place of each embedded object, in the form that `discobox events`
already prints:

- `pool` has `id` and `name`.
- `harnessConfig` has `id`, `slug`, and `name`.

Each box has `runtime.agentSummary` in place of the agent report,
`runtime.upgrade` has only `available`, and `usage` has no counts by model. The output has
the same form whichever version of server answered. The top-level `pools` and
`harnessConfigs` arrays are not printed.

| A script that reads | Gets |
| --- | --- |
| `.id`, `.config`, `.meta`, or any other field of the box not named below | The same value as today |
| `.pool.id`, `.pool.name`, `.harnessConfig.id`, `.harnessConfig.slug`, or `.harnessConfig.name` | The same value as today |
| Any other field of `.pool` or `.harnessConfig` | Nothing. `--full` has it. |
| `.runtime.agentStatus` or `.runtime.agentStatusObservedAt` | Nothing. `.runtime.agentSummary` has the summary, and `--full` has the report. |
| Any field of `.runtime.upgrade` except `available` | Nothing. `--full` has it. |
| `.usage.models` or `.usage.task.models` | Nothing. `--full` has it. |

Both commands gain a `--full` flag, which prints the whole objects. With `--full`,
the CLI requests `view=full` without `compact`. The release notes are generated
from PR titles, so the title of #3104 names the break and the flag. The help of
both commands says what the output leaves out, and the table above is the full
list.

A person's script can also read the removed fields from
`discobox admin pool ls -o json` and `discobox admin harness ls -o json`.

A script that runs inside a box must use `--full` for the removed harness config
fields, because the server refuses `discobox admin harness ls` to a box. `--full`
gives the script the same fields that the listing gives it today, with the same
redaction. This decision gives a box no new access.

`jq` prints `null` for a removed field instead of failing, so a script that reads
one can go wrong without an error. The references keep the names that scripts
most plausibly read, and `--full` is a one-word repair for the rest.

### 6. Measurements

This design rests on the size of the output and on the cost of the listing to the
server. The ADR was accepted with three measurements still to come. They were taken
on 2027-01-01, with #3033 applied.

**The sizes on a real server.** The owner listed 448 boxes on 4 pools and 3 harness
configs on `dev:ha`. The response was 23 MB, and the indented output was 38 MB. One
row was 51.5 KB. Issue [#3109](https://github.com/discobox-ai/discobox/issues/3109)
has the details.

| Field | Share of a row |
| --- | --- |
| `pool` | 43% |
| `runtime.agentStatus` | 26%, or 13.7 KB |
| `harnessConfig` | 19% |
| `runtime.upgrade` | 1.2% |
| `usage.models` | 0.8% |

`resources` is 47% of the agent report, `provision` is 26%, the sources are 13%,
and `ports` is 2.4%.

**The result on generated boxes.** #3104 measured a separate `dev:ha` pair with 448
generated boxes, 4 pools, and 3 harness configs, before and after this decision.
Their row was 45.6 KB.

| | Before | After |
| --- | --- | --- |
| Response to `discobox ls` | 20.7 MB | 0.58 MB |
| One row of that response | 45.6 KB | 1.0 KB, without the two arrays |
| The agent report in a row | 11.7 KB, or 4.9 KB without the process list | 0.14 KB, the summary |
| `discobox ls -o json`, indented | 38.9 MB | 0.83 MB |
| Server CPU for one `discobox ls` | 158 ms | 110 ms |

#3026's target for the indented output is 3 MB.

**Where the CPU time goes.** Both servers were profiled while `discobox ls` ran.
After this decision, 70% of the samples are in decoding stored JSON, mostly the
agent reports and the other columns that each row stores as JSON. Loading the rows
takes 11%, and reducing them takes 9%. Encoding the response takes 1%, and it took
20% before. A smaller response cannot remove the decoding. Issue
[#3027](https://github.com/discobox-ai/discobox/issues/3027) moves the reports to
their own tables. #3026 reports 9 CPU-seconds for each listing, and no measurement
since has reproduced that number.

**After the reports were reduced.** 26-12-31-025 merged before this decision, and it
already removes the largest part of each agent report. On SQLite with 382 generated
boxes, 3 pools, and 7 harness configs, this decision then takes the response from
13.8 MB to 1.0 MB, the indented output from 27.9 MB to 1.2 MB, and the server's CPU
time for one `discobox ls` from 72 ms to 43 ms.

## Alternatives rejected

- **Make the smaller listing the default response.** If it had new fields, every
  released CLI would fail to list boxes. If it only left out `pool` and
  `harnessConfig`, released CLIs would lose the HARNESS column and the memory
  warnings with no error.
- **Put an ID and a name in `pool` and `harnessConfig`**, as #3026 proposed.
  Released CLIs reject those objects because required fields are missing. New
  CLIs would also need a second request for pool capacity and memory pressure.
  Sending each pool once costs about 20 KB per pool and keeps the capacity and
  the boxes in one response.
- **Make the other `Pool` and `HarnessConfig` fields optional.** That change
  helps only CLIs built after it. It also weakens the contract of the pool and
  harness config routes, which always send those fields.
- **Keep the agent report in compact rows, without its process list.** This ADR
  first chose this, because scripts read `sessions`, `sources`, `ports`, and
  `provision`. The owner's measurement showed that the report is 26% of the
  listing, and that the process list is at most half of it. The rest would still
  be the largest part of a compact row. Scripts that need the report use `--full`.
- **Keep the listing's types strict, as ADR 0118 defers.** Every field added to the
  listing later would break the CLIs that send `compact`, and making the types
  tolerant later does not help CLIs already released.
- **Make every response type tolerant now.** ADR 0118 does that with a second
  generated package for each API. The listing needs only five types, and none of
  them is used in a request.
- **Add a third `view` value.** An older server answers it with HTTP 400, so the
  CLI would have to retry against every older registered server.
- **Send the arrays with `view=summary`, without a new parameter.** Released consoles
  request that view and would reject the new arrays.
- **Choose the response from the CLI's version.** The server would have to keep a
  list of which version reads which fields. Development builds may report no
  version.
- **Compress the response.** Compression would shrink the repeated objects in
  transit. The server would still encode them, the CLI would still decode them,
  and `ls -o json` would still print 32 MB.
- **Split the listing into pages.** Pages bound one response but not the total.
  `discobox ls` prints every box, so it would fetch every page.
- **Let a box read harness configs**, so that its scripts could use
  `discobox admin harness ls`. That would give every box with API access a new
  permission, only to replace fields that `--full` already has.
- **Keep the full rows in `ls -o json` and add a flag for compact ones.** No
  script would break. Every script and agent that runs the plain command would
  still wait for 32 MB, which is the problem that #3026 reports.

## Consequences

- The size of the pools and harness configs in a compact listing depends on how
  many there are, not on how many boxes use them.
- The server serves each view in two forms, with and without `compact`. The form
  without it stays for `--full` and for older CLIs.
- A script that reads the agent report from `discobox ls -o json` must add `--full`.
- When a newer server adds a field to one of the five types in §4, a CLI prints its
  listing without that field. It no longer stops and tells the person to upgrade.
- The server fills `HarnessConfig` by decoding JSON from its own stored type. Today
  that decoding fails when the stored type has a field that the schema lacks. After
  §4 it drops the field without an error, so a test must compare the two.
- The table and the console still show what they show today.

## Left to implementation

- Where the CLI keeps the pool and harness config that belong to a row, and what it
  does with an ID that has no entry in the arrays.
- How the JSON output is built when rows come from several servers.
