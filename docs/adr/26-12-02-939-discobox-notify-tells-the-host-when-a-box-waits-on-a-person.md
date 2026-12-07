# 26-12-02-939 — `discobox notify` tells the host when a box waits on a person, and the console rings for a box it is not showing

- **Status**: Accepted with #1964
- **Date**: 2026-12-02
- **Issue**: [#1960](https://github.com/discobox-ai/discobox/issues/1960)
- **Builds on**:
  [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md),
  whose Deferred host notifier and console bell this settles;
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md),
  the stream and its cursor;
  [0116](0116-a-discobox-address-names-a-server-and-a-discobox.md),
  the registered servers a client spans.

## Context

A box files a credential request while nobody has `discobox console` open,
and it waits until someone does: about 50 minutes in #1541's report. 358 put
what raises each console band on the sandbox event stream (`approvals`,
`rejections`, `harnessChanges` on every event) and deferred two things to
this decision:

- a **host notifier**: something on the person's machine that follows each
  registered server's stream and raises a notification when a box starts
  waiting on them;
- the **console** ringing the bell or notifying when a band comes up for a
  box it is not showing. Today it raises the band only in the workspace of
  the box it is about (`bannerWanted`, `cli/internal/tui/banner.go`), and
  rings nothing.

358 asked that the two share one rule for what is new. The triage on #1960
listed the questions: how the notifier starts, which backends ship first,
that shared rule, and whether the console moves onto the stream or keeps
its polls.

Today the console reads what raises a band by polling: the approval inbox
and the refusals once per beat for every server, and a harness change from
the listing (`cli/internal/cli/tui_credentials.go`, `tui.go`). Its
dismissals already name each band's occurrence (`bannerInstance`): a
request by its ID, a refusal by secret, host and first-seen
(`SecretRejection.occurrence`), a harness change by its candidate.

## Decision

### 1. One rule for what is new: an occurrence not seen before

Both consumers ask the same question of the same names. A box *has* a set
of occurrences per kind. An occurrence is **new** when the consumer has
never seen it on that box. Its names are the ones 358 §1
and the console's dismissals already use:

- an **approval** by its request ID, of any kind the inbox lists;
- a **refusal** by secret ID, host and first-seen.

An occurrence is remembered for as long as its box exists, since a name is
one occurrence's alone: a request ID is never reused, and a refusal cleared
and recorded again has a new first-seen, so it is new again. A read that
comes back without a box's occurrences (a server that did not answer this
beat) therefore cannot make them new when the next read has them. The rule
lives in one package both import (`cli/internal/attention`), and
the console's `SecretRejection.occurrence` is that package's name for a
refusal.

**A harness change does not notify.** It is an offer, not a wait: nothing
stops while it is there (the band's own precedence puts it last for that
reason), and saying whether a candidate is worth offering costs a read of
the box (358 §1). Approvals and refusals are what leave an agent stopped on
a person, and they are what both consumers announce. The console's green
band still comes up as it does today.

**Where a consumer starts is its own.** What it already holds when it first
looks is a baseline, except where §2 and §4 say otherwise.

### 2. The notifier is an explicit command: `discobox notify`

`discobox notify` runs until it is interrupted. It follows the sandbox event
stream of every server the client lists (the primary and each registered
server, 0116), each in its own project as `ls` reads it, and for each event
applies §1 to the box's `approvals` and `rejections`. A new occurrence
raises one notification for the box, which names:

