# Endpoint review

## Shared peer connections

- Pair `acquire` with `release` for every stream on a shared iroh
  connection. A direct open bypasses the capacity accounting that triggers
  additional connections. Exercise [pooling and cancellation](iroh_transport_test.go).
- Bound connect and stream open separately. Use the endpoint's lifetime
  for a shared dial and each caller's context for its own wait. Cancelling
  the first caller must leave other waiters able to connect.

## Local server startup

- In [launch probes](autolaunch.go), distinguish an absent listener from
  a busy one. An established connection without a timely answer, a waiting
  named pipe or a full Linux socket backlog can mean the server is busy.
  A TCP connect timeout alone does not establish a listener on Windows.
  Once starting, rely on `ListenerGone` to identify disappearance.
- Recheck readiness and version under the launch lock. A server that
  appeared while waiting can satisfy the request. Avoid launching a
  second one. A replaced server can still be draining after the listener
  closes, especially important when replacing a loaded Windows executable.
- Keep the [lock wait](launchlock.go) cancellable. Budget for every wait
  a holder can make, plus download time. Progress can repeat when the
  reported holder changes even under one lock acquisition.
- Pass nonempty values to `systemd-run` via its environment. Arguments
  are visible to other users. Preserve explicit empty overrides such as
  `DISCOBOX_CONFIG_FILE=`, including on fallback to direct launch.
