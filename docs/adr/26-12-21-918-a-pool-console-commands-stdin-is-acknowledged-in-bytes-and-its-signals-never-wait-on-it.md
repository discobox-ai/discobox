# 26-12-21-918 — A pool console command's stdin is acknowledged in bytes, and its signals never wait on it

- **Status**: Accepted
- **Date**: 2026-12-21
- Accepted by merging #2653, 2026-12-23
- **Issue**: [#2388](https://github.com/discobox-ai/discobox/issues/2388)
- **Relates to**: [26-12-04-307](26-12-04-307-the-pool-console-runs-one-command-with-no-terminal.md)
  §2, whose Signal frame this keeps deliverable whatever stdin is piped;
  [26-12-11-469](26-12-11-469-the-pool-consoles-interactive-shell-runs-on-a-pty-the-agent-makes-over-the-execs-pipes.md)
  §2, whose terminal relay this leaves as it is;
  [26-11-24-684](26-11-24-684-an-exec-attachs-keepalive-is-a-frame-in-its-own-stream.md)
  §2, whose way of asking for new frames this follows.

## Context

A one-off pool console command (`discobox admin pool console POOL -- CMD`)
runs over pipes with no terminal, so a Ctrl-C at the CLI reaches it only as a
Signal frame (ADR 26-12-04-307 §2). A piped stdin can stop that frame at
three places.

On the server, `pumpPoolConsole` (`server/internal/server/pool_console.go`)
writes stdin on its own goroutine, fed by a channel of `consoleInputQueue`
(8) frames. Once 8 frames wait behind a write the command is not taking, the
frame reader parks on the channel send. Only the command's output ending or
the request's context ending releases it. While it is parked it reads no
Signal frame and does not see the client leave. After the WebSocket upgrade
the request's context is not cancelled when the peer disconnects, so a client
that leaves releases nothing either.

On the CLI, two locks are held across a blocked Input write:

- `copySandboxExecInput` (`cli/internal/cli/sandbox_execs.go`) writes Input
  frames of up to 32 KiB through `Session.WriteFrame`
  (`pkg/execstream/client/session.go`). `Session.writeFrame` holds
  `Session.writeMu` across `Conn.WriteFrame`, and forwarded signals go
  through the same `writeFrame`. That lock also orders the interrupt
  accounting: `recordInterruptWritten` runs under it, so an interrupt's
  recorded position is its own.
- Below it, `directAttachFrames.WriteFrame` holds its own lock across
  `frame.Write`.

Once the server stops reading, the socket fills, the Input write blocks, and
the session's Signal frame waits for `writeMu`. The CLI's three-interrupt
escape (#2324) lets the CLI exit, but the command keeps running as root on
the pool's host. The session code is shared: the sandbox exec attach and the
console's terminal use the same `Session`.

`yes | discobox admin pool console POOL -- sh -c 'exec <&-; sleep 600'`
reaches this state. The triage comment on #2388 has a failing server test.

Today the server's wait on the full queue is deliberate. `server/REVIEW.md`
says why: dropping input there would cut a large piped stdin short. TCP
backpressure is what lets `tar c . | console POOL -- tar x -C /srv` work
when the network is faster than the command, and the same backpressure is
what stops the reads.

A released CLI cannot read a frame type it does not know. `Session.Run`
returns "unexpected frame type" for one (`session.go`, the default case of
its frame switch), the CLI closes the connection, and the server kills the
command. ADR 26-11-24-684 §2 met the same limit for the keepalive frames: a
client asks for them with a WebSocket subprotocol, and an end sends them only
once both agreed it.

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
`/api/projects/{projectId}/pools/{poolId}/console`: the server's
`pumpPoolConsole`, the CLI connection that serves it, and the shared
`pkg/execstream/client.Session` that writes its frames.

1. **The CLI asks for acknowledged stdin with a WebSocket subprotocol.** The
   CLI offers it when it dials a one-off console command. The server's
   `websocket.Accept` offers it on the one-off path only. The terminal path
   never agrees it, since the helper's frames are relayed unread there. Each
   end reads the agreed subprotocol from the handshake. The window is part of
   the subprotocol: 8 MiB, the terminal relay's `consoleTerminalInputLimit`.
   Changing it is a new subprotocol name, as with ADR 26-11-24-684's 30s
   ping.

2. **The server reads its client into a byte-bounded queue.** Input and
   CloseInput frames go into an `inputqueue.Queue` bounded at the window,
   which the stdin writer drains in order. Signal frames are applied when
   read, and the client's connection ending closes the console.
   `consoleInputQueue` is removed. A Signal can now overtake stdin still
   queued, as Ctrl-C at a local terminal overtakes what sits in a pipe.
   CloseInput stays behind the Input before it.

3. **On an agreed connection the server acknowledges stdin in bytes, and the
   reader never waits.** A new frame type in `pkg/execstream/frame`, the
   input acknowledgement, carries the cumulative count of Input payload bytes
   the server has taken off its queue. Those are bytes written to the
   command's stdin, or dropped after a failed write, when the command's stdin
   is gone. Dropped bytes count, so a CLI never waits for credit a closed
   stdin can't give. The server sends one after its writes, may coalesce
   them, and writes them through the same serialized frame writer as output.
   A client that sends past the window has broken the subprotocol: the server
   closes the console with an Error frame saying so.

4. **On a connection that did not agree it, the server sends no
   acknowledgement, and the reader waits for room at the bound.** This is
   today's behaviour with a bound in bytes instead of 8 frames. The wait
   still ends on the command's output ending and on the request's context
   ending, which closes the console. An older CLI keeps its large pipes
   working, and keeps today's Ctrl-C defect once 8 MiB of its stdin is
   unread.

5. **The CLI caps its bytes in flight, and waits for credit before it takes
   `Session.writeMu`.** On an agreed connection, the session lets an Input
   frame through only while the bytes sent and not yet acknowledged, plus
   that frame's, fit the window. It waits for that credit before taking
   `writeMu`, so a Signal frame never queues behind an Input frame that is
   waiting for credit. Under `writeMu` the write itself then waits only as
   long as the server takes to read it, since the server always reads. The
   interrupt accounting keeps its order: an interrupt is still noted before
   any wait, and its written position is still recorded under `writeMu`.
   The CLI connection reads acknowledgements itself and does not pass them
   to the session's output. A session on a connection with no window, which
   includes the sandbox exec attach and the console's terminal, writes as it
   does today.

The terminal relay, the snapshot build exec and the sandbox exec attach keep
their protocol.

Left to the implementation:

- The subprotocol's and the frame's names.
- How often acknowledgements are sent.
- How the window and the credit reach the session, given that only some
  connections have them.
- An Input frame larger than the remaining window is split, so a frame never
  waits for credit it can't get.
- Closing the connection, or a read error on it, ends a credit wait.
- Past the window, the Error frame goes out before any Exit frame and does
  not wait behind output the client has not read.
- When the client leaves, the console is closed before the input queue, so
  the command does not read cut-off input as a normal end of stdin.
- Input frames with no payload count nothing toward the bound.
- The reader calls `Stream.Signal` itself, which on a Docker pool is several
  daemon requests (`server/providers/dockerworker/console.go`). It does so
  today, and a client leaving goes unseen until it returns. Whether to move
  that call off the reader is open.

## Alternatives rejected

**Reuse `pkg/execstream/resume`, with Signal sent unpositioned.** The
issue's option (a). Resume's frames exist to survive a reconnect: a session
token, a host instance, positions retained for retransmission. A one-off
console command never reconnects. It ends with its session (ADR 26-12-04-307
§4). Its host would also need to stop applying actions on the read loop,
which is #2652's change to the sandbox exec attach and to the shim and rex
hosts. Making Signal unpositioned in resume also changes what a sandbox exec
attach retransmits after a reconnect. The console would carry the handshake
and pay for that change without using either.

**Send acknowledgements to every client, with the window in a response
header.** An older CLI fails on the first acknowledgement, which ends every
piped console command it runs while the command is still running.

**End an older CLI's console past the bound**, as the terminal relay and the
snapshot build exec do. A root command such as `tar x` would be killed
partway through its input. Decision 4 keeps it working, with today's defect.

**A byte bound with no acknowledgements for every client.** A one-off
command's stdin is often a large pipe into a command slower than the
network, such as `tar x`, `psql` or `dd`. Ending the console once the server
holds 8 MiB fails those, which today work through TCP backpressure.

**Drop stdin past the bound.** A root command that loses the middle of its
input runs a different script. `server/REVIEW.md` already rules it out.

**Keep the frame-count queue and add a timeout to the parked reader.** Any
timeout either ends a slow but healthy consumer, or leaves Ctrl-C dead for
as long as it lasts.

**Carry signals on a second connection.** The route runs its command per
WebSocket, so a second one would need pairing, authorization and a lifetime
of its own. The window removes the wait on one connection.

**Wait for credit inside the CLI connection, below the session.** Every
frame the session writes passes `Session.writeMu` first, so an Input frame
waiting there holds that lock and the Signal frame never reaches the
connection.

**Refuse an older CLI's one-off console with a 400**, as ADR 26-12-04-307
§3 did for `tty=true`. That fails every piped command from an older CLI to
avoid a failure that needs 8 MiB of stdin left unread.

## Consequences

- With this CLI and this server, Ctrl-C reaches a one-off command, and a CLI
  that leaves ends it, whatever stdin is piped and whether or not the
  command reads it.
- An older CLI against this server works as before. Its Ctrl-C now reaches
  the command until 8 MiB of its stdin is unread, where today 8 frames, up
  to 256 KiB, are enough to stop it.
- This CLI against an older server gets no subprotocol, sends uncapped, and
  keeps today's defect.
- The server holds up to 8 MiB of unwritten stdin per console, as the
  terminal relay does.
- A consumer that pauses the CLI's output (`console POOL -- CMD | less`)
  stops the CLI reading frames, acknowledgements included, so stdin stalls
  until it resumes. Signals still go.
- `pkg/execstream/client.Session` changes for every attach that uses it.
  Only a connection with a window waits for credit; the others write as
  before.
- The full-queue exception in `server/DESIGN.md` (Pool host console) and
  `server/REVIEW.md` narrows to a client that did not agree the subprotocol.
  Those files, `cli/DESIGN.md` (Attach stream pattern), the frame list in
  `pkg/execstream/frame` and `pkg/execstream/client` describe the
  acknowledgement once it lands.
- The snapshot build exec, which the CLI reaches through the same
  `attachPoolExec`, does not agree the subprotocol. The CLI sends uncapped
  there, and that pump keeps ending a session past 8 MiB.

## Deferred

- **The snapshot build exec's window.** Its pump already reads apart from
  its writes, so Ctrl-C works there. The server accepts the client's
  WebSocket before it dials the pool agent
  (`server/internal/server/pool_snapshot_builds.go`), so the agent cannot
  agree a subprotocol through it. Taking up the window there would need the
  server to dial the agent first and agree with the client only what the
  agent agreed, or to terminate the window itself. Revisit when a build
  exec is reported ended by piped stdin.
- **The sandbox exec attach**, #2652. Whether it adopts this window or
  changes `resume` is that issue's decision.
