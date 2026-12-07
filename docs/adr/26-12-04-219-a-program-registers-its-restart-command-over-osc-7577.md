# 26-12-04-219 — A program registers its restart command over OSC 7577

- **Status**: Accepted with #2080 (narrows [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §4, a relaunch carrying the prompt, to a terminal whose program has
  registered no restart command; keeps [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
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
  (a stopped sandbox can change its harness)

## Context

When a terminal is started again, after it or its box stopped, the sandbox
agent relaunches it in place (ADR 0038). What it types into the fresh login
shell is the harness's relaunch command, `discobox-harness-run --resume`
followed by the box's first prompt (`terminal/service.go`
`reviveStartupCommand`, ADR 0086 §§3–4). Each harness's launcher turns
`--resume` into its own guess. Claude Code's continues the directory's newest
conversation when one exists (`harness/claude-code/launch.sh`), which is not
necessarily the one this terminal was running. Nothing lets the program in the
terminal say how it is resumed, though only it knows: Claude Code knows its
session id, a shell script knows its own arguments.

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

### 1. OSC 7577 carries an argv and the terminal's token, and an empty argv clears it

A program registers the command that restarts it by writing, to its terminal:

```
OSC 7577 ; token=<token> : cmd=<base64 argv> ST
```

- The body is `key=value` pairs separated by `:`, as OSC 7501's is, in any
  order.
- `token` is the one the terminal gave the program it runs, in its
  environment as `DISCOBOX_RESTART_TOKEN`: random, new for each run, and
  given to nothing else. A report without it is ignored whole. A terminal
  shows whatever its programs print, and a file shown with `cat`, a commit
  message, a web page fetched with `curl` can all hold this sequence. Without
  the token, any of them could choose what the terminal runs when it is next
  started; with it, only a process the terminal started, which could run that
  command anyway, can register.
- The argv is its arguments joined by NUL bytes, then base64 encoded
  (standard alphabet, padding optional). `printf 'claude\0--resume\0%s' "$id" |
  base64 -w0` makes one.
