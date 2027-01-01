# 27-01-01-612 — A CLI asks for a compact sandbox listing, and an older CLI keeps the full one

- **Status**: Proposed
- **Date**: 2027-01-01
- **Issue**: [#3096](https://github.com/discobox-ai/discobox/issues/3096),
  part of [#3026](https://github.com/discobox-ai/discobox/issues/3026)
- **Supersedes in part**:
  [26-12-07-683](26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md),
  in two rules. §1 says that the full listing serves the existing response. It
  now leaves out the agent report's process list. §2 says that JSON output keeps
  the full listing. It now prints references to the pool and harness config. The
  rest stands: the default view is `full`, `view=summary` keeps its current
  fields, and the console, pickers, and name lookups still use `view=summary`.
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

### 1. A new `compact` parameter sends each pool and harness config once

The project sandbox list gains an optional boolean query parameter, `compact`.
With `compact=true`, the response has two new top-level arrays, `pools` and
`harnessConfigs`. They hold each object that a listed box uses, once, in the form
that the listing embeds today. Rows have no `pool` or `harnessConfig`. A reader
finds them by the row's existing `poolId` and `config.harnessConfigId`.

`compact` does not change what `view` selects. `view=full` still sends the agent
report, and `view=summary` still sends the summary. Filters, row order, row
membership, and authorization do not change either.

The server applies its existing redaction before it builds the arrays. A caller
who gets a reduced pool or harness config in a row today gets the same reduced
object in the arrays.

Without `compact`, rows embed both objects as they do today, and the response has
neither array.

### 2. No listing carries the agent report's process list

The server leaves `resources.processes` out of `runtime.agentStatus` in every
listing, with or without `compact`. The rest of the report stays, including
`sessions`, `sources`, `ports`, `provision`, `resources.processCount`, and the CPU
and memory totals. The response for one box still has the process list.

This makes the listing smaller for every CLI that is already installed. Those
CLIs still decode the response, and their tables and console do not change. Their
JSON output loses the process list. Sending each pool and harness config once
needs a CLI that sends `compact`.

### 3. A new CLI needs no probe for an older server

A new CLI sends `compact=true` on every sandbox listing, except for the `--full`
flag in §5. It sends the same `view` as today. An older server ignores `compact`
and answers with embedded objects.

The CLI turns either response into the same rows before anything reads them. For
an older server's response, it takes the pool and harness config from the row, and
it removes the process list.

### 4. The listing's main types ignore unknown fields

`ListSandboxesBody`, `Sandbox`, `SandboxRuntime`, and `HarnessConfig` stop setting
`additionalProperties: false`, as `Pool` already does. A CLI built with this change
skips a field that it does not know in those types. The first CLI that sends
`compact` must include this change, so every CLI that asks for a compact listing
accepts fields added to those types later.

No request body uses any of the four types, so the server still rejects unknown
fields in requests. The other strict types in the listing stay strict. Some of
them, such as `GitSource` and `EgressPolicy`, are also request types. ADR 0118,
which is deferred, covers those.

A field added to one of the four types must still stay out of the listing without
`compact`, and out of every other response that released CLIs read, for as long as
those strict CLIs are supported.

### 5. `ls -o json` prints references, and `--full` prints the whole objects

In `discobox ls -o json` and `discobox admin box ls -o json`, the CLI prints a
reference in place of each embedded object, in the form that `discobox events`
already prints:

- `pool` has `id` and `name`.
- `harnessConfig` has `id`, `slug`, and `name`.

The output has the same form whichever version of server answered. The top-level
`pools` and `harnessConfigs` arrays are not printed.

| A script that reads | Gets |
| --- | --- |
| `.id`, `.config`, `.meta`, `.runtime.agentStatus.sessions`, `.runtime.agentStatus.provision`, or any other field of the box not named below | The same value as today |
| `.pool.id`, `.pool.name`, `.harnessConfig.id`, `.harnessConfig.slug`, or `.harnessConfig.name` | The same value as today |
| Any other field of `.pool` or `.harnessConfig` | Nothing. `--full` has it. |
| `.runtime.agentStatus.resources.processes` | Nothing, with or without `--full`. `discobox admin box get <box> -o json` has it for one box. |

Both commands gain a `--full` flag, which prints today's JSON without the process
list. With `--full`, the CLI requests `view=full` without `compact`. The release
notes name the removed fields and the flag.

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

### 6. Measurements that come before acceptance

This design rests on the size of the output, which #3026 measured. The CPU cost is
not explained. #3026 reports about 9 CPU-seconds per listing. The worker on #3026
measured about 0.2 on SQLite with 382 generated boxes, and about 0.14 with #3033.

Before this ADR is accepted, the owner measures three things on the `dev:ha`
server with #3033 applied:

1. A CPU profile of the server while `discobox ls` runs.
2. The size of each field and of the whole listing, all without indentation, so
   that the field sizes can be compared with the total. `runtime.agentStatus` is measured
   with and without the process list.
3. The size of the output that §5 would print, with indentation. #3026's target of
   3 MB is for this number, because its figure of 32 MB is the indented output.

The results can change the decision in three ways:

- **Most of the CPU time is in loading rows.** A smaller response would not fix
  that time. The server would also need to avoid loading the stored agent report,
  which is a storage decision.
- **The output is over 3 MB because of what remains of `runtime.agentStatus`.**
  This ADR would then choose which other parts of the report to leave out.
- **The output is over 3 MB because of another field**, such as `config`. This ADR
  would then have to leave out part of that field, or the owner would have to
  change the target.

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
- **Replace the agent report in compact rows with a larger summary.** The summary
  would need new fields for the primary terminal and for provisioning, because the
  table prints them. Scripts would lose `sessions`, `sources`, `ports`, and
  `provision`. This repository's `verify-recipes` skill reads `provision` from
  `discobox ls -o json`. The process list is the one part of the report that no
  CLI code reads, and no measurement yet shows that removing it is not enough.
- **Keep the listing's types strict, as ADR 0118 defers.** Every field added to the
  listing later would break the CLIs that send `compact`, and making the types
  tolerant later does not help CLIs already released.
- **Make every response type tolerant now.** ADR 0118 does that with a second
  generated package for each API. The listing needs only four types, and none of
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
- The server serves each view in two forms, with and without `compact`. The form
  without it stays for `--full` and for older CLIs.
- A script that reads the process list from a listing must read each box
  separately. A script inside a box can no longer read the process list of a box
  that its own box does not lead.
- When a newer server adds a field to one of the four types in §4, a CLI prints its
  listing without that field. It no longer stops and tells the person to upgrade.
- The server fills `HarnessConfig` by decoding JSON from its own stored type. Today
  that decoding fails when the stored type has a field that the schema lacks. After
  §4 it drops the field without an error, so a test must compare the two.
- The table and the console still show what they show today.

## Left to implementation

- Where the CLI keeps the pool and harness config that belong to a row, and what it
  does with an ID that has no entry in the arrays.
- Where the server removes the process list.
- How the JSON output is built when rows come from several servers.
