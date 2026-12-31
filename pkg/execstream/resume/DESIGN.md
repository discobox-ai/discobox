# Resumable exec streams

[Conn](client.go) preserves a logical attachment across physical connection
changes. The [host](../host) uses [Server and Receiver](server.go) to keep
track of actions already applied to a process.

## Replay contract

Input, signals and closing stdin can have irreversible effects. Assign
each a position, retain it until cumulative acknowledgement and apply
positions in order. A lost acknowledgement can cause retransmission.
The receiver serializes application and deduplicates repeats. A failed
application cannot advance the acknowledged position. When retained bytes
reach the limit, apply backpressure to the caller.

Resize and readiness describe current state. Restore the latest values
after reconnect. Repaint is a request for the current connection only.
Keep terminal output arriving between replay acknowledgements intact.

## Host replacement

The [handshake](protocol.go) carries the session token, oldest available
position, newest accepted position and the last known host instance.
An exec ID can survive process replacement, but the new process has no
history of the old process's input.

- With the same instance, use the host's applied position. Reject a
  resume if eviction left too little information to replay safely.
- With a different instance, abandon outstanding actions and start at the
  client's accepted position. Replaying into the new process could type
  old input into a different program. Delivery positions remain monotonic
  even though abandoned input was never confirmed applied.
- A surviving rex run can outlive its agent. `NewKeptServer` restores
  host identity and positions so an agent restart can resume that run.

Handshake frame lengths are exact. Check older sandbox hosts before
changing the format. Protocol rejection is terminal. Reopening a transport
cannot reconstruct missing session state.

## Observations

A [heartbeat](timing.go) measures the physical path, including any queue
the probe traverses. A skipped probe gives no sample. An action's
acknowledgement includes disconnected time and host application. Neither
proves the program consumed the input or produced a particular output.
Keep UI thresholds outside the protocol and connection lifecycle events
out of the terminal byte stream.

[Observer callbacks](observer.go) run on the stream path. Keep them
nonblocking, avoid reentry and exclude payloads from diagnostics. Test
[interruption and replay](client_test.go) together with [host replacement
and eviction](server_test.go).