- the box (its name, and its server's when the client lists more than one).
  The name is the one `ls` shows (the box's display name), read once for
  the notification, since the event's `name` is still the handle the box
  was created with (26-12-01-572 is Proposed). The agent in the box can set
  that name like any title: a notification is a
  prompt to look, and what is approved is approved where the request is
  shown by what the box cannot set (the console's card, `secret request`);
- what it waits on, and the agent's stated purpose: the request's
  justification, read with one inbox read when the event brings a new
  approval (358 §1 keeps request contents off the event); for a refusal, the
  credential and the host that refused it, from one read of the refusals.

It prints the same as a line on its own output, so a terminal it runs in is
a log of what it said.

- **A refusal shown on several boxes is announced once.** A refusal owned
  by a harness config is on every box running it (358 §1); one notification,
  naming the first box the stream brought it on, says it.
- **What is already waiting when it starts is announced, once.** The stream
  opens with each box's state now (316). A person who starts the notifier
  wants to know a box is already waiting on them; a box whose request has
  waited an hour is the case #1541 reported. After that, §1 holds: a
  reconnect (the cursor resumes, 316 §3) or a `reset` re-sends state the
  notifier has seen, and nothing it has seen is announced again.
- **It never starts a server.** A server that is down, or not yet started,
  is retried until it answers, with one line saying it is waiting; a server
  that refuses the stream (4xx) is reported and no longer followed. The
  notifier ends with an error only when it follows no server at all.
- **One per user.** It holds a lock in the client's state directory, and a
  second `discobox notify` refuses to start, naming the first's process.
  Two would announce everything twice.
- **Starting it on login** is the person's: an autostart entry, a systemd
  user unit or a launchd agent. The command's help names them.

### 3. Backends: freedesktop and macOS first, the bell everywhere

- **Linux**: `org.freedesktop.Notifications.Notify` on the
  session D-Bus (pure Go, `github.com/godbus/dbus/v5`, already in the
  workspace), which every desktop's notification daemon serves.
- **macOS**: Notification Center through `osascript` `display
  notification`, with the text passed as arguments after `--` rather than
  spliced into the script, so a box's text is never AppleScript or one of
  `osascript`'s own options.
- **The terminal bell** on the notifier's own terminal, when no native
  notification could be raised (no session bus, no daemon, `osascript`
  missing or refused), and always with `--bell`.
- **Windows: the bell only, for now.** A toast from an unpackaged program
  needs an application identity (an AUMID on a Start-menu shortcut) that the
  installer does not register. Deferred below.

A failed native notification rings the bell instead, and its reason is
printed each time it differs from the last one printed; it never stops the
notifier.

### 4. The console rings the bell for a box it is not showing

The console keeps its polls, and rings the terminal bell (BEL) when §1 finds
a new approval or refusal on a box other than the one the workspace is
showing. In the list, no box is being shown, so any box rings. The box on
screen has its band, which is the notification.

- **Its baseline is the first full read.** Until the listing, the inbox and
  the refusals have each landed once, it observes without ringing: a window
  opening on a box that is already waiting shows the `!` and the bands, and
  ringing for everything it already draws on its first frame would be noise.
- **One bell per read** that finds anything new, however many boxes it
  found it on.
- It is the bell, not a native notification. The console's terminal turns a
  bell into whatever its person configured (a dock bounce, an urgent hint, a
  tab mark), and the notifier is the native path for a person not looking
  at a console.

The console does not move onto the stream here. Its three polls already
read everything a band needs, and moving them is a change of its own
(358 Consequences); the rule in §1 is the same whichever feeds it.

## Alternatives rejected

- **Started with the background server.** The server may be remote or run
  as a system service with no session bus, one server would raise the
  notifications of only its own boxes, and a client with several registered
  servers would need one per server. What notifies is the person's machine,
  not the server's.
- **Started by `run -d`.** Every detached run would leave a process behind
  that nothing stops, and two runs would start two notifiers. A person who
  wants it always on can autostart one (§2).
- **Started by the console when it exits.** The same orphaned process, and
  a console that was never opened (the #1541 case) starts nothing.
- **Notify for harness changes.** An offer that stops nothing, at the cost
  of a read per candidate to say whether it is worth offering. It would make
  every login a box saves into a notification.
- **Counts rather than occurrences.** An answered request and a new one in
  the same event leave the count unchanged (358's own reason for IDs).
- **Remembering what was announced across restarts.** A state file of seen
  IDs would keep a restarted notifier quiet about a box still waiting on its
  person, which is the one thing it is for. Announcing what waits once per
  start costs a notification per waiting box.
- **The console on the stream now.** It would replace three working polls
  for no change in what rings. Left to its own change.
- **A Windows toast through PowerShell's identity.** It shows under
  "Windows PowerShell", can be turned off with PowerShell's notifications,
  and cannot be verified here. The bell works on every Windows terminal.

## Consequences

- A box waiting on a person reaches the host whenever `discobox notify` is
  running, with no console open.
- A console open on one box rings when another starts waiting.
- `cli/internal/attention` is the one place the rule lives; a band kind
  added later decides there whether it notifies.
- The CLI module takes `github.com/godbus/dbus/v5` as a direct dependency.

## Deferred

- **A Windows toast**, once the installer registers an application identity
  for discobox. Revisit with that, and on a Windows box to verify it.
- **The console on the event stream**, as 358 Consequences left it.
- **Notifying when a box's agent is `blocked`** without a request (its
  program reports it is waiting on a person through its status). Revisit if
  the request and refusal signals prove too narrow.
