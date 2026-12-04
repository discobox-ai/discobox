# 26-12-04-219 — A program registers its restart command over OSC 7577

- **Status**: Proposed (would narrow [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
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
  (a program reports its status over OSC 7501, kept by the shim)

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

### 1. OSC 7577 carries an argv, and an empty one clears it

A program registers the command that restarts it by writing, to its terminal:

```
OSC 7577 ; cmd=<base64 argv> ST
```

- The argv is its arguments joined by NUL bytes, then base64 encoded
  (standard alphabet, padding optional). `printf 'claude\0--resume\0%s' "$id" |
  base64 -w0` makes one.
- Each argument is UTF-8 with no control character (C0, DEL or C1); the first
  is not empty. A sequence is at most 4096 bytes, as for OSC 7501. ST may be
  `ESC \` or BEL.
- `OSC 7577 ; ST`, or a body with no `cmd` or an empty one, clears the
  registration.
- Other keys are ignored, so the format can grow without breaking a program
  that sends them. A report that breaks any rule above is ignored whole: it
  neither registers nor clears.

The parser is the root module's `pkg/restartcommand`, beside OSC 7501's
`pkg/programstatus`.

### 2. The shim stores it on the terminal, in the box

The shim's emulator handles OSC 7577 and writes each registration through its
own store connection, to a new table `exec_restart_commands` keyed by exec id:
the argv and when it was registered. The newest replaces the last; a clear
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
- The exec's records carry it as `Exec.RestartCommand`, read from the store
  like the metadata. It is not written to the exec's runtime file.

### 3. A registered command wins over `--resume`

When `terminal.Service.Revive` relaunches a terminal, it types the registered
command in place of the harness's relaunch command, exactly as registered,
with no prompt after it. With none registered it types
`discobox-harness-run --resume '<prompt>'`, as today.

- A primary still runs it behind the source's pre-harness gate
  (`discobox-primary-run`): the gate belongs to the source, whatever runs
  after it.
- It applies to every terminal that revives, the shell harness's too. A
  program typed into a shell terminal that registers itself is restarted
  there.
- Each relaunch's `exec.relaunched` event records the startup command it typed
  and whether it was the registered one, and the agent logs the same line.

### 4. It runs only in the terminal that registered it

The command comes from the program in the box, and runs only as that same
terminal's typed-in job, as the same user, in the same box. It gains nothing
the program did not have. Nothing outside the box runs it: the server and the
CLI only show it.

### 5. It is shown with the terminal

`SandboxExec` gains `restartCommand`, present while one is registered.
`discobox terminal ls` shows it in a `RESTART` column, `-` when none is
registered.

### 6. Claude Code registers its session

The claude-code harness registers itself, so `--resume` is its fallback:

- A second `SessionStart` hook,
  `/usr/local/libexec/discobox/claude-code-restart`, reads the session id
  from the hook's input and writes OSC 7577 to `/dev/tty` with
  `discobox-harness-run --resume-session <id>`. It runs on every session start,
  so `/clear` and a resume each register the session now running.
- The launcher's `--resume-session <id>` resumes that session with
  `claude --resume <id>` when its transcript exists. Otherwise it does what
  `--resume` does with no prompt: it continues the directory's newest
  conversation if there is one, and starts fresh if not. A session with no
  message has no transcript, and `claude --resume` would fail on it.
- The registered command is the launcher, not `claude`, so a restart still
  prepares source-scoped memory and the capture state as every launch does.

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
- **Registering through the hook socket.** Only harnesses with hooks could use
  it. OSC 7577 is open to any program in a terminal, and the issue asks for a
  terminal sequence.
- **Claude Code registering `claude --resume <id>`.** It would skip the
  launcher's memory and capture setup, and it fails on a session that has no
  message yet, the failure #1421 fixed for `--continue`.
- **Dropping the registration when the program exits, as OSC 7501's live
  records are dropped.** The registration exists to outlive its program.
- **Keeping the prompt after a registered command.** The program said exactly
  what restarts it, and its session already holds the prompt.

## Deferred

- **A working directory (`cwd=`).** Revisit when a program needs to be
  restarted somewhere other than where its terminal starts.
- **A support probe (`OSC 7577 ; ?`).** A terminal that does not know 7577
  ignores it, so a program needs no answer before it sends one. Revisit if a
  program needs to know whether it will be restarted.
- **The console.** It shows nothing of the registration yet. Revisit when the
  terminal list shows per-terminal detail beside the state.
- **The other built-in harnesses** (Codex, OpenCode, Copilot, omp, pi), each
  once its CLI can resume a session by id.

## Consequences

- A Claude Code terminal that is started again resumes the session it was
  running, not the directory's newest one.
- A registered command that fails (its session was deleted) fails on every
  restart, leaving the person at the login shell, until the program registers
  another or something sends the clearing sequence:
  `printf '\033]7577;\033\\'`.
- The argv is shown in the API and the CLI. A program that puts a secret in
  it shows that secret, as it would in its startup command.
- The Claude Code hook writes to the terminal while Claude Code draws. A write
  that lands inside one of its escape sequences can garble one frame of its
  screen, which its next redraw repairs.
