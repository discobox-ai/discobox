# 26-12-07-683 — Sandbox listings offer an agent status summary

- **Status**: Accepted. Superseded in part by
  [27-01-01-612](27-01-01-612-a-cli-asks-for-a-compact-sandbox-listing-and-an-older-cli-keeps-the-full-one.md):
  JSON output prints references to the pool and harness config, and the summary in
  place of the agent report (§2). The rest stands.
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
  amends §1: the report that the full view serves is a reduced one, and the rest
  is read from the running sandbox.
- **Date**: 2026-12-07
  Accepted by the owner by merging #2162, 2026-12-08.
- **Issue**: [#2161](https://github.com/discobox-ai/discobox/issues/2161)
- **Relates to**: [26-12-02-624](26-12-02-624-a-sandboxs-skills-live-in-their-own-table-and-sqlite-reclaims-freed-pages.md)
  §4 on storage, [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
  on console attention, and [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md)
  on event snapshots.

## Context

The project list and single-sandbox GET both expose the latest agent
report as the open object `runtime.agentStatus`. The profile in #1994
reported roughly 2.5 MB across 202 sandboxes and up to 30 KB on one.
[#2144](https://github.com/discobox-ai/discobox/pull/2144) reduces response
construction cost while preserving that contract.
[HTTP handlers](../../server/internal/handlers/sandboxes.go),
[OpenAPI contract](../../api/openapi/server.yaml),
[#1994](https://github.com/discobox-ai/discobox/issues/1994).

The report serves three kinds of consumers. The server uses it to derive
public fields, the list uses a few observations across the project, and
focused views and actions use more detail for one sandbox. The HTTP
projection can drop the raw report without removing it from the server's
inputs.

| Report input | Current consumers | Source for a slim listing or focused view |
| --- | --- | --- |
| `sessions`: window title and OSC 7501 message | `Sandbox.DisplayName` composes the list name. The console's `toTUISandbox` also decodes the primary title for workspace and dialog fallbacks. | Use the existing `displayName` in the list. Workspace titles use the attached terminal as they do today, with the focused GET supplying the last title before the pane draws. A dialog needing the unadorned title can use the same focused detail. [Server naming](../../server/internal/model/sandbox_name.go), [console title](../../cli/internal/tui/programstatus.go). |
| `sessions`: program state, kind, app, title, message and progress | `sandboxProgramStatus` supplies the list glyph and program sorting, and the CLI's AGENT column. The selected row can show the blocked or error message. The console forwards the focused record to the outer terminal. | Keep state and kind across rows. Read the rest for the selected row or workspace. The primary pane already observes live OSC 7501 frames and compares their freshness against `agentStatusObservedAt` on the server observation. Keep that timestamp with the focused detail. [CLI reader](../../cli/internal/cli/programstatus.go), [list rendering](../../cli/internal/tui/list.go), [terminal forwarding](../../cli/internal/tui/programstatus.go). |
| `sources`: Git observations | `sandboxGitStatus` selects the primary source by slug. Tables, the picker and console rows display its position, dirty or ahead state and diff counts. The files panel uses their changes as a refresh signal. | Keep the primary source's row values, including its last observation for a stopped box. The files panel already runs Git in the open sandbox for per-file state. The spawn commit in config cannot supply the working tree or current HEAD. [Git reader](../../cli/internal/cli/gitstate.go), [table](../../cli/internal/cli/output.go), [picker](../../cli/internal/cli/picker.go), [files panel](../../cli/internal/tui/filegit.go). |
| `ports`: listeners and services | `sandboxListeningPorts` feeds the workspace header and desktop link. `sandboxPortTargets` needs bind addresses to open forwards. | Get reported ports for the workspace through its detail read. Forwarding already reads a single sandbox via `fetchSandboxPortTargets`. The desktop token already comes from the service API. [Port readers](../../cli/internal/cli/listening_ports.go), [forwarding](../../cli/internal/cli/proxy.go), [workspace header](../../cli/internal/tui/list.go). |
| `provision`: readiness, features, progress, errors and retries | `runningDisplayState` derives the box state. `sandboxProvisioning` supplies the row warning and selected-row text, and the table's ERROR fallback. Attach and create also read the provision record. | Keep server-derived display state and a final-failure warning for the console list. Read feature details for the focused box. Keep the existing table detail via the full list until its ERROR fallback has an equivalent bulk source. The separately reported runtime `provisionProgress` does not replace `agentStatus.provision`. [Display state](../../server/internal/model/model.go), [console formatting](../../cli/internal/cli/provisioning.go), [provision reader](../../cli/internal/sandboxcreate/provisionstatus.go). |
| `harnessConfigCandidate` | `refreshHarnessChanges` uses the ID to decide when to fetch a preview for a running box and which answer is still current. The banner uses the candidate ID as its occurrence. | Use the stream's harness attention data when the console has a current snapshot. Keep the candidate ID in the polling view so picking up a change or clearing it still works while disconnected. The existing preview GET supplies the details on demand. [Preview refresh](https://github.com/discobox-ai/discobox/blob/e1d2b50c0287f8f31d3ff026c05e56974c9f7fcb/cli/internal/cli/tui_harness_changes.go), [banner](../../cli/internal/tui/banner.go), [event attention contract](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md). |

Other local list callers resolve IDs, names, source folders or SSH
targets through the sandbox's ordinary fields, or consume the full
resource as JSON. Creation readiness, port forwarding and actions that
need details retain their own detail reads. The server still computes
display names and states from the persisted report even when the
response omits it.

## Decision

### 1. Keep full as the default and offer a summary view

Add an optional `view` to the project sandbox list. Omitted `view` and
`view=full` serve the existing response. `view=summary` uses the same
sandbox envelope, row membership, order, filters and authorization. It
omits `runtime.agentStatus` and its `agentStatusObservedAt` timestamp,
and serves the following typed, optional row observations instead.
Other sandbox fields remain available. Reject unsupported view values
with HTTP 400. The single-sandbox GET continues to serve full detail.

| Summary field | Guarantee |
| --- | --- |
| `program` | Primary program state and optional kind for a running sandbox with a recognized state. Use the same primary-session selection as the existing readers. |
| `git` | Primary source branch, HEAD, clean flag, whether submodules are missing, and optional diff file, added and deleted counts. Omit Git state for a missing or failed observation, and diff for an unknown baseline. A known zero diff is distinct from an unknown diff. |
| `provisionFailed` | The console's final-failure warning, using the existing readiness and retry semantics. |
| `harnessConfigCandidate` | The optional candidate ID from the recorded report, using the same current-harness normalization as the full view. |

Leave missing or unreadable observations absent and retain the rest of
the row. The summary has a closed field set. A new agent report field
does not become a new HTTP summary field by being reported. The summary
contains no ports, raw sessions, terminal title, program text or
progress, provision document, Git observation timestamps, or secondary
source reports.

### 2. Use the appropriate read for each caller

The console uses summary for an HTTP seed or periodic listing, including
during stream fallback. Load details for the active workspace sandbox or
the selected listing row, coalescing with the existing focused GET.
Defer detail on rows that have never been focused. While a detail read
is outstanding, render the available row data and use the live pane
where one is attached. Ignore results for an old selection. Refresh
focused detail while polling and keep renderable rows if that detail
read fails. Neither initialization nor fallback may fan out detail GETs
across the project. Candidate preview reads keep their separate
candidate-driven behavior.

Use summary for pickers and ID or name lookups where the call consumes
only row fields. Keep full for JSON output and human-readable tables
that still need detailed provisioning summaries. A future table
migration can use a bulk provisioning presentation if justified by
measurements of that command. A new client accepts an older server
returning the full list and derives the same row observations locally.
An empty listing or one with no reports requires no retry or capability
probe.

The event stream keeps its own snapshot and emission rules. Where it
supplies a row or an attention observation, use that value according to
the stream contract. The HTTP decision does not require streaming Git
or terminal details, or emitting on every telemetry restamp.

### 3. Measure wire size and storage separately

Compare the two views over the same representative rows and encoding.
Report row count, missing reports, p50, p95, maximum and total encoded
status bytes, and total response bytes for each view. Report
uncompressed sizes and label any compression comparison separately.
Count focused reads on seed, polling, selection and workspace entry, so
a smaller response cannot hide a per-row request regression. Exercise
older-server fallback, console row and focus behavior, existing CLI
output, and full list and detail parity. The historical measurements
motivate the change. Representative distributions and savings are
implementation evidence.

Measure the stored `agent_status` distribution independently. Report
missing count and median among rows with a report. Use that median for
the 4 KB typical-status revisit condition in 26-12-02-624 §4. Crossing it
warrants reassessing write amplification in a separate storage
decision. The HTTP view leaves persistence in place.

## Consequences

The console can refresh rows with a small set of observations, while
the workspace and selected row still have access to the detailed
report. Focused detail has its own fetch latency. Bulk integrations and
output modes that consume the full contract keep their existing
semantics. Exact Go types, cache timing and conversion placement are
implementation choices.

## Alternatives considered

- **Copy every value the console currently parses into the summary.**
  Port and terminal details would be repeated across the project even
  though they serve a workspace or the selected row. Existing focused
  reads and live terminal data cover those uses.
- **Return no status-derived row observations.** The list would lose
  agent state, Git state, provisioning warnings and harness change
  discovery when polling. Per-row reads would restore those values at
  the cost of one extra request per sandbox. Live Git also cannot supply
  the last observation of a stopped workspace without starting it.
- **Make summary the default.** Existing consumers would silently lose
  fields, including scripts using struct-shaped JSON. Explicit opt-in
  lets the console and row-only callers reduce the traffic they own.
