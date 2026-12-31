# Pool proxy review

## Routing and identity

- Exercise two clients sharing an address in the [identity tests](identity_test.go).
  Carry identity through tunnel, policy, trust, credential and audit paths.
  For a new control read, extend [scope tests](control_auth_test.go) and
  verify the real handler consumes `client_id`, including counters and totals.
- Compare the host and port understood by validation, lookup, URL rewrite
  and dial. Test alternate IP spellings, zones, mapped addresses, NAT64 and
  names resolving to disallowed addresses on direct and upstream routes.
  Exercise rule changes against [existing connections](dial_public_test.go).
- Check [gateway](gateway_integration_test.go) ambiguity at segment boundaries,
  method overrides and encoded paths. Verify both the original and rewritten
  requests, including a swapped query, removed credentials and target pins.
- Keep SOCKS limited to CONNECT. Check policy before DNS lookup and test
  [UDP refusal](socks_associate_integration_test.go) even for an unrestricted
  client. The library's datagram relay would bypass per-destination audit.
- For [SSH](ssh_integration_test.go), check the SOCKS proof against the client
  at connect time. Exercise changed host keys and disallowed ports. Audit
  only keys actually offered, using binding IDs. Keep the relay allowlist
  explicit in both directions, including global and channel requests.

## Credentials and recording

- Test denial, [resolver outage](secret_outage_integration_test.go), rotation,
  revocation during lookup and a [retry](secret_retry_integration_test.go)
  with unchanged credentials. A control-plane 401 concerns the pool's own
  authentication. It is a transient resolution failure.
- Follow every new substitution through audit, error text, retries, cache,
  spools and an origin echoing the value. Record the original body on a
  body swap. Check the [streamed raw refusal](rawwatch_integration_test.go)
  after headers have already been swapped. Redact actual wire spellings,
  including shell-trimmed raw values.
- For [WebSocket inspection](websocket_place_integration_test.go), take the
  connection write lock before the final decision. Release the policy
  publication lock before network I/O. A stalled peer cannot delay
  revocation for the whole pool. An unreadable inspected message must
  never fall back to an uninspected relay.
- Bound headers after redaction. Refuse an oversized request before sending
  it. Silently truncating a sent request's recorded headers would let
  padding hide selected fields.

## Streaming and shutdown

- Test [gRPC](grpc_integration_test.go), [hop headers](hopbyhop_test.go)
  and [mid-body failure](gate_truncation_integration_test.go) on each
  affected HTTP path. Preserve trailers and propagate read errors.
  A clean EOF can make a truncated transfer appear complete.
- Check refusal status on Git RPCs as well as API requests. A Git refusal
  can use HTTP 200. Record the actual status and keep outage and trust
  failures distinguishable.
- Preserve half-close behavior through connection wrappers. Test both
  directions ending first, writes during shutdown and a reset after the
  last response. Track hijacked connections through final recording.
  Avoid adding work to an empty wait group after drain begins.

## Storage and upgrades

- Keep schema additions writable by the prior release. Use `retiredColumns`
  for removals. Exercise [purge during handover](handover_purge_test.go)
  and delayed rows after purge.
- Queue usage work only after commit. Test re-reading a long-lived stream
  after earlier response rows expire. Those responses already contributed
  to totals.
- Test queue pressure with [stallWriter](internal/audit/purge_test.go).
  Holding the database connection alone still lets the writer drain a batch.
- Check cache entries against older readers before changing the header.
  Older proxies consume `StatusCode` during rollback and drain. Exercise
  [hit shape](internal/cache/shape_test.go), a truncated file and
  [concurrent writers](internal/cache/handover_test.go). A failed commit
  can occur after rename. Count a published entry and preserve sidecars
  still needed by another writer.
