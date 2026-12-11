# 26-12-11-469 — The pool console's interactive shell runs on a pty the agent makes, over the exec's pipes

- **Status**: Proposed (would supersede in part
  [26-12-04-307](26-12-04-307-the-pool-console-runs-one-command-with-no-terminal.md):
  §1's "no interactive shell and no terminal", §3's refusal of a console with
  no command or with `tty=true`, and its removal of the CLI's `-t`. The rest
  of 26-12-04-307 stands: a one-off command still runs over pipes, with
  stdout and stderr apart and its signals as §2 says, and §4's container per
  command on a Docker pool still holds)
- **Date**: 2026-12-11
- **Issue**: [#2270](https://github.com/discobox-ai/discobox/issues/2270)

## Context

ADR 26-12-04-307 took the interactive shell out of `discobox admin pool
console`, on every pool, because disco-vm dropped exec's terminal (its ADR
26-12-03-648): a vm pool's driver can no longer allocate a pty, so `bash -l`
on a terminal, `vim`, `top` and `less` cannot run there. It deferred "a pty
discobox makes itself" and set one condition for taking it up: the console
must not come to depend on the agent, so a host where provisioning never
placed it still answers one-off commands.

What the console can build on:

- The sandbox agent is on every pool's box, at `agentlayer.AgentPath`
  (`pkg/agentlayer`, ADR 26-10-24-953 §2): a vm pool's machine and a Docker
  pool's container are both made a box. A Docker pool's console container is
  not: it is a fresh container from the pool image, which carries no agent.
- `sandbox-agent/procio` already runs a process on a pty (`creack/pty`),
  resizes it and sends a signal to the terminal's foreground group.
- `pkg/execstream/frame` already carries Input, Resize, Signal and
  CloseInput one way and Stdout and Exit the other, and is what the console's
  websocket speaks.
- An agent built before this change, run with a subcommand it does not know,
  does not fail: its flag set takes the bare word as an argument and the
  process starts as the box's agent. Only a flag it does not know makes it
  exit (status 2).

## Decision

