# 26-12-11-473 — A keepalive waits out the quiet a stall of reads leaves

- **Status**: Accepted with #2392
- **Date**: 2026-12-11
- **Issue**: [#2375](https://github.com/discobox-ai/discobox/issues/2375)
- **Relates to**: #1408, #1680, #1695,
  [26-11-24-684](26-11-24-684-an-exec-attachs-keepalive-is-a-frame-in-its-own-stream.md)
  (Proposed: an in-band keepalive, which would keep this rule).

## Context

Both ends of an exec attach, the CLI and the sandbox agent's `shimproxy`,
keep its websocket alive through `pkg/wskeepalive`. An end marks its reads
and data writes on a `Watch`, and pings every 30s only while it is idle: a
read waiting on the socket and no data write pending. It calls the peer dead
when a ping goes 10s unanswered with the end idle throughout. A peer answers
a ping only while it has no data write pending (`Watch.AnswerPing`): behind a
pending write, a pong could only fail.

An end stops reading when its consumer does not take what it read: the
agent's when the shim does not read its input, the CLI's when its output is
paused (`| less`). The peer's write then backs up behind it. While the
stall lasts nothing is judged, since the end is not idle.

When it reads again, the read waiting is idle at once, but nothing may
arrive for a long time. If TCP dropped a segment at the stall, the
retransmissions fail while the receiver's buffer is full, and the timeout
doubles each time. After the stall the next retransmission comes only when
that timeout runs out, about the stall's length later, and Linux caps it at
120s (`TCP_RTO_MAX`). Through that quiet the peer's write is still pending,
so it answers no ping, and the end calls a live peer dead.

Measured on Linux loopback (a reader stops while a writer floods it, then
reads; the longest gap after it resumed):

| Stall | Quiet after it |
|---|---|
| 8s | 5.8s |
| 20s | 7.3s |
| 30s | 24.7s (`rto:26624 backoff:7`) |
| 70s | over 40s |

So the production timings can end such an attach: a quiet over 10s is
reached after a stall of about 30s, and a 30s tick falls in a 40s quiet.
Whether a stall leaves one depends on a segment being dropped at it, which
is not deterministic. Through the exec attach end to end, a 70s stall left
the client in zero-window persist instead (4 of 4 runs), which ends the
moment the end reads.

## Decision

### 1. A ping is judged only once the read has waited out the time the reads were stopped

A `Watch` sums the time its reads were stopped, from each read returning to
the next one starting, since the peer last answered a ping. Call that S. An
unanswered ping counts against the peer only if it was sent once the read
waiting had waited S, capped at 2 minutes (Linux's `TCP_RTO_MAX`). An
answered ping sets S back to zero and ends the waiting read's grace: the
peer had no write pending, so nothing of it was backed up.

- **Summed, not one stop at a time.** A consumer that takes a little at a
  time (a paste into a command that reads slowly, `less` paged through)
  stops the reads many times, briefly. TCP backs off through the whole run
  as through one long stall, so the quiet after it is as long.
- **Every read gets the whole grace.** The quiet can follow the first bytes
  drained after a stall, so it cannot end at the first read that returns.
  Data arriving shows the peer is live, so only a read that waits needs the
  grace.
- **Pings go on during the grace.** The keepalive still pings whenever a
  read is waiting and no write is pending, as before; a ping sent in the
  grace is given up if unanswered, and its answer, if it gets one, resets S.
  Were pings held back until the grace ran out, a busy stream's S would
  outgrow the wait between its reads, no ping would be sent again, and
  nothing would reset S.

Once the grace is over, an unanswered ping is judged as before. A ping sent
then gets its full timeout on top of the grace, which covers the base
retransmission timeout that the quiet adds to S.

### 2. In the shared rule, for both ends

It is `pkg/wskeepalive`'s rule (`Watch`), not one end's. The CLI
whose output was paused has the same quiet, with the agent's output write
pending. No caller changes: the `Watch` already sees every read start and
end.

### 3. The cost

A peer that dies is found up to `min(S, 2m)` plus an interval and two
timeouts after its last data arrived (50s past the grace with the attach's
30s/10s), where today it is found an interval and a timeout after this end
went idle. The second timeout is a ping sent just before the grace ran out:
it is given up only once its own timeout has passed, and the ticker then
starts a fresh interval.

- **After a stall.** Today a peer that dies during a stall is found only
  once the end reads again at all, so this lengthens a delay that is already
  open-ended.
- **After a busy stream.** The ordinary time between reads counts toward S
  too, and only an answered ping resets it. A stream whose peer declines
  every ping it gets, a write always pending, can build S up to the cap
  without a stall. A peer that dies in the middle of such a stream is found
  up to 2 minutes later than today.
- **Into the idle wait that follows.** An attach that goes idle right after
  such a stream keeps the grace in its idle read until the peer answers a
  ping: a peer that dies just then is found as late as one that died in the
  stream.
- **No cost once answered.** An idle read earns no grace of its own, and an
  answered ping clears what the reads earned. Once the peer has answered a
  ping since the reads last stopped, the 30s/10s bound holds as today.

## Alternatives rejected

- **Document the window and let the CLI's reconnect cover it.** The SSH
  server's attach has no reconnect: an sftp upload or a paste into a command
  that reads slowly would end the session.
- **A fixed 2-minute grace after any stall above a threshold.** It needs a
  threshold that means nothing to TCP, and it gives a full 2 minutes to a
  stall that can leave only a short quiet. A grace in proportion to the stall
  needs no threshold and costs a short stall nothing.
- **End the grace at the first data after the stall.** The quiet follows the
  first bytes drained: in the measurement, the reader drained a little before
  it went quiet.
- **Measure each stop on its own.** A slow drain is many short stops, each
  earning a short grace, while the peer's backoff grows through all of them.
- **Reset S after a read that had to wait on the socket.** A read served at
  once from the receive buffer says the peer is backed up, and one that
  waited says it is not. But a waiting read can't be told from a fast one
  without a timing threshold. Under load, a read from the buffer can take
  longer than the threshold, and a reset in the middle of a slow drain brings
  back the failure this ADR closes. Counting too much only finds a dead peer
  later, and the cap bounds that.
- **Leave it to ADR 26-11-24-684's in-band keepalive.** Its keepalive frames
  queue behind the same stalled input, and its 40s read silence is shorter
  than the quiet can grow. It would need this rule too.
- **Shorten the quiet in TCP** (`TCP_USER_TIMEOUT`, lower `tcp_retries`). The
  end's socket is not the one that is backing off: the peer's sending socket
  is. On the agent's side that is the CLI's or a proxy's, on another machine.
