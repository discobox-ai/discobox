# 26-12-15-192 — A box streams its execs and hooks to a watcher

- **Status**: Accepted
- **Date**: 2026-12-15
  Accepted by the owner, 2026-12-15, to land with its implementation
  ([#2524](https://github.com/discobox-ai/discobox/issues/2524)).
- **Relates to**: [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  and [26-12-07-186](26-12-07-186-sandbox-events-carry-a-listing-projection.md),
  the project's stream, whose summary this leaves alone;
  [0061](0061-the-client-facing-project-event-stream-is-removed.md), which
  said to build the next stream for the consumer that needs it, to that
  consumer's contract; [0115](0115-exec-state-converges-on-notifications-not-a-poll.md),
  whose notifications are what this stream is woken by.

## Context

A client that shows what is happening inside one box — Disco's per-box view,
a dashboard's open box — learns it today by polling: the execs listing, one
screen read per terminal for its title and program status, and the harness
hooks listing, each on an interval. Every poll crosses the server, the pool
agent and the sandbox agent, and almost every answer is the one before it. The
latency of a change is the interval.

The project's event stream (316, 186) is no help, by design. It carries a
box's listing projection, whose fields change rarely, and it records each
event in the server's database so a client can resume. A title that a
working harness redraws several times a second, a screen that changes with
every frame, and a hook for every tool call are neither a listing field nor
worth a row each in the control plane's database.

What a box's execs are doing is the sandbox agent's own: their records and
events in its SQLite store, what each program shows in its shim (or its rex
run), and the hooks its collector records. 0115 already wakes the agent when
an exec's lifecycle moves; the collector already wakes a terminal wait when a
hook is recorded (ADR 0137 §3). Nothing pushes a shim's title or screen to the
agent: a reader asks the shim's status socket.

## Decision

### 1. One stream per box, served by its sandbox agent

`GET /projects/{projectId}/sandboxes/{sandboxId}/agent/watch` is a
`text/event-stream` the sandbox agent serves and the server and the pool agent
forward, as they forward the provisioning log. It is an `observe`
([26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
§1): it never starts a stopped box, a box that is not running answers 409 as
the other observe reads do, and it is read with `exec:read`, the scope of the
execs and hooks it carries. A sandbox principal is refused it, as it is the
hooks and the exec events, until a consumer needs it.

It has two events:

- `execs`, data `{"observedAt": …, "execs": [WatchedExec…]}`: every exec in the
  box, whole. It is sent first, and again whenever any exec changes — created,
  started, ended, deleted, its status moved, or what its program shows. A
  `WatchedExec` is the exec as the execs listing has it (`SandboxExec`) with
  the program's `title`, `programStatus` and `screenChangedAt` joined in, one
  type. The spec writes it out whole: an `allOf` over `SandboxExec`, which
  allows no field it does not list, would refuse the three it adds (amended
  before acceptance, owner, 2026-12-15).
- `hook`, data: one harness hook record as the hooks listing has it, sent once
  it is recorded. Only hooks recorded after the stream opened are sent.

There is no cursor and no replay: a reconnect is sent the execs as they are
then. A box's execs are few, so a whole list per change keeps a client to
"replace what you hold". A stream with nothing to send sends `: ping` every
15 seconds (`sse.PingEvery`), and ends when the client leaves or the box stops.

### 2. The store's writes are the notification for an exec's record

The store closes an exec signal after a write that changes an exec's
recorded state: an observation that differs from the last one, an event in its
trail, its record deleted. An observation that finds the exec as it was does
not, because every read of the execs observes each one again, and a watch
woken by its own read would read for ever.

### 3. What a program shows is read on a tick that runs only while watched

A shim announces no title or screen change, and a rex run signals on every
write of output, far more often than anything shown changes. So a watch reads
what its running execs' programs show (`execs.Manager.Live`: one status call
on each shim's socket, or the agent's own rex state; no systemd query, no
write, no process) every 500 ms, and sends a new list when it differs. The
tick belongs to the watch: no watcher, no tick.

### 4. Bursts are sent together

Two `execs` events are at least 250 ms apart. A change inside that spacing is
held and sent with whatever follows it, so a burst — a title redrawn many
times a second, several execs created at once — is one event. Hooks are not
held: each is its own record.

## Alternatives rejected

**One multiplexed subscribe websocket for many boxes.** A client watching
several boxes would hold one connection. Rejected: every discobox stream is
one resource's (the project's events, a provisioning log, an exec's attach),
and a subscribe protocol would be a new kind of endpoint with its own
authorization per message. The client that wants this reaches the API through
a local socket, where a connection per box costs nothing worth a protocol.

**Put exec and title changes on the project's stream.** One stream for the
console and Disco. Rejected by what 316 and 186 decided that stream is: a
recorded, resumable listing projection. A title redrawn several times a second
would be an event row each, written by the control plane for every box, and
kept for a day.

**Keep polling the execs, the screens and the hooks.** Nothing new to build.
Rejected as the cost that prompted this: three requests per box per interval
through three services, most of them answering what the last one did, and a
change seen only an interval late.

**Push titles from the shim to the agent.** It would remove the tick. Rejected
for now: it is a change to the shim's protocol and its runtime, which the
tick does not need while a watcher is the only reader that wants it promptly.
See Deferred.

## Consequences

- A box with a watcher pays one shim status call per running exec every
  500 ms per watcher, and nothing without one. A watcher's list read on a
  record change is the execs listing's cost.
- A record change that is not an observation or an event, the terminal
  layer's `installing` phase ending, say, reaches a watcher on its next tick
  or with the next change, not at once.
- `ObserveExec` now compares each observation with the stored one before it
  signals; a field added to an exec's stored state is added to that
  comparison.
- A running box whose sandbox agent or pool agent predates the route answers
  it 404, as a box that does not exist does; a client keeps polling there.
  The spec says so.
- The server, the pool agent and the sandbox agent each gain a route row, and
  both OpenAPI documents the route and the `SandboxWatchExecs` and
  `WatchedExec` schemas.

## Deferred

**A long poll on the shim, in place of the tick.** The shim could hold a
status request until its title, screen or program status moves, as the
agent's status wait holds the pool. Revisit when a box with many terminals
shows the tick's status calls as load, or when a second reader wants what a
program shows as it changes.