1. **The agent makes the pty.** `discobox-sandbox-agent --console-pty
   [--rows R --cols C] [-- CMD...]` runs `CMD`, or a login shell (`bash -l`,
   `sh -l` where there is no bash), on a pty it allocates with `procio`, as
   the user it was run as. It reads frames on stdin (Input, Resize, Signal;
   CloseInput is ignored, as a terminal's input is never closed) and writes
   frames on stdout (Stdout, then one Exit with the program's status). It is
   spelled as a flag so an older agent refuses it with status 2 rather than
   starting.
2. **The control plane runs it through the driver like any console command,
   and relays frames without reading them.** A console with no command, or
   with `tty=true` (one command on a terminal), is interactive: the server
   opens the helper through the backend and copies bytes between the
   websocket and the helper's stdin and stdout. Rows and cols come from the
   query, so the first prompt is drawn at the client's size. One-off commands
   are unchanged: pipes, stdout and stderr apart, signals by Signal frame.

   Typed input is never dropped, and never holds up reading. Each end reads
   its peer apart from its writes onward. The server reads the client apart
   from its writes to the helper's stdin, and the helper reads its frames
   apart from its writes to the pty. So a Resize, a Signal or the client
   leaving is seen while a write is held. Input not yet written waits in a
   queue bounded in bytes, 8 MiB at each end (the server's
   `consoleTerminalInputLimit`, the helper's `inputLimit`). Past the bound
   the console ends rather than drop any: a paste that loses its middle runs
   a different script in a root shell. The helper, which owns the frames,
   ends with an Error frame saying why, then a failed Exit. The server
   cannot add a frame of its own inside the helper's stream, so it closes
   the console, and the client reads a stream that ended with no exit status.
   The server likewise closes a console whose started helper refuses a write:
   the helper never closes its stdin, so a refused write means it is gone.
3. **Every backend runs the same helper.** A vm pool with a remote driver
   execs it in the pool's machine at `agentlayer.AgentPath`, behind a guard
   that exits 127 when no agent is there. A Docker pool's console container
   gets the agent copied from the pool's own container (its `AgentPath`,
   through the Docker archive API, which works on a stopped container too)
   before it starts, and runs the helper as its command; the container still
   lives as long as the stream (26-12-04-307 §4). A vm pool on a local driver
   still has no console.
4. **A host without a usable agent refuses only the interactive console.**
   Docker: no pool container, or none with the agent placed, fails the open
   with a message that says so and that one-off commands still work. vm: a
   helper that wrote nothing before it ended is read by its status: 127 is no
   agent placed, 2 is an agent too old for the interactive console, anything
   else is reported with the first line of its stderr. Each is an Error frame,
   naming one-off commands as what still works.
5. **The CLI opens the shell when no command is given.** `console [POOL]`
   puts the terminal in raw mode, tracks resize, and detaches on the detach
   chord or a hangup, which ends the shell: nothing is kept to reattach to.
   `-t` runs one command the same way. Without a terminal on stdin, `console
   [POOL]` with no command is refused before dialing.

## Consequences

- `console POOL` is an interactive root shell again on every pool that has an
  agent, with line editing, job control, full-screen programs and resize, and
  the same on a Docker pool and a vm pool.
- The shell ends when the session does. A capture meant to outlive it is
  still run as a one-off command that ends, or under `nohup`/`setsid` on a vm
  pool; on a Docker pool what it starts dies with the container.
- The interactive console depends on the agent, one-off commands do not. A
  host whose provisioning never placed the agent answers `console POOL --
  CMD`, and says so when asked for a shell.
- A CLI from before 26-12-04-307 speaks this shape (no command, or
  `tty=true` with rows and cols) and gets a terminal again. A CLI from
  26-12-04-307's time never asks for one. This CLI against a 26-12-04-307
  server is told that server has no interactive shell, by its 400.
- Docker copies the agent (about 50 MB) out of the pool container and into
  the console container on every interactive open, streamed through the
  server's connection to the daemon: about 100 MB across it per console.
  That connection is usually local (the host's socket, or a tunnel into a
  local VM's daemon), but a Docker provider may name a remote host, where
  each interactive open moves that over the network. An interactive open is
  an administrator's, not a box's, so it is paid rarely. Caching the copy in
  the daemon per agent digest is deferred until an interactive open on such
  a pool is reported slow.

## Alternatives

**Keep the Docker daemon's TTY on a Docker pool** (`Tty: true` and
`ContainerResize`). It needs no agent, but it is a second terminal path, with
its own resize and signal behaviour, beside the vm pool's. Rejected: one path
on every backend is what the issue asked for, and what lets a console behave
the same on each.

**Place the release's own agent in a Docker console container**, as
`poolruntime.ProvisionBox` places it in the pool's box from the pool's maker,
so the Docker terminal would not need the pool's container at all. Rejected:
the agent comes from the pool's bundles, which only the pool's reconcile
resolves (`PoolMaker.Box`), and the console is opened apart from that
machinery on purpose (ADR 0051), when the pool is not converging. A
terminal from the pool's container needs only that the box was placed once,
the same condition a vm pool's terminal has; a host never placed still runs
one-off commands, which is 26-12-04-307's condition for taking this up.

**rex-server makes the pty** (ADR 26-12-08-817). It runs a box's terminals,
but it is a feature a box opts into and is not on a pool's box. Rejected.

**Name it a subcommand (`console-pty`) and probe the agent's version first.**
The agent has no version to ask, and an older agent given the bare word starts
as the box's agent instead of failing. A flag an older agent rejects is the
probe and the call in one.

**A persistent shell to reattach to**, as before 26-12-04-307. Rejected: it
needs a process kept on the host between sessions, which 26-12-04-307 §4
removed on Docker for good reason, and which a vm pool's exec cannot hold.
