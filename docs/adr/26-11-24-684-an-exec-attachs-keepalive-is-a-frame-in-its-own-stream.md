# 26-11-24-684 — An exec attach's keepalive is a frame in its own stream

- **Status**: Accepted (narrows [0008](0008-attach-stream-packages.md):
  on an attach that agrees the keepalive subprotocol, the sandbox agent's
  websocket bridge decodes frame headers, §3, where 0008 has it a byte pipe
  that never decodes a frame)
- **Date**: 2026-11-24
  Accepted by merging #1700, 2026-12-09. Amended before anything shipped
  against it, with its implementation (#2544): §4's grace, §6's skipped
  probe, §7's close by whoever calls it, and the answers to "Open, for
  implementation".
- **Relates to**: #1695, #1408, #1680, #1268,
  [resume `DESIGN.md`](../../pkg/execstream/resume/DESIGN.md) (its heartbeat
  source, §6).

## Context

An exec attach is a websocket to the sandbox agent's
`/execs/{id}/attach`, carrying the framed stream of `pkg/execstream/frame`.
Two clients in this repository dial it:

- the CLI, for every `discobox exec`, terminal and console attach, through
  `openSandboxExecAttach` (`cli/internal/cli/sandbox_execs.go`);
- the server's SSH server, for an SSH session's shell, exec and sftp
  (`server/internal/sshd/session.go`, through `dialFrameWebSocket` in
  `server/internal/sshd/dial.go`). It runs no keepalive of its own and
  answers the agent's pings with coder/websocket's automatic pong, unguarded.

The control plane and pool agent forward the upgrade as bytes. On the agent,
`shimproxy.AttachWebSocket` (`sandbox-agent/shimproxy/shimproxy.go`) copies
raw bytes between the websocket and the exec shim's socket. It never decodes
a frame. The agent and the CLI keep the websocket alive with the websocket's
own ping and pong, through one shared rule, `pkg/wskeepalive`: each end marks
its reads and data writes on a `Watch`, pings only while idle (a read
waiting, no data write pending), answers a ping only while no data write is
pending (`Watch.AnswerPing` as `OnPingReceived`), and counts a missing pong
only if it stayed idle throughout (#1408, #1268, #1680). Both ends use a 30s
interval and a 10s timeout. The CLI's timing heartbeat
(`websocketAttachFrames.Probe`) is a websocket ping too, and is skipped
(`execstream.ErrProbeSkipped`) while a write is pending.

coder/websocket v1.8.14 writes every control frame (a ping, a pong, the close)
under a fixed five-second context (`writeControl`, `write.go:231`). When a
frame write that has taken the connection's one writer outlives its context,
the library closes the whole connection (`setupWriteTimeout`, `conn.go:171`).
A data write through `websocket.NetConn` has no such bound: it waits as long
as the peer takes to read. An automatic pong is written from inside `Read`
(`handleControl`, `read.go:289`, its pong at `read.go:322`).

Pending is all `wskeepalive` can see. A websocket write returns once the
kernel has queued its bytes, so a client that pauses right after an output
burst can leave the send path full with nothing pending. The next ping or
pong then stalls, and the library closes the attach five seconds later. The
rest of the output and the exit status go with it. The triage on #1695
reproduces this with a test that gates the agent's conn once the output frame
is written. It fails 5 runs of 5. With a pause under five seconds the
keepalive reports "keepalive ping unanswered" instead, because a ping not yet
written looks like one unanswered.

The same blind spot fails the other way: a ping whose write returned at once,
into buffers a paused client left room in, is judged after 10s although the
client will not read it until it resumes.

The root of it: a control frame interleaved with data cannot be abandoned
once its first byte is written. A frame written into a stalled stream must
either wait like data or end the connection. coder/websocket ends it, and
gives no way to choose otherwise or to learn when a ping's frame has left.

The attach is a public API (`api/openapi/sandbox.yaml`, the exec `attach`
operation), and a client fails on a frame type it does not know
(`pkg/execstream/client/session.go`: "unexpected frame type"). Any new frame
has to be asked for.

## Decision

### 1. The keepalive is two frames in the attach's own stream

`pkg/execstream/frame` gains two transport frames, `KeepalivePing` and
`KeepalivePong`. They take the next two free type numbers (15 and 16 as this
is written). A ping's payload is an 8-byte big-endian counter, increasing on
each ping an end sends. A pong echoes a ping's counter, and a pong carrying
`n` answers every ping that end sent up to `n`.

They belong to the physical connection between the client and the sandbox
agent. Neither ever reaches the exec shim (`execstream/host`) or the attach
session (`execstream/client`), and the resumable stream (`execstream/resume`)
neither positions, retains nor replays them. Each end strips the keepalive
frames it receives before anything above it sees them.

They are data frames on the websocket, so they queue behind output and input
exactly as data does. Nothing about them has a fixed deadline. A keepalive
frame written into a full send path waits, as a pipe would, and never ends
the attach.

### 2. An attach asks for it with a websocket subprotocol

A client dials with the subprotocol `discobox-exec-keepalive`. The agent's
`websocket.Accept` offers it. When both agree, the attach follows §§1 and
3–7, and neither end sends a websocket ping or answers one (`OnPingReceived`
returns false). The only control frame left on that connection is the close,
which §7 orders.

Both clients in this repository ask: the CLI, and the server's SSH server.
The SSH server takes on the same transport as the CLI (§5), not a keepalive
of its own.

When the subprotocol is not agreed (a client that does not ask, an agent
that predates this, a hop that drops the header), both ends keep today's
websocket keepalive through `pkg/wskeepalive`. A mismatch falls back on its
own, in both directions, because each end reads the agreed subprotocol from
the handshake rather than assuming it.

### 3. The agent's bridge reads frame headers

On an agreed attach, `AttachWebSocket`'s two copies become frame-aware, and
every frame bound for the client goes through one **frame writer**: a lock
held for the writing of one whole frame the agent has already read, and never
while reading from the shim or the client.

- **Output** (shim to client) reads from the shim with the lock free, then
  takes the lock only to write what it read. A `Stdout` or `Stderr` frame is
  read and sent on as frames of the same type of at most 64 KiB each (their
  payloads are a byte stream, which the shim already splits wherever its
  reads fall). Every other frame type is small (an exit, an ack, an error)
  and is read whole before it is written. So the agent never buffers more
  than a bounded chunk (a payload may be 16 MiB), a shim that is quiet or
  stalled mid-frame holds no lock, and a keepalive frame never waits behind
  more than one chunk.
- **Keepalive** frames the agent sends take the same lock, so they go out
  between output frames, at once on an idle attach and behind the current
  frame on a busy one.
- **Input** (client to shim) reads each frame's header. A `KeepalivePing` is
  consumed and answered by queueing a `KeepalivePong` for the frame writer. A
  `KeepalivePong` is consumed by the keepalive. Every other frame is
  forwarded to the shim unchanged. Answering never blocks the input copy: the
  pong is queued, and a pong not yet written is replaced by one for the
  newer ping, which answers both (§1).

A shim running from an earlier agent release, still alive after the agent
upgraded in place, never sees a keepalive frame.

### 4. A peer is alive while anything arrives from it

Both ends follow one rule, written once:

- **Sending.** An end writes a `KeepalivePing` at least every 30s, through its
  frame writer, from a goroutine of its own that never waits on its reader.
  It queues no new ping while an earlier one is still unwritten. 30s is part
  of the subprotocol: changing it is a new subprotocol name.
- **Judging.** An end takes its peer for gone only when a read has been
  waiting on the connection continuously for 40s (the peer's 30s, plus 10s of
  slack) with nothing at all arriving. Any byte arriving resets it, not only
  a whole frame: a frame on a slow link can take longer than 40s to arrive
  (the client's own input frames are not re-chunked).
- **Why that is enough.** A live peer writes something at least every 30s
  unless its writer is blocked. Its writer blocks only on the path toward
  this end, which fills only while this end is not reading, and then no read
  is waiting and nothing is judged. So a read that has waited 40s with
  nothing arriving means the peer stopped writing. Neither end's consumer
  pausing (`| less` on the client's stdout, a shim not reading its input)
  can make that true, and no pong is needed to judge it.
- **Pongs** are for round-trip timing only (§6). A missing pong judges
  nothing.
- **A read after a stop of the reads waits out a grace** (amended with the
  implementation, which [26-12-11-473](26-12-11-473-a-keepalive-waits-out-the-quiet-a-stall-of-reads-leaves.md)
  says this rule needs too): the 40s are counted from the end of a grace,
  the time the reads were stopped, summed, capped at 2 minutes, as 473 §1
  has it. Its reset differs: a pong clears only the stops counted before the
  ping it answers was written, not the whole sum. In 473 a peer answers only
  with no write pending, so an answer says nothing of it is backed up. Here
  a pong queues behind the peer's data, so it says only that what the peer
  had sent before it has arrived, and TCP's backoff for a segment dropped
  after the ping was written may still be running.
- A connection that closes, or a write that fails, ends the attach as today.

A peer that dies while this end's write is blocked toward it is found when
the transport fails that write, as a dead peer behind blocked output is found
today.

### 5. The client end uses the same transport

On an agreed attach the CLI's `websocketAttachFrames`, and the SSH server's
frame connection, write through a frame writer as §3 has it, run §4, and
answer the agent's pings as §3 does: queued, never from inside the read
path. Their pings and pongs queue behind their own blocked input writes
instead of failing five seconds into them, and no `wskeepalive` guard is
needed on that attach.

### 6. The timing heartbeat uses the same frames

On an agreed attach, `Probe` sends a `KeepalivePing` and waits for a pong
that answers it. It is never skipped for a pending write. A probe whose
ping could not even be written before its deadline (input backed up behind a
command not reading it) returns `execstream.ErrProbeSkipped`, as the
fallback's skip does: nothing left the end, so nothing was measured, and a
timeout there would tell a UI the connection was lost (amended with the
implementation). Its round trip then
includes any wait behind output or input already queued on the connection.
The resume `DESIGN.md` heartbeat source and its interpretation table must say
so. On a fallback attach it stays a websocket ping, skipped as today.

### 7. On an agreed attach the client closes it

On an agreed attach the agent does not start the websocket's closing
handshake while the client is alive. Its close frame is a control write under
the five-second bound, and the library's `Close` then waits five more seconds
for the peer's. Started while a paused client leaves output queued, it would
tear the connection down under the queued tail and the exit frame.

- Once the agent has written the shim's exit frame, it writes nothing more
  but keepalive frames, and waits for the client to close. Its end's own
  close does that wait, whoever calls it: a rex run's host stream closes the
  connection it served once it has written the exit (amended with the
  implementation). It keeps reading
  the client meanwhile, discarding what it reads but keepalive frames, so
  the client's close frame is read and §4 can still judge the client.
- A shim stream that ends without an exit frame (the shim detached a
  terminal viewer that fell too far behind, so that it reconnects and is
  repainted, or the shim died) is not an exit. The agent closes the attach
  at once, as today, so that the client's read fails and it reconnects.
- A client that agreed the subprotocol closes the websocket once it has read
  the exit frame, or when it detaches. The agent's answering close then goes
  to a client that is reading.
- Otherwise the agent ends an agreed attach itself only when §4 finds the
  client gone, or when it is shutting down.

### Settled with the implementation

- The frame writer and §4's rule are `pkg/execstream/keepalive`, used by the
  agent, the CLI and the SSH server, as `pkg/wskeepalive` is for the
  fallback.
- A ping carries only its counter; the prober keeps its own clock.

## Alternatives rejected

- **A websocket library, or a coder/websocket fork or upstream change, whose
  control writes take the caller's deadline and do not close.** A control
  frame that waits without a deadline is ordered behind data exactly as §1's
  frames are, so it buys the same queueing. The cost is owning a fork of the
  websocket library across the root, `cli`, `server` and `sandbox-agent`
  modules (and every other websocket in the repository that shares it), or
  waiting on an upstream change to a deliberate behaviour. It still would not
  tell the keepalive when a ping's frame left (`Conn.Ping` returns only on
  the pong), and an automatic pong blocked inside `Read` would stall the
  input copy behind output. Rejected: more to own, and the ping and pong
  stay coupled to the reader.
- **Checking the socket's queued bytes against its send buffer before each
  ping or pong (`SIOCOUTQ`/`SO_SNDBUF`).** It is Linux only, while the agent
  also runs in macOS sandboxes. It has to reach the raw socket through a
  hijacked connection that may be TLS. The check and the write race the
  output copy, and a free kernel buffer says nothing about intermediate
  hops. It does not help the client ends. Rejected.
- **Judging a ping by its pong, timed from when its write returned** (this
  ADR's first draft). A ping whose write returned into buffers a paused
  client left room in is not read until the client resumes, so a `| less`
  that pauses for 10s would be taken for a dead client. Rejected for §4,
  which needs no pong.
- **No keepalive on the attach; TCP keepalive or `TCP_USER_TIMEOUT`
  instead.** These cover one TCP hop, and the attach crosses the control
  plane's and pool agent's proxies, each its own connection. An idle attach
  would no longer keep NATs and proxy idle timeouts open, nor find a dead
  client end to end. Rejected.
- **In-band frames for every client, without negotiation.** An older CLI, or
  any other client of the public attach API, ends the attach on the first
  frame type it does not know. The resume handshake does accept such a break
  (its `DESIGN.md`, Wire Compatibility), but that break costs only a
  CLI/sandbox version skew; this one would cost every client that is not
  ours. Rejected in favour of §2.
- **Carrying the keepalive in the shim (the host answers pings).** The shim
  is the far end of the process, not of the connection. The frames would
  have to cross the agent's unix-socket hop and the host's fan-out, a
  lingering shim from an older agent would not answer, and a shim not reading
  its socket would look like a dead client. The websocket ends at the agent,
  so the keepalive does too. Rejected.

## Consequences

- The agent's websocket bridge decodes frame headers on agreed attaches.
  Fallback websocket attaches stay byte pipes. (`AttachHTTPUpgrade`, the
  other bridge in `shimproxy`, has no production caller.)
- Two keepalives exist side by side: §§1–7 on agreed attaches, and
  `pkg/wskeepalive` for every other client. The #1695 window remains on
  fallback attaches only.
- The SSH server gains a keepalive on its exec attaches, where today it has
  none and its automatic pong is unguarded.
- A keepalive round trip can now take as long as the queue ahead of it. A
  reader of the heartbeat must not read a long one as a slow network.
- The public attach API changes: `api/openapi/sandbox.yaml`'s exec `attach`
  operation documents the subprotocol, the two frames, §4's sending duty and
  §7's close, for a client that asks.
- `sandbox-agent/DESIGN.md`, `cli/DESIGN.md` (Attach Stream Pattern), the
  server's `sshd` design notes, the resume `DESIGN.md`, `pkg/wskeepalive`'s
  package doc and the root `REVIEW.md` websocket keepalive note change with
  the implementation.

## Deferred

Removing the websocket-ping fallback (`pkg/wskeepalive` on the exec attach).
Revisit when no supported CLI release lacks the subprotocol, the SSH server
asks for it, and the public attach API's documentation has named the
in-band keepalive as the supported one for a release. Until then a client
that does not ask keeps today's behaviour.