- Each argument is UTF-8 with no control character (C0, DEL or C1); the first
  is not empty. A sequence is at most 4096 bytes, as for OSC 7501. ST may be
  `ESC \` or BEL.
- A body with the token and no `cmd`, or an empty one, clears the
  registration: `OSC 7577 ; token=<token> ST`.
- Other keys are ignored, so the format can grow without breaking a program
  that sends them. A report that breaks any rule above is ignored whole: it
  neither registers nor clears.

The parser is the root module's `pkg/restartcommand`, beside OSC 7501's
`pkg/programstatus`.

### 2. The shim stores it on the terminal, in the box

The shim's emulator handles OSC 7577 and writes each registration through its
own store connection, to a new table `exec_restart_commands` keyed by exec id:
the argv, the scope of the run that registered it (§3), and when it was
registered. The newest replaces the last; a clear
deletes the row. Each change is also an exec event
(`exec.restart.registered`, `exec.restart.cleared`), so the trail says who
registered what, and when.

- The write is queued off the emulator, which runs under the stream lock, and
  only the newest pending registration is kept. The shim flushes it before it
  exits, so a registration just before a stop is not lost.
- It is the terminal's, not the run's. Unlike an OSC 7501 record, it survives
  the program exiting, the terminal's next run, the box restarting, the
  sandbox agent restarting and the server restarting. It ends when it is
  replaced, cleared, or the terminal is deleted (`DeleteExecRecord` removes it
  with the record).
- The exec's records carry it as `Exec.RestartCommand`, with its scope as
  `Exec.RestartCommandScope`, read from the store like the metadata. Neither
  is written to the exec's runtime file.

### 3. A registered command wins over `--resume`

When `terminal.Service.Revive` relaunches a terminal, it types the registered
command in place of the harness's relaunch command, exactly as registered,
with no prompt after it. With none registered it types
`discobox-harness-run --resume '<prompt>'`, as today.

- A registration counts only under the harness that made it. Each run of a
  terminal carries a restart scope, which the terminal layer sets to the
  sandbox's harness (`execs.CreateRequest.RestartScope`, opaque to `execs`),
  and the shim stores each registration under its run's scope. A revive uses
  the registration only when its scope is the harness the sandbox runs now. A
  stopped sandbox may change its harness (ADR 26-10-24-650 §4), and the
  command a harness registered is its own launcher's: Claude Code's
  `--resume-session` would reach Codex's launcher as a prompt. The
  registration is kept, and counts again if the sandbox goes back.
- The scope is the harness's config ID, the only identity of its harness the
  sandbox is given, and it is the server's (ADR 0123). A sandbox transferred
  to another server therefore falls back to `--resume` until its program
  registers again; Claude Code does at its next prompt. The fallback is what
  the sandbox did before this ADR, never a wrong command.
- `terminal.Service.RestartCommand` is that one rule: the revive types what it
  returns, and `SandboxExec.restartCommand` shows the same, so a registration
  that does not count is not shown. A stopped sandbox is answered from what it
  last posted, and after a harness switch the server drops a `restartCommand`
  posted under the previous harness, as it rewrites `currentHarnessId`
  (ADR 26-10-24-650 §4).

- A primary still runs it behind the source's pre-harness gate
  (`discobox-primary-run`): the gate belongs to the source, whatever runs
  after it.
- It applies to every terminal that revives, the shell harness's too. A
  program typed into a shell terminal that registers itself is restarted
  there.
- Each relaunch's `exec.relaunched` event records the startup command it typed
  and whether it was the registered one, and the agent logs the same line.

### 4. It runs only in the terminal that registered it

The command comes from a process the terminal started, which the token
proves (§1), and runs only as that same terminal's typed-in job, as the same
user, in the same box. It gains nothing that process did not have. Nothing
outside the box runs it: the server and the CLI only show it, escaped as
every view of what a box wrote is.

### 5. It is shown with the terminal

`SandboxExec` gains `restartCommand`, present while one is registered.
`discobox admin terminal ls` shows it in a `RESTART` column, `-` when none is
registered.

### 6. Claude Code registers its session

The claude-code harness registers itself, so `--resume` is its fallback:

- A second `UserPromptSubmit` hook,
  `/usr/local/libexec/discobox/claude-code-restart`, reads the session id
  from the hook's input and writes OSC 7577, with the terminal's token, to
  the terminal of the claude the launcher started (its standard output,
  found through `/proc`), registering
  `discobox-harness-run --resume-session <id>`. Not to `/dev/tty`: Claude
  Code starts a hook in a session of its own, with no controlling terminal.
  It writes only when the session differs from the one it last registered,
  so a session change after `/clear` or a resume is registered at its first
  prompt.
- A terminal belongs to the user its program runs as, as `login` and `sshd`
  make a session's terminal its user's: the sandbox agent, which opens it as
  root, gives it to that user before the program starts. Without that the
  hook, as the user, could not open its own claude's terminal. A terminal
  that cannot be given away (no `CAP_CHOWN`, an unmapped uid) is kept and
  logged, and its program started all the same: only the registration is
  lost, and the terminal restarts with `--resume`.
- On a prompt, not when the session starts: until a prompt is sent, the
  session has nothing to resume, and the box's own prompt has not reached it.
  A terminal stopped before then still restarts with
  `--resume '<prompt>'`, which sends that prompt.
- The launcher's `--resume-session <id>` resumes that session with
  `claude --resume <id>` when its transcript exists. Otherwise it does what
  `--resume` does with no prompt: it continues the directory's newest
  conversation if there is one, and starts fresh if not. A session whose
  prompt was never saved (claude stopped as it was sent) has no transcript,
  and `claude --resume` would fail on it.
- The registered command is the launcher, not `claude`, so a restart still
  prepares source-scoped memory and the capture state as every launch does.
- The hook registers only for the claude the launcher started. The launcher
  exports `DISCOBOX_CLAUDE_CODE_PID`, the pid `claude` keeps when the
  launcher execs it, and the hook registers only when that is its parent or
  its parent's parent: Claude Code runs a hook through `/bin/sh -c`, and that
  shell may stay the hook's parent rather than exec it. A `claude -p` that
  one of Claude Code's tools runs inherits the variable, but its hooks run
  under that claude, so it cannot replace the terminal's registration with
  its own session. A `claude` a person types into a shell terminal registers
  nothing either.

The other built-in harnesses keep `--resume` until each registers itself, in a
change of its own.

## Alternatives rejected

- **A shell string as the payload.** It would be typed verbatim, so a newline
  in it would type two commands, and quoting would be every program's problem.
  An argv is checked argument by argument and quoted by
  `execs.QuoteShellCommand`, as every startup command is.
- **Carrying a working directory and environment.** A revived terminal starts
  in its exec's own working directory, which is where its program ran.
  Environment values would be kept in the store and shown in the API, and a
  program can already put `env K=V` in its argv. See Deferred for the
  directory.
- **Storing it in the server.** The server keeps no terminal record. The box
  revives its own terminals, its primary at boot among them, without asking
  the server anything, and its store already survives the box and the server
  restarting.
- **Having the agent read it from the shim's status and store it.** The agent
  reads a shim's status only when something asks for it. A program that
  registers and then stops would have its registration lost with the shim.
  The shim writes it as it arrives, as it writes the transcript.
- **Registering through the hook socket, or an agent route keyed by the
  terminal's id.** Either would keep printed text out, as the token does, but
  only programs that know Discobox's socket or route could register. OSC 7577
  with a token from the environment is open to any program in a terminal, and
  the issue asks for a terminal sequence.
- **Accepting OSC 7577 without a token, or only for an allow-listed first
  argument.** Without one, text a terminal merely prints chooses what it runs
  next. An allow-list of `discobox-harness-run` still lets that text choose
  its arguments, which are the harness's prompt.
- **Registering when Claude Code's session starts.** The session has no
  conversation and the box's prompt has not reached it yet, so a terminal
  stopped then would restart without the prompt it was given.
- **Clearing every registration when the sandbox's harness changes.** The
  agent keeps no record of the harness a sandbox ran before, and the scope
  costs one column. A sandbox switched back resumes where it was.
- **Claude Code registering `claude --resume <id>`.** It would skip the
  launcher's memory and capture setup, and it fails on a session that has no
  message yet, the failure #1421 fixed for `--continue`.
- **Dropping the registration when the program exits, as OSC 7501's live
  records are dropped.** The registration exists to outlive its program.
- **Keeping the prompt after a registered command.** The program said exactly
  what restarts it, and Claude Code registers only once its session holds the
  prompt.
- **A relay the Claude Code launcher starts, holding claude's terminal and
  writing the reports the hook sends it over a FIFO**, instead of giving a
  terminal to its user. It would leave every other terminal as it is, but
  adds a process per claude to start, keep alive and end with it, and a
  channel to secure, all to reach a terminal the user's own program already
  writes to. A terminal owned by the user who runs in it is what `login` and
  `sshd` give every session, and what the next harness's hook will need too.

## Deferred

- **A working directory (`cwd=`).** Revisit when a program needs to be
  restarted somewhere other than where its terminal starts.
- **A support probe (`OSC 7577 ; ?`).** A terminal that does not know 7577
  ignores it, so a program needs no answer before it sends one. Revisit if a
  program needs to know whether it will be restarted.
- **The console** ([#2078](https://github.com/discobox-ai/discobox/issues/2078)).
  It shows nothing of the registration yet. Revisit when the terminal list
  shows per-terminal detail beside the state.
- **The other built-in harnesses** (Codex, OpenCode, Copilot, omp, pi;
  [#2079](https://github.com/discobox-ai/discobox/issues/2079)), each once its
  CLI can resume a session by id.

## Consequences

- A Claude Code terminal that is started again resumes the session it was
  running, not the directory's newest one.
- A registered command that fails (its session was deleted) fails on every
  restart, leaving the person at the login shell, until the program registers
  another or something in the terminal sends the clearing sequence:
  `printf '\033]7577;token=%s\033\\' "$DISCOBOX_RESTART_TOKEN"`.
- Every process a terminal starts sees its token, so a program the agent in
  it runs can register too. It could equally run its command directly.
- The argv is shown in the API and the CLI. A program that puts a secret in
  it shows that secret, as it would in its startup command.
- Every terminal in a sandbox, the primary and every `exec -t` included, is
  owned by the user its program runs as, where before it was root's. Any
  process of that user can open it by name, write to it, and read what is
  typed into it, as on a machine one logs in to. That user's processes could
  already read the token and act as the program. A terminal whose program
  runs as root stays root's, and a runtime that cannot change a file's owner
  keeps the root-owned terminal and loses only the registration.
- The Claude Code hook writes to the terminal while Claude Code draws, once a
  session. A write that lands inside one of its escape sequences can garble
  one frame of its screen, which its next redraw repairs.
