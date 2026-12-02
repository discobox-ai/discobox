# 26-12-01-572 — An event names a box as its listing does

- **Status**: Accepted
- **Date**: 2026-12-01
  Accepted by the owner by merging #1894, 2026-12-02
- **Issue**: [#1871](https://github.com/discobox-ai/discobox/issues/1871)
- **Amends**:
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1: an event carries the box's name, not only its handle, and a change to
  the name is an event (§§1–2 here);
  [26-11-16-207](26-11-16-207-a-box-is-named-at-creation-by-seeding-its-meta-name.md)
  §3: the created event carries the seeded meta name, as its `name`;
  [26-11-01-560](26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md)
  §4: the monitor calls a box by that name;
  [26-11-19-075](26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)
  §5: the event's `name` takes the new meaning at once, with no window in
  which it stays the handle (§3 here).
- **Relates to**:
  [26-11-19-075](26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)
  §§1–2, whose field names and name rule this uses.

## Context

`discobox events` and `discobox ls` call the same box different things
(#1871). `ls` shows `displayName`: the given name, else the primary
terminal's window title, else the handle, else the ID, followed by `: msg`
while the program reports one (`services.SandboxDisplayName`,
`server/internal/services/helpers.go`). An event's `name` is the handle
(`sandboxEventData`, `server/internal/store/sandbox_events.go`; the schema's
`SandboxEventData.name`, `api/openapi/server.yaml`). For a box that someone
or its agent named, or whose harness titled its window, which is most boxes,
the two never match. A person or a script that watches events cannot tell
which line of `ls` an event is about without matching on `sandboxId`.

The handle was chosen on purpose. 316 §1 left the display name out because
"the display name follows the title the program in the box sets, so carrying
it would make every title change an event", and 207 §3 repeats that an
event carries no meta name. At the time the display name held the msg (618
§1), and the msg changes with every tool call a harness makes.

075 (Proposed, #1462) takes the msg out of the name. Its `name` is the first
of the given name, the window title, the handle and the ID, and changes only
on a rename or a retitle. It renames the event's `name` to `handle` (§1), but
gives the event no name of the box in its place. §5 keeps the event's `name`
as the handle for a deprecation window.

What changes the name today, and how often:

- the given name: `discobox rename`, the agent's own meta write, or a create
  seeding `config.metaName`. A person's action, rare.
- the window title: the primary session's `title`, posted with the agent
  status on the pool's 15-second poll (`pool-agent/statuspoll.go`). Claude
  Code sets it to the session's title and, once it speaks OSC 7501, drops its
  spinner glyph from it (618, Context). Codex's title is configured as
  `["activity", "thread-title"]` (`harness/codex-cli/system-config.toml`): it
  moves while Codex works.

The writers of both are already noted on their transaction for an event
(`UpdateSandboxMeta` since 560 §2, because of the tags;
`UpdateSandboxAgentStatus` since 316 §2). Carrying the name adds a field to
compare, not a writer.

Who reads the event's `name` today: the CLI prints it on each line
(`writeSandboxEvent`, `cli/internal/cli/events.go`); the `discobox-box`
monitor puts it in the titles of what it reports (`boxEvent.name`,
`sandbox-agent/monitors/discoboxbox/client.go`). Neither selects or resolves
a box by it: the CLI filters on `sandboxId` after resolving its argument
through the listing, and the monitor selects by ID, tag or creator.

## Decision

### 1. An event's `name` is the box's name, without the msg

`SandboxEventData.name` is the box's name by 075 §2's rule: the given name
(`meta_name`), else the primary terminal's window title, else the handle,
else the ID. It never contains the msg. It is what 075's `Sandbox.name` is
for the same row, and is computed by the same one function, so the listing
and the event cannot drift. That function lives with the rule
`sandboxmeta.Title` already keeps; where exactly is the implementation's
choice.

Until 075 is implemented, the listing still shows `name: msg` while the
program reports one, and the event's `name` is the part before the `: `. Once
075 lands they are equal.

### 2. A change to the name is an event

`name` is one of 316 §1's fields, so a write that changes it records a
`sandbox.updated`, as a change to the tags does. A rename, a meta write by
the agent and a retitle by the harness each produce one, when the resulting
name differs. A retitle that a given name hides (the box is named, so the
window title is not its name) produces none: the projection, not the input,
is compared.

The created event carries the name as the row holds it at insert: the seeded
meta name when the create set one (207 §3), else the handle.

### 3. The handle is `handle`, and `name` changes meaning at once

The event gains `handle`, the handle, required, as 075 §1 names it. `name`
takes §1's meaning in the same change. 075 §5's window, in which an event
keeps `name` as the handle beside `handle`, is dropped for the event: an
older CLI prints the box's name where it printed the handle, and an older
monitor titles its reports with it. Both only show the field, so the new
meaning is what each of them wants, and neither stops working.

This does not wait for 075. If 075 is implemented first, its event change
is this one. If this is implemented first, 075's implementation leaves the
event as it finds it.

### 4. Existing boxes are given their name by the migration

The change's migration appends one `sandbox.updated` for each sandbox whose
latest event's projection differs from the row's under the new rule, as 316's
migration wrote one for each sandbox. Without it, a stopped box would replay
its handle as its name until something else about it changed, since nothing
notes a stopped box's row.

### 5. Open: a harness whose window title moves while it works

A box whose window title changes as its program works makes an event each
time the status poll sees a new title: at most one per 15 seconds while it
runs, compacted to the latest after a day (316 §4). Codex's title includes
its `activity` item, so a working Codex box that nobody has named would do
that. Whether the Codex harness should drop `activity` from its terminal
title (it has no OSC 7501 msg to put it in instead) is left to its own
issue; 075 has the same question for `ls`'s NAME column. This decision does
not filter or normalize titles in the server.

## Alternatives rejected

**Join names in the CLI.** `discobox events` reads the listing once and maps
each `sandboxId` to its `displayName`. It needs no contract change. Rejected:
the map goes stale on the first rename or retitle while the stream runs,
`-o json` and every other client (the monitor, a dashboard) still get the
handle, and each of them would have to repeat the join, which is what 075
§2 computes the name on the server to avoid.

**Carry `displayName` as the listing serves it, msg included.** It would
match `ls` today, character for character. Rejected for 316 §1's reason:
the msg changes with every tool call, so every working box would make an
event per status poll for as long as it worked.

**Carry the given name alone, else the handle.** No title churn at all.
Rejected: most boxes are never named, and the window title is what tells
them apart in `ls` (618, Context). The box in #1871 is one of them.

**Leave the name as it was at the box's last event, and make no event for
a name change.** Rejected: an event is the box's whole state (316 §1), so
its latest event is all a client needs. A name that is only refreshed when
the power or the program moves breaks that, and the stale name is the bug
#1871 reports.

**Strip a spinner or activity prefix from window titles on the server.**
Rejected: it guesses at each harness's title format, and a title is the
harness's text. Where a harness puts its status in the title, the harness's
configuration is the place to change (§5).

**Keep `name` as the handle and add the box's name as a new field
(`displayName` or `title`).** Rejected: `name` would mean the handle on the
event and the box's name on the sandbox once 075 lands, the split 075 exists
to end. The older clients reading the event's `name` only show it, so moving
the meaning costs them nothing (§3).

## Consequences

- `discobox events` prints the name `ls` shows (without the msg until 075
  lands), so the two can be matched by name, and `-o json` carries both
  `name` and `handle`.
- A rename, an agent naming itself and a harness retitling its window each
  appear on the stream as a `sandbox.updated` with nothing else changed.
  `TestSandboxEventsCarryTagsAndCreator`, which asserts that a rename records
  nothing, changes with it, and #1871's test is added.
- The `discobox-box` monitor reports a box by its name. Its state file's
  `Name` is replaced on the next event, as before; it reports nothing on a
  name change alone, since it compares only state and program.
- The event schema in `server.yaml` describes `name` and `handle`, the CLI's
  generated client follows, and the docs and code comments that say an
  event carries the handle change in the implementing change.
- One migration appends an event for each sandbox whose event would now
  differ (§4). It writes event rows only; no column changes.
