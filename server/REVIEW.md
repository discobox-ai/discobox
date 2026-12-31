# Server review

## Contracts

- Check both upgrade directions for closed OpenAPI objects. An old client can
  reject a new property or a missing required field. A new client can reject
  an old server's retired property. Check every route returning the type.
- Keep JSON fields passed through `services.Convert` aligned with the schema.
  Decode stored snapshots into the current type before serving them. A single
  old snapshot must not break an entire listing.
- Retain a YAML-only decode field and a warning for retired settings. Test an
  old config with the key present, since strict decoding precedes warnings.
- Compare the vz replacement in `go.mod` with disco-vm's pin after dependency
  changes. Linux builds miss Darwin-only API drift.

## Connections and streams

- Validate the handshake and Origin before launching a pool command. Keep
  signals and disconnects observable when stdin stalls. Never silently discard
  input or mix server frames into an active terminal helper stream.
- Test cancellation on idle, blocked and hijacked connections. Revoking access
  must still close them. Check the corresponding enforcement paths in
  `irohd`, `sshd` and `rexproject` when changing permission lifetimes.
- After a generated response starts, propagate body errors to
  `problemErrorHandler`. Writing another status corrupts the error contract.
  Streaming tests should distinguish a flush from the handler returning.

## Startup and diagnostics

- Re-read the singleton holder's stopping state on each lock attempt.
  Bound health probes independently of shutdown requests and preserve the
  per-launch error record for service-manager launches.
- Compare SSH and iroh key creation, import and re-sealing. A losing creator
  must read the winner from an authoritative connection.
- Include provider construction inputs in `sandbox.buildKey`. Extraneous
  cache invalidations can shut down live VMs.
- Treat loopback as reachable from guests. Keep separate credentials on
  diagnostic endpoints and secrets, URL queries and DSN passwords out of logs.
- Report gauge errors through `otel.Handle`. Returning an error from one
  callback can suppress an entire periodic export.
