# 26-12-21-349 — A pool console command's stdin is acknowledged in bytes, and its signals never wait on it

- **Status**: Proposed
- **Date**: 2026-12-21
- **Issue**: [#2388](https://github.com/discobox-ai/discobox/issues/2388)
- **Relates to**: [26-12-04-307](26-12-04-307-the-pool-console-runs-one-command-with-no-terminal.md)
  §2, whose Signal frame this keeps deliverable whatever stdin is piped;
  [26-12-11-469](26-12-11-469-the-pool-consoles-interactive-shell-runs-on-a-pty-the-agent-makes-over-the-execs-pipes.md)
  §2, whose terminal relay this leaves as it is.

## Context

A one-off pool console command (`discobox admin pool console POOL -- CMD`)
runs over pipes with no terminal, so a Ctrl-C at the CLI reaches it only as a
Signal frame (ADR 26-12-04-307 §2). A piped stdin can stop that frame on both
ends of the WebSocket.

On the server, `pumpPoolConsole` (`server/internal/server/pool_console.go`)
writes stdin on its own goroutine, fed by a channel of `consoleInputQueue`
(8) frames. Once 8 frames wait behind a write the command is not taking, the
frame reader parks on the channel send. Only the command's output ending or
the request's context ending releases it. While it is parked it reads no
Signal frame and does not see the client leave. After the WebSocket upgrade
the request's context is not cancelled when the peer disconnects, so a client
that leaves releases nothing either.

On the CLI, `copySandboxExecInput` (`cli/internal/cli/sandbox_execs.go`)
writes Input frames of up to 32 KiB through `directAttachFrames.WriteFrame`,
which holds its lock across `frame.Write`. Once the server stops reading, the
socket fills, that write blocks, and the session's Signal frame waits for the
lock. The CLI's three-interrupt escape (#2324) lets the CLI exit, but the
command keeps running as root on the pool's host.

`yes | discobox admin pool console POOL -- sh -c 'exec <&-; sleep 600'`
reaches this state. The triage comment on #2388 has a failing server test.

Today the server's wait on the full queue is deliberate. `server/REVIEW.md`
says why: dropping input there would cut a large piped stdin short. TCP
backpressure is what lets `tar c . | console POOL -- tar x -C /srv` work
when the network is faster than the command, and the same backpressure is
what stops the reads.

Two other pumps in the repository already read their client apart from
their stdin writes:

- The console's terminal relay (`relayPoolConsoleTerminal`, ADR 26-12-11-469
  §2) queues input in `pkg/execstream/inputqueue`, bounded at 8 MiB, and
  closes the console past the bound. Its helper always reads its stdin, so
  that bound fills only on a stalled transport.
- The pool agent's snapshot build exec (`pumpSnapshotBuildExec`,
  `pool-agent/server/snapshot_builds.go`) does the same for one-off commands,
  and ends the session past 8 MiB.

A one-off command is different from the helper: it may read slower than the
network, or not at all, and both are legitimate. A byte bound with no flow
control turns "the command is slow" into "the console ended".

`pkg/execstream/resume` has acknowledged, byte-capped client actions, used by
the sandbox exec attach. It positions Signal as an action behind Input
(`resume.Conn.writeAction`), its client blocks Signal once
`MaxPendingBytes` (256 KiB) is pending, and its host applies each action on
the attach's read loop (`host.Stream`, `resume.Receiver.Apply`). So it has
the same defect on the sandbox exec attach, filed as #2652.

## Decision

This covers the one-off command path of
`/api/projects/{projectId}/pools/{poolId}/console`, the server's
`pumpPoolConsole`, and the CLI connection that serves it.

1. **The server reads its client continuously.** Input and CloseInput
   frames go into an `inputqueue.Queue` bounded in bytes, which the stdin
   writer drains in order. The reader never waits on that queue or on a
   write. It applies a Signal frame when it reads it, and closes the console
   when the client's connection ends. `consoleInputQueue` and the
   `ctx.Done()` case that released a parked reader are removed. A Signal can
   now overtake stdin still queued, as Ctrl-C at a local terminal overtakes
   what sits in a pipe. CloseInput stays behind the Input before it.

2. **The server acknowledges stdin in bytes.** A new frame type in
   `pkg/execstream/frame`, the input acknowledgement, carries the cumulative
   count of Input payload bytes the server has taken off its queue. Those are
   bytes written to the command's stdin, or dropped after a failed write,
   when the command's stdin is gone. Dropped bytes count, so a CLI never
   waits for credit a closed stdin can't give. The server sends one after its
   writes, may coalesce them, and writes them through the same serialized
   frame writer as output.

