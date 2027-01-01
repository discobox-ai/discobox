# 27-01-01-612 — A CLI asks for a compact sandbox listing, and an older CLI keeps the full one

- **Status**: Proposed
- **Date**: 2027-01-01
- **Issue**: [#3096](https://github.com/discobox-ai/discobox/issues/3096),
  part of [#3026](https://github.com/discobox-ai/discobox/issues/3026)
- **Supersedes in part**:
  [26-12-07-683](26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)
  §2, where it keeps the full listing for JSON output and for the `discobox ls`
  table, and §1, where the full listing carries the whole agent report. The rest
  of §1 stands: a request that names no view still gets the full listing, and
  `view=summary` keeps its current fields.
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

The other 15 MB is not attributed to any field.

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
kill was in the primary terminal. `view=summary` carries none of these values.

**Older CLIs limit what a response may contain.** The generated decoder rejects
the whole response in either of these cases:

- The response has a field that the CLI does not know.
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

### 1. A new `compact` parameter selects the smaller listing

The project sandbox list gains an optional boolean query parameter, `compact`.
Without it, the server answers as it does today for both values of `view`, except
for the process list that §2 removes. With `compact=true`, the server ignores `view` and sends the compact
listing. Filters, row order, row membership, and authorization do not change.

The compact listing differs from the full listing in three ways:

- **Each pool and harness config is sent once.** The response has two new
  top-level arrays, `pools` and `harnessConfigs`. They hold each object that a
  listed box uses, in the form that the full listing embeds. Rows have no
  `pool` or `harnessConfig`. A reader finds them by the row's existing `poolId`
  and `config.harnessConfigId`.
- **The agent report is replaced by its summary.** Rows have no
  `runtime.agentStatus` and no `runtime.agentStatusObservedAt`. They have
  `runtime.agentSummary`, as in `view=summary`.
- **The summary has what the table needs.** In a compact listing only,
  `runtime.agentSummary` also carries the primary terminal's ID, its exec
  status, and its start time. It also carries the provisioning state that the
  ERROR column prints: each feature that is not ready, with its state, progress,
  and error, and the overall provisioning error.

The summary stays a fixed set of fields. It never carries the process list,
ports, raw sessions, or command lines.

The server applies its existing redaction before it builds the compact listing.
A caller who gets a reduced pool or harness config in the full listing gets the
same reduced object in the arrays. A caller who may not read a box's agent
report gets no summary of it.

### 2. Older CLIs keep the responses they can decode

An older CLI never sends `compact`, so it still gets the pool and harness config
in every row. One thing changes for it: no listing carries
`runtime.agentStatus.resources.processes` any more, whether or not the request
has `compact`. The rest of the agent report stays, including
`resources.processCount` and the CPU and memory totals. The response for one box
still has the process list.

Removing the process list makes the listing smaller for every CLI that is already
installed. Those CLIs still decode the response, and their tables and console do
not change. Their JSON output loses the process list. The rest of the saving
needs a CLI that sends `compact`.

The new summary fields must not appear in `view=summary`. Released CLIs request
that view, and they would reject the whole response.

### 3. A new CLI needs no probe for an older server

A new CLI sends `compact=true` on every sandbox listing, except for the `--full`
flag in §4. It also sends the `view` that it would want from an older server:
`full` for `discobox ls` and `discobox admin box ls`, and `summary` for the
console and the lookups. An older server ignores `compact` and answers that
`view` with embedded objects.

The CLI turns either response into the same rows before anything reads them. For
an older server's response, it takes the pool and harness config from the row and
derives the summary locally, as `pkg/agentsummary` does today.

### 4. `ls -o json` prints compact rows, and `--full` prints the old ones

`discobox ls -o json` and `discobox admin box ls -o json` print compact rows. The
CLI replaces the embedded objects with references, in the form that
`discobox events` already prints:

- `pool` has `id` and `name`.
- `harnessConfig` has `id`, `slug`, and `name`.

The output has the same form whichever version of server answered. The top-level
`pools` and `harnessConfigs` arrays are not printed.

| A script that reads | Gets |
| --- | --- |
| `.id`, `.config`, `.meta`, `.runtime.displayState`, `.runtime.resources`, or any other field of the box not named below | The same value as today |
| `.pool.id`, `.pool.name`, `.harnessConfig.id`, `.harnessConfig.slug`, or `.harnessConfig.name` | The same value as today |
| Any other field of `.pool` or `.harnessConfig` | Nothing. `--full` has it. |
| `.runtime.agentStatus` or `.runtime.agentStatusObservedAt`, except the process list | Nothing. `--full` has it. |
| `.runtime.agentStatus.resources.processes` | Nothing, with or without `--full`. `discobox admin box get <box> -o json` has it for one box. |

Both commands gain a `--full` flag, which prints today's JSON without the process
list. With `--full`, the CLI requests `view=full` without `compact`. When an older
server still sends the process list, the CLI removes it. The release notes name
the removed fields and the flag.

A person's script can also read the removed fields from
`discobox admin pool ls -o json` and `discobox admin harness ls -o json`.

A script that runs inside a box must use `--full` for the removed harness config
fields, because the server refuses `discobox admin harness ls` to a box. `--full`
gives the script the same fields that the listing gives it today, with the same
redaction. This decision gives a box no new access. Such a script can read the
process list only for a box that its own box leads, because the server refuses
`discobox admin box get` for any other box.

`jq` prints `null` for a removed field instead of failing, so a script that reads
one can go wrong without an error. The references keep the names that scripts
most plausibly read, and `--full` is a one-word repair for the rest.

### 5. Measurements that come before acceptance

This design rests on the size of the response, which #3026 measured. The CPU
cost is not explained. #3026 reports about 9 CPU-seconds per listing. The worker
on #3026 measured about 0.2 on SQLite with 382 generated boxes, and about 0.14
with #3033.

Before this ADR is accepted, the owner profiles `discobox ls` on the `dev:ha`
server with #3033 applied, and measures the JSON size of each field. The results
can change the decision in two ways:

- **Most of the CPU time is in loading rows.** A smaller response would not fix
  that time. The compact listing would also need to avoid loading the stored
  agent report, which is a storage decision.
- **The unattributed 15 MB is in fields that compact rows keep**, such as
  `config`. The compact listing would then miss #3026's target of 3 MB, and this
  ADR would need to remove those fields too.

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
- **Add a third `view` value.** An older server answers it with HTTP 400, so the
  CLI would have to retry against every older registered server.
- **Extend `view=summary`.** Released consoles request it and would reject the
  new fields.
- **Choose the response from the CLI's version.** The server would have to keep a
  list of which version reads which fields. Development builds may report no
  version.
- **Compress the response.** Compression would shrink the repeated objects in
  transit. The server would still encode them, the CLI would still decode them,
  and `ls -o json` would still print 32 MB.
- **Split the listing into pages.** Pages bound one response but not the total.
  `discobox ls` prints every box, so it would fetch every page.
- **Keep the process list in the full listing.** An installed CLI would then get
  no smaller response until it is upgraded, although no CLI code reads the list.
- **Let a box read harness configs**, so that its scripts could use
  `discobox admin harness ls`. That would give every box with API access a new
  permission, only to replace fields that `--full` already has.
- **Keep the full rows in `ls -o json` and add a flag for compact ones.** No
  script would break. Every script and agent that runs the plain command would
  still wait for 32 MB, which is the problem that #3026 reports.

## Consequences

- The size of the pools and harness configs in a compact listing depends on how
  many there are, not on how many boxes use them.
- The server serves three forms of the listing: full, summary, and compact. The
  full form stays for `--full` and for older CLIs. The summary form stays only
  for older CLIs.
- A field added to the compact listing later breaks CLIs that already request
  it, as with any response today. ADR 0118 defers the general fix, and this
  decision does not change that.
- The table and the console still show what they show today.
- A script that reads the process list from a listing must read each box
  separately. A script inside a box can no longer read the process list of a box
  that its own box does not lead.

## Left to implementation

- The names and types of the new summary fields.
- Where the CLI keeps the pool and harness config that belong to a row.
- How the JSON output is built when rows come from several servers.

## Deferred

Removing `view=summary` waits until the project no longer supports the CLIs that
request it. No policy sets that date today.
