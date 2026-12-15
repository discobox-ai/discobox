# 26-12-07-186 — Sandbox events carry a listing projection

- **Status**: Accepted
- **Date**: 2026-12-07
- Accepted by the owner by merging #2123, 2026-12-07
- **Issue**: [#2065](https://github.com/discobox-ai/discobox/issues/2065)
- **Supersedes**: [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1's field boundary and the alternative that sends a client to GET a box
  for its listing fields. The projection, transactional recording and cursor
  rules still apply.
- **Relates to**: [26-11-01-560](26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md)
  §1's project-list visibility,
  [26-12-01-572](26-12-01-572-an-event-names-a-box-as-its-listing-does.md)
  §1's name and handle, and
  [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
  (Proposed), whose attention fields and visibility rules compose with this
  projection. This decision replaces the listing seed, event-triggered reads
  and periodic reconciliation of listing fields in the proposed
  [26-12-03-793](https://github.com/discobox-ai/discobox/pull/2061) §§1–2 and
  reverses its rejection of rows built from events.

## Context

The latest event can tell a client that a box is running and what it is
called, but it cannot tell it when the box was created, which pool and
harness it uses, or where its source came from. A dashboard that already
follows the stream still needs a read for each box. On the 205-box project
in #2065, a whole listing took 1.8–3.3 seconds and returned 6.7 MB. Most of
the bytes came from agent status, repeated pool resources and harness
configuration bodies.

The store's `sandboxEventData` in `server/internal/store/sandbox_events.go`
projects the sandbox row, and `SandboxEventData.SameState` in
`server/internal/model/sandbox_event.go` compares the resulting snapshots
without the event timestamp. The listing instead preloads pool and harness
records in `server/internal/store/sandboxes.go` and uses `SandboxToAPI`
in `server/internal/services/helpers.go` to build full resources.
`Sandbox.ListedName` already incorporates the terminal title as a fallback.
`Sandbox.DisplayName` can append the running program's OSC 7501 message.

## Decision

### 1. Each sandbox event is a complete listing snapshot

Add the following fields to `SandboxEventData` in `api/openapi/server.yaml`.
They are additive to the existing fields and use the listing's values:

| Field | Value |
| --- | --- |
| `createdAt` | When the box was created. `at` still means when the event was recorded. |
| `harnessConfig` | Reference with `id`, `slug` and `name`, when the listing has a harness config. |
| `pool` | Reference with `id` and `name`, when the listing has a pool. |
| `config.source` | The primary source as listed, when set. The event's config object carries only this field. |
| `meta` | The given `name` and `description`, each when set. An empty meta object may be omitted. Tags keep their existing top-level field. |
| `originKey`, `origin` | The listing's recorded folder key and origin, when set. The console uses these to file a row and show where it came from. |

The row uses the existing `name` from 572 and uses `handle` for the
configured identifier. A window title change matters when it changes that
name. The OSC 7501 message remains a detail, so editing it alone does not
emit an event. Agent status, resource and provisioning telemetry, the pool
and harness bodies, and the rest of the sandbox config stay outside this
projection.

### 2. The store emits when a listing value changes

The existing transaction batch compares the complete listing projection
with the prior snapshot. A cleared optional field changes the snapshot.
A meta or agent-status restamp with the same projected values produces no
event. A pool or harness write that changes a reference's listed fields
or presence notes every box whose projection changes in the same
transaction, including boxes outside the running state. A box write that
changes its association also notes the box. Pool capacity reports and
harness body edits with unchanged reference values do not fan out events.

The dependency reads and writes must serialize with box association
changes. After either transaction commits, a box must have a snapshot of
its current association and the committed reference values. Resolve those
dependencies before acquiring the event sequence counter, which remains
the transaction's last lock. The implementation can choose the read and
locking strategy and measure its cost on the agent-status path.

### 3. The stream follows project-list visibility

People and sandbox principals already entitled to the project stream can
read these listing fields, including reference labels and primary source.
The sandbox role's project-wide listing already serves those values for
peers. The stream also makes previous values visible through retained
events, including the last snapshot of a deleted box, under the existing
retention rules. This applies to source and origin values such as local
paths and hostnames as well as names and descriptions. If the listing
redacts any of these fields for a principal, apply the same restriction
when serving both replay and live events. The rules in 358 for its
attention fields are independent of listing visibility.

### 4. Upgrade and replay supply the listing

Extend the existing startup backfill (`database.Migrate` calls
`store.BackfillSandboxEvents`) to append one `sandbox.updated` for each
live box whose latest event differs from the new projection. A second
backfill with the same data writes nothing. Older event rows and their
IDs stay intact. The schema accepts historical events without the added
fields. New live snapshots and the latest snapshot of each live box
after backfill include `createdAt`.

The console and other listing consumers seed rows from a no-cursor replay.
Created and updated events replace the row by sandbox ID, including any
fields that disappeared. Deleted events remove it. The replay's ID-only
boundary marks catch-up, including for an empty project. Resume applies
the missed snapshots in sequence. On reset, rebuild from the new replay
so deleted rows do not survive in the cache. A stream with the listing
projection requires neither a seed list nor a GET per box. A new
consumer can recognize an older nonempty initial replay by the missing
`createdAt` and use the older server's listing path.

## Consequences

The console draws listing rows from the events. Workspace details and
actions can still read the box when they need values outside the
projection. The focused detail cadence, disconnected fallback and exact
presentation of detail-only values belong to the console implementation.
The stream's listing fields are authoritative while following, including
after an action's event arrives. The separate proposal to slim
`list-sandboxes` belongs to [#1994](https://github.com/discobox-ai/discobox/issues/1994).

## Alternatives rejected

- **Carry the whole resource and emit on a subset.** This repeats the
  large bodies that dominate the listing's cost and serves stale values
  for any field excluded from comparison. Comparing the whole resource
  would make heartbeats and telemetry advance the log.
- **Treat events as invalidations and GET the box, as proposed in 793.**
  This requires a seed listing, a read for each changed box and periodic
  listings to catch changes outside the event contract. A small complete
  snapshot gives a dashboard the same listing values on replay and live.
- **Store IDs and resolve reference names at read time.** Renaming a pool
  or harness could change what a fresh replay shows without advancing a
  live client's cursor. Transactional snapshots make the rename visible
  to both clients.
