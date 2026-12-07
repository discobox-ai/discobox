# 26-12-07-683 — Sandbox listings offer an agent status summary

- **Status**: Proposed
- **Date**: 2026-12-07
- **Issue**: [#2161](https://github.com/discobox-ai/discobox/issues/2161)
- **Relates to**: [26-12-02-624](26-12-02-624-a-sandboxs-skills-live-in-their-own-table-and-sqlite-reclaims-freed-pages.md)
  §4 on storage and [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md)
  (Proposed) on the event stream.

## Context

The project list and the single-sandbox GET both use the full sandbox
conversion in [the HTTP handlers](../../server/internal/handlers/sandboxes.go).
The [OpenAPI contract](../../api/openapi/server.yaml) includes the agent's
latest report as the open object `runtime.agentStatus`. The profile in
[#1994](https://github.com/discobox-ai/discobox/issues/1994) reported roughly
2.5 MB across 202 sandboxes and up to 30 KB on one. The conversion work in
[#2144](https://github.com/discobox-ai/discobox/pull/2144) preserves the
response shape.

The [console](../../cli/internal/cli/tui.go) builds rows from a project
listing, including on its polling fallback. It reads ports, primary
terminal and program status, a harness candidate, and the primary source's
Git state from the report. Provisioning and observation time already have
their own runtime fields. [CLI tables](../../cli/internal/cli/output.go)
and the [picker](../../cli/internal/cli/picker.go) also use program or Git
state. JSON output exposes the full resource to scripts.

## Decision

### 1. Select a view on the project list

Add an optional `view` query parameter to the project sandbox list. Omitted
`view` and explicit `view=full` return the existing full response.
`view=summary` returns the same sandbox envelope, rows, order, filters and
authorization, with the raw `runtime.agentStatus` omitted and its listing
values in a typed, optional `runtime.agentStatusSummary` object. Reject
unsupported view values with HTTP 400. Keep all other sandbox fields,
including server-derived display name, runtime state, provisioning
progress and the status observation timestamp. Single-sandbox GET remains
the detail read and continues to expose the full status.

### 2. Project values that callers use to render a row

The summary has a closed field set with these semantics. Use the same
source and primary session selection as the full-response readers.

| Field | Values |
| --- | --- |
| `ports` | Reported port number, protocol, service ID and service name for the listening-port display. |
| `terminalTitle` | Primary terminal window title, when reported. |
| `program` | Primary program state, kind, app, title, message and reported progress, when present. Present only while the sandbox is running and has a recognized state. |
| `harnessConfigCandidate` | Candidate configuration ID, subject to the same current-harness normalization as the full view. |
| `git` | Primary source branch, head commit, clean flag, observation time, uninitialized submodule count and optional diff file, added and deleted counts. Select by the configured primary source slug. Omit Git state for a missing or failed observation and omit the diff for an unknown baseline. |

Missing reports leave the object absent. Missing or unreadable observations
inside a report leave the affected values absent, so the listing can still
show the sandbox and its other observations. Preserve the distinction
between unknown values and observed zero counts. Carry individual values,
with the existing text sanitization at the display boundary. Raw sessions,
forwarding details, secondary source reports, submodule paths, and new
agent report keys stay in the full response. Adding another summary field
requires an explicit contract change.

### 3. Move row consumers without adding per-row reads

The console's listing and polling fallback, human-readable list tables,
and picker and completion paths should request the summary where they
consume rows. Preserve full-view reads for JSON output and for call paths
that already require a full resource. Read details on demand through the
single-sandbox GET when an action needs data beyond the row. Initializing
or refreshing a list must take one list request per project and server,
with no detail request per row.

Older servers can ignore the new query parameter and return the full
response. Updated callers accept that response and derive the same row
values with the existing full-report readers. An absent per-row summary
is valid even on a server that implements the view. There is no capability
probe or retry for an empty project or a row that has never reported.
Existing clients keep their default response against upgraded servers.

The HTTP view preserves the values needed whenever the console uses a
listing. The event projection in 26-12-07-186 has its own snapshot and
emission rules. The HTTP field set does not extend the stream's contract.

### 4. Measure the wire and storage costs separately

Compare full and summary responses for the same rows on a representative
project under the same JSON encoding and compression settings. Report
row count, missing statuses, p50, p95, maximum and total encoded status
bytes, plus total response bytes for both views. Attribute the status
contribution using the encoded status fields and report uncompressed
sizes before any compression comparison. The historical measurements
establish the scale of the problem. Representative distribution and
before-and-after savings remain open until implementation is measured.

Measure stored `agent_status` bytes separately and report the median
among rows with a report alongside the missing count. Use that median
as the typical row for the 4 KB revisit condition in 26-12-02-624 §4.
Crossing it warrants reassessing write amplification in a separate
storage decision. The wire view leaves the persistence contract in place.

## Consequences

Updated row consumers can request less agent telemetry. Existing
integrations can still request complete data in bulk or for one sandbox.
Implementation evidence must cover unchanged full and detail responses,
summary row parity, old-server fallback, console initialization and
polling, and JSON output. The generated types and the projection's
placement in the conversion path are implementation choices.

## Alternatives considered

- **Make summary the default and require `view=full` for detail.** This
  saves bytes for callers that send no parameter, but silently drops
  fields for existing HTTP clients and changes the input to JSON scripts.
- **Strip all agent status and fetch details for rows that need it.**
  The console, tables and picker need values across the list. Restoring
  them with separate GETs introduces per-row latency and request load.
- **Allow callers to select arbitrary report keys.** This exposes the
  agent's changing report schema as a listing contract and leaves the
  largest nested objects, such as sessions and Git reports, available
  only wholesale. The summary fixes the unit of projection at the
  values callers display.
