# 26-12-04-219 — A program registers its restart command over OSC 7577

- **Status**: Accepted with #2080 (narrows [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §4, a relaunch typing the harness's `--resume`, to a terminal whose
  program has reported no resume record; keeps [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
  as it stands)
- **Date**: 2026-12-04
- **Issue**: [#2077](https://github.com/discobox-ai/discobox/issues/2077)
- **Relates to**: [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md)
  (a harness is a shell's typed-in job); [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
  (a terminal's exec id is its identity, and it revives in place);
  [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §§3–4 (the `discobox-harness-run [--resume]` convention);
  [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  (a program reports its status over OSC 7501, kept by the shim);
  [26-10-24-650](26-10-24-650-a-stopped-sandbox-can-change-its-harness.md)
  (a stopped sandbox can change its harness);
  [26-12-01-209](26-12-01-209-a-harness-reads-its-prompt-from-a-file-the-agent-writes.md)
  (a harness reads its prompt from a file the agent writes)

## Context

When a terminal is started again, after it or its box stopped, the sandbox
agent relaunches it in place (ADR 0038). What it types into the fresh login
shell is the harness's relaunch command, `discobox-harness-run --resume`,
with the box's prompt in the file `DISCOBOX_PROMPT_FILE` names
(`terminal/service.go` `reviveStartupCommand`, ADR 0086 §§3–4, ADR
26-12-01-209). Each harness's launcher turns
`--resume` into its own guess. Claude Code's continues the directory's newest
conversation when one exists (`harness/claude-code/launch.sh`), which is not
necessarily the one this terminal was running. Nothing lets the program in the
terminal say how it is resumed, though only it knows: Claude Code knows its
session id, an editor knows the file it has open.

That is a terminal problem, not a discobox one, and it has a published
answer: OSC 7577, the [Program Resume
Protocol](https://www.superlogical.com/rex/docs/build/program-resume), rev
0.6. A program reports to its terminal the argv and directory that resume
it, signed with a token the terminal gave it; a terminal that implements the
protocol runs that when it restores the session. The Rex terminal implements
it, and reports for Claude Code from a session-start hook until Claude Code
emits it itself.

What is true at `d67c8972`:

- **Identity already holds.** A terminal's exec id survives stopping and
  starting it, and stopping and starting the box: `Relaunch` reuses the id and
  starts a new unit generation (`-g<N>`), and `EnsurePrimary` revives the
  existing primary rather than making a sibling (ADR 0038; tests in
  `terminal/service_revive_test.go`).
- **Terminal records live in the box.** The sandbox agent's sqlite store holds
  each exec's immutable record (`exec_records`) and its last observed state
  (`exec_states`). The server keeps no terminal record: it sees terminals
  through the box's agent status and its last inventory.
- **The shim already parses the program's output.** Each TTY exec's shim runs
  a screen emulator over everything the program writes, and handles OSC 7501
  there (ADR 26-10-16-424). The shim is its own process and already opens its
  own connection to the agent's store, for the transcript and the exec's
  events (ADR 0028).

## Decision

### 1. A box's terminals implement OSC 7577 as published

Every TTY terminal in a box is a terminal of the Program Resume Protocol, rev
0.6, as the spec says, with no format or key of discobox's own: a program
that speaks it is resumed in a discobox as in any terminal that does.

- **The token.** Each run of a terminal gets a new random token (32 hex
  characters) in its program's environment as `OSC7577_TOKEN`, and nowhere
  else. One inherited from the agent or named in the request is removed. A
  report's `mac` must be the SHA-256 of its body and the token; one that is
  not, or whose `time` is not within 60 seconds, is ignored, so text the
  terminal only prints (a file shown with `cat`, a web page) cannot choose
  what it runs. A terminal whose program runs as root gets no token and
  takes no reports, as the spec asks.
- **Checking.** The root module's `pkg/programresume` checks a report as
  the spec orders it (MAC and time, then the grammar, `need`, `argv` or
  `clear`, each element's and `cwd`'s rules), against the spec's test
  vectors.
- **The pid.** A report's pid must be a live process whose controlling
  terminal is this one; a report from any other is rejected. A report whose
  `time` is earlier than that pid's last accepted one is ignored. A report is
  checked as the terminal reads it, so one from a process already gone is
  rejected; a program reports while it runs, as the spec's examples do.
- **One record per terminal**, owned by the pid that reported it. A report
  from a descendant of the live owner is ignored, so a wrapper that reports
  itself keeps its record when what it runs reports too. A rejected report
  from the owner, its `clear=1`, or the owner exiting while the terminal
  goes on removes the record. The shim checks the owner each second and
  waits 2 seconds once it is gone, and keeps the record when the terminal is
  closing (its main process exited, or the shim was told to stop): a program
  ended by its terminal or box stopping is exactly what a resume is for.
  While it closes, the terminal can no longer check a pid against itself, so
  it takes a report only from the live owner it checked before, which may
  still replace the record (an editor saving its session on the way out) or
  clear it, and ignores every other; nothing else then removes the record.

### 2. The shim stores it on the terminal, in the box

The shim writes each record through its own store connection, to the table
`exec_restart_commands` keyed by exec id: the argv, the cwd, the uid the run
ran as, the scope of the run (§3), and when it was reported. The newest
replaces the last; a removal deletes the row. Each change is an exec event
(`exec.restart.registered`, `exec.restart.removed` with its reason), so the
trail says what was reported, what removed it, and when.

- The write is queued off the emulator, which runs under the stream lock, and
  only the newest pending change is kept. The shim flushes it before it
  exits, so a report just before a stop is not lost.
- It is the terminal's, not the run's: it survives the program's run, the box
  restarting, the sandbox agent restarting and the server restarting, until
  it is replaced, removed, consumed by a revive (§3), or the terminal is
  deleted (`DeleteExecRecord` removes it with the record).
- The exec's records carry it as `Exec.Restart`, read from the store like the
  metadata, never from the exec's runtime file.

### 3. A record wins over `--resume`, once

When `terminal.Service.Revive` relaunches a terminal with a record, it resumes
the record in place of the harness's relaunch command. With none it types
`discobox-harness-run --resume`, as before, the box's prompt in the file
`DISCOBOX_PROMPT_FILE` names (ADR 26-12-01-209). That file is in a resumed
program's environment too, for a program whose record says to send it.

- **No shell text.** The revive types `discobox-resume`, a sandbox agent
  personality, with the record in `DISCOBOX_RESUME`. It chdirs to the
  record's `cwd` and executes its argv, its first element found on `PATH`,
  in the shell's environment. No element passes through the shell, and no
  shell function, alias or builtin can stand in for the program, as the spec
  requires. A primary runs it behind the source's pre-harness gate
  (`discobox-primary-run`), as any primary launch.
- **Same user, existing directory.** A record reported by another uid than
  the one the revive runs as, or whose `cwd` no longer exists, is discarded,
  and the terminal starts as it would with none.
- **Once.** `Relaunch` consumes the record before the run starts, whatever it
  did with it, so a resume that fails is not retried and leaves the person at
  the shell; the resumed program reports anew when it starts.
- **Only under the harness that made it.** Each run carries a restart scope,
  which the terminal layer sets to the sandbox's harness config ID
  (`execs.CreateRequest.RestartScope`, opaque to `execs`), and each record is
  stored under its run's. A revive uses a record only under the harness the
  sandbox runs now, and keeps one from another, unused, for a switch back: a
  stopped sandbox may change its harness (ADR 26-10-24-650 §4), and a
  harness's resume argv may be its own launcher's. The ID is the server's
  (ADR 0123), so a transferred sandbox falls back to `--resume` until its
  program reports again.
- `terminal.Service.RestartCommand` is that rule: the revive uses what it
  returns, and `SandboxExec.restartCommand` and `restartCwd` show the same.
  A stopped sandbox is answered from what it last posted, and after a harness
  switch the server drops both, as it rewrites `currentHarnessId`.
- It applies to every terminal that revives, the shell harness's too.
- Each relaunch's `exec.relaunched` event records the record's argv and cwd
  and what it did with it (`restartUse`), and the agent logs the same.

### 4. It runs only in the terminal it came from

The record comes from a process the terminal started and that runs on it,
which the token and the pid prove, and runs only as that terminal's
typed-in job, as the same user, in the same box. It gains nothing that
process did not have. Nothing outside the box runs it: the server and the
CLI only show it, escaped as every view of what a box wrote is.

### 5. It is shown with the terminal

`SandboxExec` gains `restartCommand` and `restartCwd`, present while a record
counts. `discobox admin terminal ls` shows the argv in a `RESTART` column,
`-` when there is none.

### 6. Discobox reports for Claude Code, and for no other harness

Claude Code does not emit OSC 7577, so the claude-code harness reports for
it, as Rex does:

- A second `SessionStart` hook,
  `/usr/local/libexec/discobox/claude-code-restart`, reads the session id
  from the hook's input and reports
  `discobox-harness-run --resume-session <id>` in claude's directory, under
  claude's pid, signed with the terminal's token, to the terminal of the
  claude the launcher started (its standard output, found through `/proc`).
  Not to `/dev/tty`: Claude Code starts a hook in a session of its own, with
  no controlling terminal. It runs as each session starts, is resumed, or is
  begun anew by `/clear`, so the record follows the session the terminal
  shows.
- The launcher keeps the token out of claude's environment, where every
  command claude runs, and so the conversation, could print it: it moves it
  to a 0600 file whose path the hook reads
  (`DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE`). The spec asks a program to keep
  the token from what it starts.
- A terminal belongs to the user its program runs as, as `login` and `sshd`
  make a session's terminal its user's: the sandbox agent, which opens it as
  root, gives it to that user before the program starts. Without that the
  hook, as the user, could not open its own claude's terminal. A terminal
  that cannot be given away (no `CAP_CHOWN`, an unmapped uid) is kept and
  logged, and its program started all the same: only the report is lost.
- The session claude started on the box's prompt is reported with a marker,
  `--resume-session <id> --startup`; one begun by `/clear` or resumed is
  reported without it. The launcher's `--resume-session` resumes that
  session with `claude --resume <id>` when its transcript exists, and
  otherwise starts fresh: with the box's prompt from `DISCOBOX_PROMPT_FILE`
  when the report says `--startup`, since that prompt was never sent, and
  with none otherwise. It never continues the directory's newest
  conversation, which may be another terminal's. The prompt itself is never
  in the report, so a prompt of any length or lines is carried, and it is
  not shown as the terminal's restart command or logged with it.
- The reported argv is the launcher, not `claude`, so a resume still prepares
  source-scoped memory and the capture state as every launch does.
- The hook reports only for the claude the launcher started. The launcher
  exports `DISCOBOX_CLAUDE_CODE_PID`, the pid `claude` keeps when the
  launcher execs it, and the hook reports only when that is its parent or
  its parent's parent: Claude Code runs a hook through `/bin/sh -c`, and that
  shell may stay the hook's parent rather than exec it. A `claude -p` that
  one of Claude Code's tools runs inherits the variable, but its hooks run
  under that claude, so it reports nothing.

Every other harness keeps `--resume`. A CLI that wants a terminal to resume
its session emits OSC 7577 itself, in a box as in any terminal; discobox adds
no hook for it.

## Alternatives rejected

- **A format of discobox's own under OSC 7577** (`token=…:cmd=<base64 of a
  NUL-joined argv>`, the token sent in the clear, an empty `cmd` clearing,
  the command typed into the shell quoted). It was this ADR's first draft,
  written without looking for prior art. The number was already the Program
  Resume Protocol's, so a program that speaks the protocol would have been
  ignored, and one written for discobox's format would have been ignored by
  every other terminal. It also sent the token itself, which the spec forbids,
  and made shell text of the argv.
- **A number of discobox's own for the same thing.** Programs would have to
  speak two protocols to be resumed in two terminals; the published one
  already does everything a box needs.
- **Reporting on Claude Code's first prompt (`UserPromptSubmit`)** rather
  than at session start, so a terminal stopped before its first prompt still
  restarted with `--resume` and its prompt. Rex's hook reports at session start,
  and the record would lag `/clear` and resumes by a prompt. A terminal
  stopped before the box's first prompt is saved still sends it: the
  session's report marks it as the one started on the prompt (§6).
- **Typing the argv into the shell, quoted.** The spec forbids building shell
  text from any part of an element, and a shell function or alias named
  like the program would run in its place.
- **Retrying a resume that failed.** The spec advises against it, and a
  record that fails once (its session deleted) would fail on every start.
- **Storing it in the server.** The server keeps no terminal record. The box
  revives its own terminals, its primary at boot among them, without asking
  the server anything, and its store already survives the box and the server
  restarting.
- **Having the agent read it from the shim's status and store it.** The agent
  reads a shim's status only when something asks for it. A program that
  reports and then stops would have its record lost with the shim.
- **Clearing every record when the sandbox's harness changes.** The agent
  keeps no record of the harness a sandbox ran before, and the scope costs
  one column. A sandbox switched back resumes where it was.
- **Claude Code reporting `claude --resume <id>`.** It would skip the
  launcher's memory and capture setup, and it fails on a session that has no
  message yet, the failure #1421 fixed for `--continue`.
- **Reporting the bare session id, falling back to `--continue`.** A
  terminal stopped before its first prompt was saved would lose the prompt,
  and `--continue` resumes the directory's newest conversation, which may be
  another terminal's: the failure this ADR exists to fix.
- **The prompt itself in the report**, after the session id. The protocol
  takes no control character in an argv element and the terminal no
  sequence over 4096 bytes, so a multi-line or long prompt could not be
  reported at all, and its terminal fell back to `--continue`, the
  directory's newest conversation. It also showed the prompt as the
  terminal's restart command. The agent already gives every revive the
  prompt file.
- **Leaving the token in claude's environment for the hook.** Every command
  claude runs would inherit it, and anything that prints the environment
  would put it in the conversation.

## Deferred

- **The console** ([#2078](https://github.com/discobox-ai/discobox/issues/2078)).
  It shows nothing of the record yet. Revisit when the terminal list shows
  per-terminal detail beside the state.
- **The other built-in harnesses** (Codex, OpenCode, Copilot, omp, pi;
  [#2079](https://github.com/discobox-ai/discobox/issues/2079)). Not by a
  discobox hook: each is resumed by session once its CLI emits OSC 7577.

## Consequences

- A Claude Code terminal that is started again resumes the session it was
  running, not the directory's newest one, and any other program that
  speaks the protocol is resumed too.
- A resume that fails leaves the person at the login shell, once; the next
  start uses the harness's relaunch command unless the program reported
  again.
- Every process a terminal starts sees its token unless a program between
  removes it, so a program the shell runs can report too. It could equally
  run its argv directly.
- The argv and cwd are shown in the API and the CLI. A program that puts a
  secret in its argv shows that secret, as it would in its startup command.
- Every terminal in a sandbox, the primary and every `exec -t` included, is
  owned by the user its program runs as, where before it was root's. Any
  process of that user can open it by name, write to it, and read what is
  typed into it, as on a machine one logs in to. That user's processes could
  already read the token and act as the program. A terminal whose program
  runs as root stays root's, and a runtime that cannot change a file's owner
  keeps the root-owned terminal and loses only the reports.
- The Claude Code hook writes to the terminal while Claude Code draws, once a
  session. A write that lands inside one of its escape sequences can garble
  one frame of its screen, which its next redraw repairs.
