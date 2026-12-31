# libkrun review

- Probe required block and network exports individually. Binding order can
  vary, so a missing feature must produce the same actionable diagnosis
  whichever symbol fails first. Keep the host fallback warning on one line.
- Test [startup](startup_test.go) with a queued heartbeat or new console
  output at the timeout boundary. Drain pending evidence before killing
  a slow launcher.
- Check server death during launch. A manual launch can lack a watchdog
  pipe, so verify the descriptor before treating a failed read as death.
- Exercise [shutdown](close_test.go) across several pools. Request guest
  poweroff before forcing exit and ensure stale clients and sockets cannot
  reach the next boot. Check [connection reuse](agent_socket_test.go).
- Keep guest-initiated sockets distinct from VM-owned listeners when
  validating and cleaning paths. Check the [guest review](../../../vm-image/REVIEW.md)
  before changing disk order, required devices or the shutdown protocol.
