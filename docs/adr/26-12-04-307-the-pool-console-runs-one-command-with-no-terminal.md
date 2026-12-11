# 26-12-04-307 — The pool console runs one command, with no terminal

- **Status**: Accepted; superseded in part by
  [26-12-11-469](26-12-11-469-the-pool-consoles-interactive-shell-runs-on-a-pty-the-agent-makes-over-the-execs-pipes.md)
  (§1's "no interactive shell and no terminal", §3's refusal of a console
  with no command or with `tty=true`, and the removal of `-t`)
- **Date**: 2026-12-04
- **Decided by**: the owner, on [#2068](https://github.com/discobox-ai/discobox/issues/2068),
  2026-12-04: one-off commands only (the issue's option (a)), then no
  terminal on any pool, the one the CLI implies included
  ([recorded here](https://github.com/discobox-ai/discobox/issues/2068#issuecomment-7539868552)).
  Recorded with its implementation.
- **Issue**: [#2068](https://github.com/discobox-ai/discobox/issues/2068)
- **Supersedes in part**: [0051](0051-the-pool-console-attaches-through-the-driver.md)
  — §2's attach to the console container's TTY, §3's persistent,
  reattachable console container, §4's pumping of frames to that TTY, and the
  consequence that teardown removes that one container. The rest of 0051
  stands: the console is opened through the driver, not the pool agent, the
  control plane terminates its websocket, and its authorization is still
  deferred to an administrative role.
- **Follows**: disco-vm's ADR 26-12-03-648 (discobox-ai/vm#264), which drops
  exec's terminal.

## Context

`discobox admin pool console POOL` opened an interactive root shell on a pool's
host, on a real terminal; `console POOL -- CMD` ran one command, with a
terminal whenever the CLI's stdin was one, or with `-t`. On a Docker pool the
shell was a persistent privileged container attached by its TTY; on a vm pool
with a remote driver (archil, boxd) it was `bash -l` run through disco-vm's
guest exec with a terminal.

disco-vm drops exec's terminal (its ADR 26-12-03-648): `machine.ExecRequest`
has no `TTY`, `Rows` or `Cols`, and `machine.Process` no `Resize`. A vm pool's
console can no longer have a terminal, so the console has to say what it is
without one.

## Decision

1. **The pool console runs one command, over pipes, on every pool.** There is
   no interactive shell and no terminal: stdin is a pipe, stdout and stderr
   stay apart, and the command's exit status is the CLI's.
   `sandbox.ConsoleOptions` is the command alone, and `sandbox.Stream` has no
   `Resize`.
2. **Signals reach the command.** With the CLI's terminal in cooked mode,
   Ctrl-C is a signal the CLI forwards as a Signal frame, and the route
   delivers it (`sandbox.Stream.Signal`). A Docker pool sends it to the
   command; a vm pool, whose exec carries no signal, ends the command on INT,
   TERM, HUP or QUIT and reports the status a shell gives a process killed by
   it (128+n) once the driver says the kill worked; a kill that failed ends
   the session with an error saying the command may still be running.
3. **A console with no command is refused.** The CLI says it needs a command
   before it dials. The server answers an open with no command, or with
   `tty=true` (what a CLI from before this asks for whenever its stdin is a
   terminal), with a 400 before the WebSocket upgrade, so an older CLI is told
   rather than drawing piped output as a terminal's. The CLI's `-t` is
   removed.
4. **On a Docker pool each command gets a container of its own**, with the
   host access 0051 gave the console, removed when the command's stream
   closes. No persistent console container is made. Pool teardown removes
   every console container the host still has, by label: one a command left
   behind (its server died, or the removal failed), and the persistent one an
   earlier release made.

## Consequences

- One behaviour on every pool: what works against a Docker pool works against
  a vm pool, and a script can't come to depend on a terminal one of them can't
  give.
- Full-screen programs (`top`, `vim`, `less`) and job control are gone from
  the console, and a capture or trace can no longer be left running in a shell
  to reattach to. Ctrl-C still stops a command; Ctrl-Z stops a Docker pool's
  command but not a vm pool's. An operator runs a capture as a command that
  ends (`timeout 30 tcpdump …`). A process started in the background from a
  console command does not outlive it on a Docker pool: it dies with the
  command's container.
- An older CLI against this server: `console POOL` with no command is refused
  with "give it a command to run"; `console POOL -- CMD` typed at a terminal
  asks for a terminal and is refused with a message saying to update the CLI;
  a command whose stdin is not a terminal still works.
- This CLI against an older server: a command runs, but Ctrl-C is sent as a
  Signal frame that server drops, so it does not stop the command, and with a
  command that keeps printing the CLI's three-interrupt escape does not fire
  either. Ending the CLI itself (closing the connection) ends the command.

## Alternatives

**Refuse only a vm pool's interactive console, and keep the Docker pool's.**
The recommendation on the issue: a vm pool would answer an interactive
console with `ErrPoolConsoleUnsupported`. Rejected by the owner: the CLI asks
for a terminal whenever its stdin is one and cannot tell a vm pool from a
Docker pool, so `console vmpool -- ps` typed at a terminal would be refused,
and the console would mean different things on different pools.

**A shell over pipes** (`bash -i` with the CLI in cooked mode): a prompt and
line-at-a-time commands. Rejected: no line editing, job control, full-screen
programs or resize, and a prompt that implies a terminal there isn't.

**A pty made in the guest** (`script -qfc 'bash -l' /dev/null`). Rejected:
it depends on util-linux in every base a driver boots, and `script` only
puts a pty between the exec's pipes and the shell: the console still could
not be resized, and stdout and stderr would arrive merged. (disco-vm's ADR 26-12-03-648 does
not rule this out: it drops the terminal from disco-vm's exec because nothing
in disco-vm needs one, and leaves the console to run without a pty "or move
off exec".)

Deferred: **a pty discobox makes itself**, by a subcommand of the agent
already placed on every pool's box, which allocates it and speaks execstream
frames (input, resize, signals in; output and exit out) over the exec's
pipes, so every backend gets one terminal path and no driver is asked for a
terminal. It is the way to bring the interactive console back
([#2270](https://github.com/discobox-ai/discobox/issues/2270)); it was left
out of this change, which had to follow disco-vm before the console could
build against it. Taking it up supersedes this ADR's "no interactive shell",
on one condition: the console must not come to depend on the agent. The
agent is placed by the provisioning a broken pool may never have finished,
so the helper is run through the driver's exec like any command, and a host
without it still answers one-off commands over plain pipes; only the
interactive console is refused there.
