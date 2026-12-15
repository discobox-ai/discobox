# 26-11-25-752 — A box serves its provisioning log, per item or combined, and a client waiting on it tails it

- **Status**: Accepted (extends [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §6's `provision.json` with a feature's times, and gives the per-feature logs
  of `sandbox-agent/provision` a line format of their own)
- **Date**: 2026-11-25
  Accepted by the owner by merging #1854, 2026-11-29;
  amended in implementation, before anything shipped against it, 2026-12-03
  (§3's older log's name, §4's status signal) and 2026-12-09 (§5's
  redaction of a token as a URL's user name and of fragment parameters)
- **Issue**: [#1789](https://github.com/discobox-ai/discobox/issues/1789)
- **Relates to**: [26-11-24-336](26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md)
  (Proposed), a running step's `progress` and the CLI's wait line, which §7
  builds on and does not replace;
  [26-11-23-004](26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
  §4, a snapshot build's feature logs read through its pool, whose shape §4
  matches;
  [26-11-19-797](26-11-19-797-a-box-reprovisions-its-failed-features-on-its-own-a-few-times-and-shows-what-still-failed.md),
  the automatic attempts whose output §§2–3 keep apart;
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md),
  the request uses §5 picks from.

## Context

At `335f55f9`:

- **Each feature has one log.** `Runner.output`
  (`sandbox-agent/provision/runner.go`) opens
  `/var/log/discobox/provision/<feature>.log` (`provision.LogDir`) with
  `O_APPEND`, mode 0644, on a feature's first step. `runCommand` hands it a
  script's stdout and stderr as they are. The agent's own typed steps
  (`packages`, `download`, …, `steps.go`) write to the same writer.
- **A line in it says nothing about itself.** No time, no step, no attempt.
  A reprovision (ADR 26-11-11-560), an automatic attempt (ADR 26-11-19-797)
  and a later boot all append to the same file, with nothing between them.
  So neither "all items interleaved in time order" nor "the attempt before
  this one" can be read out of the files as they are.
- **A feature's status has no times.** `provisionspec.FeatureStatus`
  (`pkg/provisionspec/status.go`) carries `state`, `how`, `version`, `async`,
  `step`, `log`, `reason`, `error`. The tracker
  (`sandbox-agent/provision/tracker.go`) hears of a step as it starts (`step`)
  and of a feature as it ends (`finish`), and records neither moment.
- **No route serves the logs.** A client can read one file through the files
  API (`read-sandbox-file`, `api/openapi/sandbox.yaml`) with an offset, which
  needs `files:read`, and can't follow it. The nearest log route,
  `list-sandbox-service-logs`, returns a transcript and doesn't follow.
- **A box still provisioning answers reads.** The server's request uses
  (`server/internal/resources/sandboxes/DESIGN.md`, "What a request is for")
  answer a read or an inspect at once on a box that isn't usable yet. Only an
  action waits for readiness. So the agent can serve a route while the wait it
  is for is going on.
- **The wait shows one line.** `watchProvisioning`
  (`cli/internal/cli/provisionwatch.go`) polls the sandbox every 500 ms and
  reports `provisioning <feature> / <step> — waiting <elapsed>`. The console
  narrates the same line in its waiting dialog (`cli/internal/tui/narration.go`).
  ADR 26-11-24-336 §7 would add a step's progress to that line.
- **A snapshot build's logs have a route** (ADR 26-11-23-004 §4, PR #1647, open):
  `admin pool snapshot logs POOL KEY [--feature F] [--tail N] [-f]`, a
  fixed `tail` of the same files through the build's guest, `--tail` 200 by
  default and 0 for all.

The triage on #1789 named five choices: the log's format, how much of it is
kept, the transport, who may read it, and how tailing relates to 336's wait
line. Each is settled below.

## Decision

### 1. The agent stamps every line it writes to a feature's log

The writer the runner hands a feature's steps stops being the file. It is a
line stamper in front of the file: it splits what arrives on `\n` and writes
each line to `<feature>.log` behind a prefix the agent writes:

```
2026-11-25T10:04:31.123Z 2 cli | added 3 packages in 41s
2026-11-25T10:04:31.123Z 2 cli ! npm warn deprecated …
```

- **Time**, UTC, to the millisecond, when the agent read the line.
- **Run** (§2), the run the line belongs to.
- **Step**, the step's name from `provision.yaml`.
- **Stream**: `|` for stdout, `!` for stderr, `#` for a line the agent
  writes itself (§2's markers, a step's start and end and its exit status).
  stdout and stderr get separate pipes so the two are told apart; each keeps
  its own order, and lines of the two are ordered by when the agent read
  them.

A program's partial line (a progress meter's `\r`, a prompt with no newline)
is written once it is 4 KiB long, or once nothing more has arrived on its
stream for a second, and its continuation is a line of its own with the same
prefix. Bytes are written as they came, `\r` and escapes included: the
reader escapes them, as it escapes every box string.

The prefix is the agent's, and the line's text comes after it, so a script
can't write a line that reads as another step's, another run's, or as one of
the agent's own `#` lines. The file is still read by a person with
`tail -f`, and the paths in `provision.json` and in a failed feature's error
(`(log: …)`) are unchanged.

### 2. A run is numbered, and the log marks where it starts

Every provisioning run the agent starts — the boot's, a person's
reprovision, an automatic attempt — takes the next number in a counter the
agent keeps beside the step records, so it survives a restart and a reboot.
Before a feature's first line in a run, its log gets one `#` line naming the
run: its number, why it ran (`boot`, `reprovision`, `retry 2/3`), and the
boot (`/proc/sys/kernel/random/boot_id`). A feature a run doesn't touch (ready,
off) gets no marker and no lines in it.

`provision.json` gains the current run's number and start time on the
document, so a client knows which run "now" is.

### 3. A feature keeps its current log and the one before

Attempts and boots stay in one appended file, split by §2's markers. At the
start of a run, a feature log larger than 4 MiB is renamed to
`<feature>.log.1`, replacing any earlier one, and a new one is begun. (Amended:
it first said `<feature>.1.log`, which is also the current log of a feature
named `<feature>.1`.) So a
feature keeps at least its current run and, as far as 4 to 8 MiB reach, its
earlier ones. A log written before §1 (no prefix) is renamed the first time
a run starts, so a stamped file never holds unstamped lines, and the reader
(§4) serves an unstamped file's lines with no time, step or run.

A run's output is never split across files: the rename happens only between
runs.

### 4. The agent serves the logs on a route of its own, followed or not

The sandbox agent serves `GET …/provision/logs`. The server forwards it from
`/projects/{p}/sandboxes/{s}/agent/provision/logs`, as it forwards the
agent's other routes. It takes:

| Parameter | Means |
| --- | --- |
| `item` (repeatable) | The features to read. None means all. A name that isn't a feature the box reports is refused, never read as a path. |
| `tail` | Lines from the end of what was selected, 200 by default, 0 for all, as `admin pool snapshot logs` takes it. |
| `run` | Only this run's lines (§2). Without it, every kept run. |
| `follow` | Keep the response open and send new lines as they're written, until the client leaves. |

It answers with records, one per log line, each with its item, time, run,
step, stream and text, merged across the selected items in time order. A
line from §3's older files comes before the current file's lines of the same
item. Items whose stamps tie keep their file order.

With `follow`, the response is a stream that also carries the document's
status (`provision.json`) as an event: first, before any line, and again each
time it changes, behind the lines written before the change. (Amended: it
first said each time the tracker's change signal, `Tracker.Changes`, fires.
That signal never moves on a step, which §§7–8 show, so the agent compares
the document as it reads the new lines instead.) So one
connection gives a client the item list and the log, which is what §§7–8
show, and it doesn't poll the sandbox for status while it follows. The
stream doesn't end when provisioning does: a client stops following when it
wants to (§7 says when the CLI does).

This is a new route rather than a follow mode on the files API, because the
files API reads one path and knows nothing of items, runs or status. A
combined, filtered, merged read needs the agent's knowledge of which
features exist and what each line is. The route reads only the fixed
`LogDir`, never a path a caller names.

### 5. Reading the log is reading a process's output

The route takes the scope that reads a process's output, `exec:read`, as the
exec and service log routes do, and is an **inspect** in the server's table
of request uses:

- On a running box, it is answered at once, ready or not. That is its point.
- A stopped box is never started for it. Starting one would begin a new run
  and append to the log being read. The route is refused with a conflict
  saying the box isn't running, and the client shows what the box last
  reported (`agentStatus.provision`).

Serving it over the API widens who can read the log from "a shell in the
box" to "a holder of `exec:read`". That is accepted, with the route
redacting what looks like a credential in a URL (owner, on #1789):

- A holder of `exec:read` already reads every terminal's and service's
  output, where the same programs print the same URLs. And nothing from the
  log goes into `provision.json`, which a reader of the sandbox's status
  alone sees: that is what ADR 26-11-24-336's rejected (a) objected to.
- **The route redacts, the file doesn't.** Before a line leaves the agent,
  the value of a URL query parameter whose name looks like a credential
  (`token`, `sig`, `signature`, `key`, `secret`, `password`, `auth`, and
  their common spellings, such as `access_token` and `X-Amz-Signature`), and
  the password of a URL's user info, are replaced with `REDACTED`. The log
  on the box's disk keeps them, as it does today, for whoever already has a
  shell there. (Amended: so are a user name given with no password and 16
  characters or longer, a token in a password's place such as
  `https://ghp_…@github.com`, and the same parameters in a URL's fragment,
  where an OAuth redirect carries `#access_token=…`.)
- **It is best effort, and says so.** A token in a header a program prints,
  or in a parameter named something else, passes through. The redaction
  narrows what the widened read exposes; it doesn't make the log safe to
  share, and the route's description and `discobox provision`'s help don't
  claim it does.
- Redaction is applied per line, after the stamper (§1) has split it, so a
  URL split by §1's 4 KiB bound can escape it. That is accepted for the same
  reason.

### 6. A feature reports when it started and ended

`FeatureStatus` gains:

| Field | Holds |
| --- | --- |
| `startedAt` | When its first step started in the current run. Absent while pending, off, and for a feature the run found ready. |
| `endedAt` | When it reached `ready` or `failed` in the current run. |
| `stepStartedAt` | When the step named by `step` started. Absent when no step runs. |
| `run` | The run (§2) these times belong to. |

`startedAt`, `endedAt` and `run` stay on a done feature until a run touches
it again, so a client shows how long each item took. Like every other field
of the document, they are the box's word, shown and never acted on.

The OpenAPI's `SandboxAgentProvisionStatus` carries them as it carries the
rest of `features`. An older agent writes none, and a client shows no times.

### 7. The CLI lists the items and tails the log, and does it while it waits

- **`discobox provision DISCOBOX`** prints the item list: each item's state,
  how it was provisioned, its times (§6), its current step and, for a failed
  one, its error. With `-f`/`--follow` it then tails the combined log, or
  `--item NAME` (repeatable) one item's, with `--tail` and `--run` as §4
  takes them. Each line is prefixed with its item when more than one is
  shown. It reuses the item list's rendering of `sandboxProvisioning`
  (`cli/internal/cli/provisioning.go`) and escapes every box string
  (`cli/REVIEW.md`).
- **While `run`, `attach` or `exec` waits on provisioning**, on a terminal,
  the CLI follows §4's stream for the items readiness waits for and draws,
  in place of today's single line:
  - one line per blocking item that isn't ready, as 336 §7 renders it
    (state, step, and its `progress` once that lands), and
  - beneath them, the last few lines (a bounded window, not the whole log)
    of the items that are running.

  The block is redrawn in place and erased when the wait ends, so the
  terminal or command starts on a clean screen. If a blocking item fails,
  the CLI prints that item's last lines (from §4, `--item`, `--tail`) with
  its error before the error it exits with.
- **Not on a terminal**, the wait prints today's lines and no log, so a
  script's stderr doesn't fill with someone else's output. The log is one
  `discobox provision -f` away.
- **An older agent** has no route. The wait falls back to today's line, and
  `discobox provision` lists the items and says the box can't serve its log.

The two ADRs do different jobs and compose: 336 makes each item's line say
what its step is doing, and this one puts the log under those lines. Neither
needs the other to land first.

### 8. The console shows the items and the log

- **Its waiting dialog**, while an attach waits on provisioning, shows the
  same item list and log window as §7, from the same stream, with a key that
  cycles the log between all running items and each one.
- **A box's menu** gains a provisioning view, beside its services: the item
  list with times and errors, and the log of the selected item or of all,
  followed while the box is running. It is there whether or not the box is
  waiting, so a failed `async` item (ADR 26-11-19-797 §5) can be read after
  the fact.

## Alternatives rejected

- **A structured sidecar beside an unchanged text log**
  (`<feature>.jsonl` with every line's time, step and run, and the `.log` as
  it is). It keeps the human file byte for byte, but writes every line twice,
  and two files can disagree after a crash or a full disk. §1's prefix is one
  file both a person and the reader use, and the agent writes it, so a
  script can't forge it.
- **Stamp only step and run headers, not each line.** It's the smallest
  change and splits attempts. But a combined view needs a time for each line
  to interleave, and a step that runs for ten minutes would put all of its
  lines at its start.
- **One file per run** (`<feature>.<run>.log`). Each attempt's output would be
  a file of its own. But the files multiply with every retry and boot and
  need their own count to prune, the path in `provision.json` and in an error
  would move each run, and `tail -f` on a feature would stop at the next
  run. §3 keeps one current path and bounds what's kept by size.
- **The files API with a follow mode.** It already reads a path with an
  offset. But a combined view needs the client to open every feature's file
  and merge them, an item filter needs it to know where features' logs are,
  and the status would be a second request. It would also make the log
  readable on `files:read`, a different grant from the one that reads a
  process's output.
- **Push the log through the pool to the server, and serve it from there.**
  It would make a stopped box's log readable. But every box would send every
  byte of its provisioning output, mostly unread, and the server would hold
  it. ADR 26-11-23-004 rejected the same for a build's logs. A stopped box's
  status is still reported, and its log is read once it's running again.
- **Serve the log with no redaction.** Pattern redaction misses tokens, and
  a reader may take a redacted log as safe. But the owner chose to narrow
  what the API exposes where it costs nothing to the reader (§5).
- **Redact as the log is written.** The box's own file would lose what a
  person debugging in the box needs, and gain nothing: that person can read
  the box's environment and files anyway.
- **Serve the log as a read** (which starts a stopped box). Starting the box
  starts a run that rewrites the log being asked for (§5).
- **Tail the log on every wait, terminal or not.** A script piping `run` would
  get the box's provisioning output on stderr. §7 keeps it to a terminal.

## Open for implementation

- The wire form: a stream of server-sent events, as the exec resource stream
  is, or newline-delimited JSON. The record's field names, and the status
  event's.
- The exact prefix layout of §1 (separators, how a step name with spaces is
  written), and whether a `#` line's text is a fixed form a reader parses.
- The exact list of parameter names §5 redacts, and whether it matches
  case-insensitively and by suffix (`*_token`, `*_key`).
- Where the run counter lives, and whether `discobox-provision` (in the box)
  gains a reader of the stamped log too.
- How many log lines the wait window shows (§7), and how it fits a short
  terminal; the console's key for picking an item, and the provisioning
  view's place in the box menu (§8).
- The command's name if `provision` reads too close to `reprovision`, and
  whether `--item` is also spelled `--feature` to match
  `admin pool snapshot logs`.
- Whether a snapshot build's logs route (ADR 26-11-23-004 §4) moves to §4's
  reader once a build's logs are stamped too, so both routes give records.

## Consequences

- The runner writes each feature's output through a stamper, with stdout and
  stderr on separate pipes. A feature log's lines change shape: a person
  reading it in the box sees a prefix. Code that reads a log's text (tests,
  `features_test.go` among them) reads past the prefix.
- `provision.json` and `FeatureStatus` gain a run and times. The OpenAPI's
  agent status carries them, optional and absent from older agents.
- What the route serves is redacted (§5), so it can differ from the file
  in the box: a test or a person comparing them expects `REDACTED` where a
  credential-like parameter was.
- The sandbox agent gains one route, and the server one forwarded path in
  both OpenAPI documents, named an inspect in the request-use table.
- The CLI gains `discobox provision`, and its wait draws a block on a
  terminal instead of a line. The console's waiting dialog and box menu gain
  the item list and log.
- A feature's logs take up to 8 MiB of the box's disk, where today they grow
  without bound.
- `sandbox-agent/provision/DESIGN.md`, `server/DESIGN.md`'s forwarded routes,
  the request-use table, `cli/internal/tui/DESIGN.md` and the `discobox`
  skill's description of the provisioning log follow when the work lands.
