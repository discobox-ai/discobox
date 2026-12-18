# pkg/vsock review notes

- **Keep yamux's stream close timeout off in `frameConfig`.** Its default
  resets a stream five minutes after this side's `CloseWrite` if the peer has
  not ended its own side, which cuts off a container's output streamed after
  its client closed stdin (ADR 26-11-18-067). The session ends when its
  connection is closed instead.
- **A framed connection's `CloseWrite` is the stream's half-close; never make
  it a no-op.** A caller that finds the method believes the peer saw EOF.
  Both the guest's services and the vz host use this package, so a change to
  the framing here is a guest-image change: it makes the pinned guest stale
  (`internal/cmd/discobox-vm-pins`) until a new one is published and pinned.
- **Never let a failed write reach the session.** yamux ends the session on
  any send-loop error, and ending it closes the connection with the peer's last
  bytes unread (a window update fails once the peer has hung up).
  `frameTransport` keeps the error and drops later writes. `framedConn.Write`
  returns that error to its caller. The session ends when its reads do.
  yamux counts the dropped frames against the send window, so the failure
  must also wake a Write waiting for window (`wakeWriters`): without it that
  Write waits for the reads to end. `framedConn`'s deadline setters put the
  wake's past deadline back after a failure, since a caller resetting its own
  deadline would otherwise undo it.
- **The framing has no liveness of its own.** Keepalive is off, and a failed
  write no longer ends the session, so a framed connection lives exactly as
  long as its socket reads do, like an unframed one. Don't add a timer that
  closes the session after a write fails: it cuts off bytes a live peer is
  still sending. Nothing in the framing notices a peer that went without
  ending its connection: only the connection's holder can, and on vz only
  `dockerworker.PoolAgentClient` does (it drops a panicked guest's connections
  when the guest refuses a dial; `server/providers/vz/DESIGN.md`).
- **When upgrading yamux, check how its send loop writes frames.**
  `frameTransport` counts payload in a separate body write after a data header.
  Also check that session Close still joins the send loop. Run the framed
  write shutdown regressions before relying on those guarantees.