3. **The server announces the window in the WebSocket handshake.** The
   upgrade response carries a header with the window in bytes, which is also
   the queue's bound. It starts at 8 MiB, the terminal relay's
   `consoleTerminalInputLimit`. The value is the server's to change, since
   every client reads it from the handshake.

4. **The CLI caps its bytes in flight.** When the handshake carried the
   window, the CLI's connection lets an Input frame out only while the bytes
   it has sent and not seen acknowledged, plus that frame's, fit the window.
   Otherwise it waits for an acknowledgement, or splits the frame. It waits
   outside the lock that serializes frame writes, so a Signal frame never
   waits on credit, and waits on a frame write only as long as the server
   takes to read it. The connection reads the acknowledgements itself and
   does not pass them to the session.

5. **A client past the window ends the console.** The server closes the
   console with an Error frame saying the client sent more stdin than the
   console holds, and to update the CLI. A CLI that honours the window never
   gets it. An older CLI gets it only when it outruns its command by the
   whole window.

The terminal relay, the snapshot build exec and the sandbox exec attach are
unchanged.

Left to the implementation: the frame's and the header's names, how often
acknowledgements are sent, whether the CLI waits or splits a frame that does
not fit, and whether the credit wait lives in `directAttachFrames` or in a
`pkg/execstream` connection that other routes could reuse.

## Alternatives rejected

**Reuse `pkg/execstream/resume`, with Signal sent unpositioned.** The
issue's option (a). Resume's frames exist to survive a reconnect: a session
token, a host instance, positions retained for retransmission. The console
never reconnects; nothing outlives its session (ADR 26-12-11-469
Consequences). Its host would also need to stop applying actions on the read
loop, which is #2652's change to the sandbox exec attach and to the shim and
rex hosts. Making Signal unpositioned in resume also changes what a sandbox
exec attach retransmits after a reconnect. The console would carry the
handshake and pay for that change without using either.

**A byte bound with no acknowledgements**, as the terminal relay and the
snapshot build exec have. A one-off command's stdin is often a large pipe
into a command slower than the network, such as `tar x`, `psql` or `dd`.
Ending the console once the server holds 8 MiB fails those, which today work
through TCP backpressure.

**Drop stdin past the bound.** A root command that loses the middle of its
input runs a different script. `server/REVIEW.md` already rules it out.

**Keep the frame-count queue and add a timeout to the parked reader.** Any
timeout either ends a slow but healthy consumer, or leaves Ctrl-C dead for
as long as it lasts.

**Carry signals on a second connection.** The route runs its command per
WebSocket, so a second one would need pairing, authorization and a lifetime
of its own. The window removes the wait on one connection.

**Have the CLI ask for flow control, and keep today's pump for a CLI that
does not.** The server would run two pumps, and an older CLI would keep a
Ctrl-C that a quiet command ignores. With decision 5 an older CLI gets the
fix too, and fails only past the window, with an error saying what to do.

**Refuse an older CLI's one-off console with a 400**, as ADR 26-12-04-307
§3 did for `tty=true`. That fails every piped command from an older CLI to
avoid a failure that needs 8 MiB of stdin left unread.

## Consequences

- Ctrl-C at the CLI reaches a one-off command, and a CLI that leaves ends it,
  whatever stdin is piped and whether or not the command reads it.
- The exception in `server/DESIGN.md` (Pool host console) and
  `server/REVIEW.md` goes: the reader no longer waits once the stdin queue is
  full. Those files, `cli/DESIGN.md` (Attach stream pattern) and the frame
  list in `pkg/execstream/frame` describe the acknowledgement once it lands.
- The server holds up to the window of unwritten stdin per console, 8 MiB to
  start, as the terminal relay does.
- A consumer that pauses the CLI's output (`console POOL -- CMD | less`)
  stops the CLI reading frames, acknowledgements included, so stdin stalls
  until it resumes. Signals still go.
- This CLI against an older server sees no window in the handshake and sends
  uncapped, as today, with today's defect.
- An older CLI against this server gets a Ctrl-C that works, since the
  server always reads. Piping more than 8 MiB faster than its command reads
  ends the console with an error naming the update.
- The snapshot build exec, which the CLI reaches through the same
  `attachPoolExec`, announces no window. The CLI sends uncapped there, and
  that pump keeps ending a session past 8 MiB.

## Deferred

- **The snapshot build exec's window.** Its pump already reads apart from
  its writes, so Ctrl-C works there. Taking up the window there would mean
  the pool agent sends the acknowledgement and announces the window, which
  the server's byte relay forwards. Revisit when a build exec is reported
  ended by piped stdin.
- **The sandbox exec attach**, #2652. Whether it adopts this window or
  changes `resume` is that issue's decision.
