# 26-12-04-064 — A box tagged as waiting, whose agent is idle, reports its agent as blocked

- **Status**: Proposed (would supersede [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  §3's "nothing … supplements it", for a box's primary terminal while the box
  carries a waiting tag; and amend its §5, the `AGENT` column and the console
  glyph showing the tag's kind, its §6, the console's re-emitted record joining
  the tags and leaving their kind out,
  [0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md)
  §3 and [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md)
  §§3-4, a terminal wait for `blocked` also ending on the tags, matched in the
  sandbox agent beside the shim)
- **Date**: 2026-12-04
- **Issue**: [#2066](https://github.com/discobox-ai/discobox/issues/2066)
- **Relates to**: [0136](0136-a-sandboxs-meta-lives-in-the-sandbox-and-the-server-caches-it.md)
  (the meta file and its tags); [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  (the event stream's `program`).

## Context

A box's agent state is what the program in its primary terminal reports over
OSC 7501 (ADR 26-10-16-424): `idle`, `working`, `done`, `blocked` with a kind
(`permission`, `question`, `auth`), or `error`. An agent also says why it
stopped by tagging its box in `~/.discobox/meta.json` (ADR 0136): the factory's
workers set `needs-input` while a question to a person is open, and `blocked`
while they wait on anything else, then end their turn. Their harness then
reports `idle`.

The two never meet. A box waiting on a person reads `idle` in `discobox ls`,
in the console's list glyph, in the event stream's `program`, and to `discobox
wait --until blocked`, exactly like a box with nothing to do. Only the
console's workspace header joins them (`Sandbox.standing`,
`cli/internal/tui/data.go`).

What is true at `d67c8972`:

- **The sandbox agent holds both inputs.** It reads the meta file on every
  status poll (`GetSandboxAgentStatus`, `sandbox-agent/server/handler.go`),
  and builds each session's `programStatus` from the shim's record in the same
  call (`agentstatus.ComputeSessionStatus`). The pool relays the report as raw
  JSON, the server stores it whole (`Sandbox.AgentStatus`), and `ls`, the
  console and the event stream all pick the primary's status from it with one
  function (`programstatus.PrimaryPosted`).
- **`wait` is matched in the sandbox agent and the shim.** The server relays
  it. The sandbox agent waits on hooks; the shim matches program states
  against its own record (`shimruntime.Runtime.Await`). The shim is a separate
  process and never reads the meta file.
- **The idle stop reads each exec's own record** (`autostop`), not the posted
  sessions. It counts `idle` and `blocked` alike as idle (ADR 26-10-16-424
  §4).
- **`kind` is a closed enum** in `sandbox.yaml` and `server.yaml`
  (`SandboxAgentProgramStatus`, `SandboxEventProgram`,
  `SandboxExecWaitProgramState`), mirrored by `wait`'s `blockedKinds`. A
  reader drops a kind it does not know (`PrimaryPosted`).

## Decision

### 1. Two tags mean waiting: `needs-input` and `blocked`

A box whose meta file carries the tag `needs-input` or `blocked` (any value)
is waiting. No other tag is, and the set is not configurable. With both,
`blocked` wins, the order the console's status tags already read them in
(`statusTags`, `cli/internal/tui/tags.go`: what it waits on is not on the
screen to be seen), so the row, the header and the agent state agree.

### 2. A waiting box's finished agent is `blocked`, with the tag as its kind

The agent state of a waiting box's primary terminal is:

| Program reports | Agent state |
| --- | --- |
| `idle` or `done` | `blocked`, kind `needs-input` or `blocked` |
| `working`, `blocked` (any kind), `error` | as reported |
| nothing | nothing |

`done` counts like `idle`: both mean the turn is over, and the tag says the
person is what comes next. A `blocked` report keeps its own kind, because the
program's own prompt is the more exact account. A program that reports nothing
gets no state from a tag, as today. Only the primary terminal is joined; the
tag is the box's, and the agent state is the primary's.

The derived status keeps the program's `app`, `title`, `msg` and `progress`.
Its `reportedAt` is the later of the program's report and when the box was
given the tag, which is when the derived state began. The sandbox agent takes
that as the meta file's modification time when it first reads the tag, and
keeps it while the tag stays: an edit of anything else in the file (a name, a
description, the tag's own value) does not move it, or a box waiting an hour
would look newly blocked to a wait counting from after it began.

`needs-input` and `blocked` become values of every `kind` enum, beside the
protocol's three. They are Discobox's, not the protocol's: the shim never
accepts them in a report, and the console's re-emitted record (ADR
26-10-16-424 §6) carries `blocked` without a kind for them.

### 3. The sandbox agent makes the join, once, at the source

The sandbox agent applies §2 where it reports a session, and nowhere else
reads the tags for it:

- **The status report.** `GetSandboxAgentStatus` reads the meta file before
  the sessions, and the primary session's `programStatus` is the derived
  status. The pool, the server, the event stream's `program`, `discobox ls`
  and the console's list all read that report unchanged.
- **`wait`.** For a wait on the primary terminal that names `blocked` (with no
  kind, or a tag's kind), the sandbox agent also checks the derived status:
  each time the shim's wait answers or a second passes, it reads the meta file
  and the shim's record. A derived status reported after the point the wait
  counts from, that a requested state matches, ends the wait with reason
  `program` and that status. The shim's own match is unchanged, so a wait
  ends on whichever holds first: the program's report or the derived status.
  A program status the shim answers with is judged against the tags too,
  since a waiting box's program ending its turn is the moment it becomes
  blocked: a wait naming both `finished` and `blocked` is answered `blocked`.
  One naming only `finished` still ends on a waiting box's idle program.
- **A wait is told a tag's kind only when it named it.** A wait for plain
  `blocked` that ends on the derived status is answered `blocked` with no
  kind. Every client released before the waiting kinds existed asks that way,
  and its generated client refuses a response whose kind is not in its enum,
  so a kind it never asked for would fail its wait instead of ending it.
- **The console's own stream.** Where the console prefers the primary pane's
  stream to the poll (`focusedProgramStatus`), it applies the same rule with
  the box's listed tags, so the record it re-emits does not flip back to
  `idle` when the stream is newer.

### 4. The program's own record is not served beside it

The report carries the derived status in place of the program's. The tags
are in the same report (`meta.tags`), so a reader can tell a tag's kind from
a protocol kind. The only thing lost is whether the program said `idle` or
`done`.

### 5. The idle stop keeps the program's own record

`autostop` reads each exec's record from the shim, not the posted sessions,
and is unchanged. Since ADR 26-10-16-424 §4 counts `idle` and `blocked` alike
as idle, a waiting box powers down exactly as it would untagged. A tag that
changes power is #1970's to decide.

## Alternatives rejected

- **Join in the server**, which already stores the tags and the status on one
  row. `wait` never reaches the server's data: it is matched in the box. The
  join would then exist twice, in the server and in the sandbox agent, and
  could drift.
- **Join in each reader** (`ls`, the console, the event stream, `wait`). Four
  places to agree on one rule. The console's header already joins tags its
  own way and its list glyph does not, which is this issue.
- **Map the tags onto the protocol's kinds** (`needs-input` → `question`).
  `question` is the program's own prompt, and nothing in the protocol fits
  `blocked`, which is waiting on anything but a person's answer. A reader
  could no longer tell what the program said from what the tag said.
- **A configurable list of waiting tags.** It needs storage and an API for a
  setting nobody has asked to change, and since the kind is the tag's name, it
  would turn a closed enum into an open one. Revisit when a second tag
  convention appears.
- **Serve the program's own record beside the derived one** (a
  `reportedStatus`). No reader would read it: every consumer wants the agent
  state, and the program's own words are one `idle`/`done` bit.
- **Match `wait` against the derived status only.** A box whose agent left a
  stale `needs-input` tag would then never be `finished`, and a driver that
  sent it input and waits for its turn to end would wait out its timeout.
  Matching either is additive: no wait that ends today stops ending.
- **Watch the meta file (inotify) during a wait** instead of reading it each
  second. More machinery for a small file read, to save at most a second on a
  wait that is otherwise matched against a program's own pace.
- **Date the derived status by the meta file's modification time on every
  read.** Any write to the file moves it: a rename, the manager tagging `pr=`,
  a worker rewording its `blocked` value. A box blocked for an hour would then
  look newly blocked, and a wait resuming after it would end again on it.
- **Let a tag override `working`.** A working agent is working whatever it
  wrote in its tags earlier; a stale tag would otherwise hide the work.

## Consequences

- `discobox ls` shows `blocked:needs-input` or `blocked:blocked` for a waiting
  box whose agent has ended its turn, the console's list draws it as blocked,
  and the event stream's `program` says `blocked` with that kind. Removing the
  tag, or the agent working again, returns the state to the program's report
  at the next poll.
- An older CLI or server reading a newer sandbox agent's report drops the
  unknown kind (`PrimaryPosted`) and shows plain `blocked`; an older CLI's
  `wait --until blocked` ends, plain `blocked`, on a waiting box. An older
  sandbox agent reports as today.
- When the box was given its tag is held in the sandbox agent's memory. After
  the agent restarts it is the meta file's last change, so a wait resuming
  just past a derived `blocked` can end once more on it if the file was edited
  while the box waited.
- A wait for `blocked` on the primary terminal reads the meta file and the shim's
  record once a second while it holds.
