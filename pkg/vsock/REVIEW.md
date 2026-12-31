# VSOCK framing review

- Keep `CloseWrite` a true half-close. Disable yamux's stream close timeout
  and keepalive. A process can produce output long after stdin ends.
  The connection owner handles liveness.
- A failed send must wake writers waiting for window space, even after
  a deadline reset. Return the error to the writer while allowing reads
  to drain. Passing it straight to yamux can close the session before
  the peer's last bytes arrive.
- When upgrading yamux, check the [framing adapter](frame.go) against
  header and payload write boundaries and send-loop shutdown. Exercise
  [partial writes, stalled readers and half-close](frame_test.go).
- Coordinate changes with [vz](../../server/providers/vz/DESIGN.md) and
  the [guest image](../../vm-image/REVIEW.md). Both sides must agree on
  framing and the guest embeds this package.
