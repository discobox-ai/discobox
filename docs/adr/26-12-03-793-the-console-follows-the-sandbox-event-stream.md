# 26-12-03-793 — The console follows the sandbox event stream

- **Status**: Accepted with #2061
- **Date**: 2026-12-03
- **Issue**: [#1997](https://github.com/discobox-ai/discobox/issues/1997)
- **Relates to**:
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md),
  the stream this follows, unchanged;
  [0061](0061-the-client-facing-project-event-stream-is-removed.md),
  whose "there is no client-facing event stream" the console's design still
  cites for polling;
  [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md),
  which leaves open whether the console follows the stream ("Whether it
  should is left to the implementation, or to a later change"). This is that
  change, for the listing; the bands it puts on the stream stay polled here;
  [26-12-01-572](26-12-01-572-an-event-names-a-box-as-its-listing-does.md),
  which makes a rename an event;
  [0116](0116-a-discobox-address-names-a-server-and-a-discobox.md) §4 and
  [0122](0122-a-window-that-polls-lists-the-servers-that-answer.md), the
  console's many-server listing, which keeps its shape.

## Context

Every open `discobox console` re-reads the listing every 5s
(`refreshEvery`, `cli/internal/tui/model.go`). Each read is a project-wide
`ListSandboxes` (`listHere`, `cli/internal/cli/tui.go`), followed by one
`GetSandboxHarnessConfigChanges` per running box with a harness candidate
(`refreshHarnessChanges`). With about 200 boxes that is several megabytes a
read, per open console, whether or not anything changed. In a profile of a
busy dev server (#1994), `ListSandboxes` alone was 27% of about 4.7 cores
and the harness reads another 4.5%.

The project's sandbox event stream (316) now exists, and `discobox events`
follows it. An event is a trigger, not a substitute for a row: it carries
existence, power and why it went down, display state, the reconcile error,
the program's state, tags and creator, and "a write that leaves those
fields as they were produces no event". The row the console draws
(`toTUISandbox`) reads much more off the sandbox, and much of it changes
without an event:

| Row field | Changes | On the stream |
| --- | --- | --- |
| state, power-down reason, error message, program state and kind, tags, creator | on a change of state | yes |
| repair record, image unavailable, awaiting delivery | with a state change | via that state change |
| configured and meta name | on a rename | yes once 572 lands |
| terminal title (the row's name), agent message and progress | constantly while an agent works | no |
| git branch, commit, dirty, diff stat | constantly while an agent edits | no |
| listening ports | when a server starts or stops | no |
| provisioning progress | the first minutes of a box | no |
| harness change to save | when the box's harness config moves | no (358 adds it) |
| upgrade available | when a new image or bundle is published | no |
| meta description | rarely | no |

An agent can stay `working` for an hour, which is no event at all. Its row is
the one a person watches most, and its title, diff stat and ports are what
change.

## Decision

### 1. The listing is a copy the stream keeps current

Each server's data source keeps the project's sandboxes, as the API serves
them, and follows that server's stream beside them
(`GET /projects/{projectId}/events`):

- **Seed.** One `ListSandboxes` fills the copy.
- **An event marks its box.** A `sandbox.created` or `sandbox.updated`
  marks its box to be read again; a `sandbox.deleted` drops the row, and
  marks it too, so a read answered before the delete that lands after it is
  read again, to a 404. An event never takes a mark away. The
  console never builds a row from an event's data: the event says *which*
  box moved, and the box's own `GetSandbox` says what it is now, so the row
  is the same row a listing would draw.
- **The window is told at once.** An event wakes the window, which reads
  the listing (§3) then rather than on its next beat, so a state change is
  drawn as fast as the stream delivers it.

### 2. Three reads keep the rest current

What no event carries is caught up three ways, on the window's existing
5s beat:

1. **The box in focus** (the open workspace's box, or else the row under the
   list's cursor) is read with `GetSandbox` on every beat. The box someone
   is looking at is as live as it is today: its title, diff stat, ports and
   provisioning move every 5s.
2. **A box an event marked** is read with `GetSandbox` on the next read.
3. **The whole project is re-listed every 60s**, and whenever the stream
   cannot account for what happened: on its first catching up, after a
   `reset`, and when more boxes are marked than a few reads are worth
   (16). A row out of focus whose box sent no event lags by at most a
   minute.

**An action marks its own box.** A box the window has just changed —
started, stopped, archived, renamed, its settings or harness change saved —
is marked by the data source when the call returns, so the read the window
makes after an action reads it, as a whole listing did before. Waiting for the
action's event instead would draw the old row on the read the action asked for,
until the event lands.

The beat's cost with the stream up is one small `GetSandbox`, plus one per
box that moved, plus a sixtieth of today's listings per minute: about a
twelfth of today's listing traffic.

### 3. The beat stays; the stream only decides what a beat reads

The window keeps its one 5s beat and its one-at-a-time `List`
(`Model.listPoll`), and `List` keeps its contract: a snapshot of what each
server last said, returned within `listPatience`. What changes is behind
it: a beat reads only what §2 says is due, and returns the copy. `List`
takes the focused box, so the data source knows which one to read.

### 4. Without a stream, it polls as today

A server that refuses the stream (an older one, or a 4xx) is listed every
beat, as before. A stream that drops is reconnected with its last event ID
(316 §4), after the server's `retry:` and doubling up to a minute while it
keeps failing to catch up; while it is down, every beat is a full listing
again, so the window never draws a copy nothing keeps current. A stream that
sends nothing for three of the server's 15s pings (45s, one bound the server
and its readers share) is taken for dropped: a connection gone half-open
otherwise reads as open until TCP gives up, minutes later. `discobox events`
gets the same.
A reconnect that resumes from its cursor replays what it missed as marks; one
that cannot is a `reset`, and a re-list.

### 5. A harness change is re-read only where the row was

`refreshHarnessChanges` reads a box's harness changes only for the boxes this
beat read (§2: the focus, the marked boxes, or all of them on a re-list). A
box not read keeps its last answer for as long as its candidate is the same.
Another box saving the same candidate is caught on the next re-list, within a
minute.

## Consequences

- **What lags, and by how much.** Out of focus and without an event: title,
  agent message and progress, git and diff stat, ports, provisioning
  progress, the upgrade arrow, the description, and the harness band, by up
  to 60s. In focus: nothing lags more than today's 5s. State, program state
  and tags: as fast as the stream.
- **The bands still poll.** `ListApprovalRequests` and
  `ListSecretRejections` stay on the 5s beat: each is one project-wide read,
  not one per box, and 358 puts what they carry on the stream. Following it
  for the bands is the next change, once 358 is implemented.
- **The console's design no longer cites 0061 for polling**: the listing is
  pushed, and the copy's freshness is per box (§2), not per beat.
- **Tests:** a server that serves no stream, which every fake in the CLI's
  tests is, lists every beat, so the many-server tests keep their meaning.

## Alternatives rejected

- **Widen the event to the whole row** (the triage's B). Title, message and
  progress were left off the event in 316 because they change while the
  state does not; adding them, and git, ports and usage, would make the stream
  an event per agent keystroke for every reader, `discobox events` and every
  monitor included, to save one console a read.
- **The stream and a slow re-list only** (A). Even the box under the cursor
  would draw a title or diff stat up to a minute old. The box in focus is
  read every beat instead, which costs one `GetSandbox`.
- **The stream and `GetSandbox` per event only** (pure C). A box whose state
  does not change sends no event, so a working agent's row would freeze for
  as long as it works, and the upgrade arrow could stay wrong for days.
- **Rows built from the event's data.** It would save the `GetSandbox`, but
  the row would be part event and part listing, two answers that disagree
  until the next re-list; reading the box keeps each row one answer.
