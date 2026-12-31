# Sandbox review

## Lifecycle and power

- Test inline and worker execution. Distinguish a retryable wait, terminal
  failure and superseded generation. Bound a wait by actual progress and
  check context cancellation before interpreting a missing result.
- Keep teardown retries durable across loss of contact. Check
  [archive](archive_unreachable_pool_test.go), [repair](repair_unreachable_pool_test.go)
  and [purge](purge_retry_test.go) separately.
- Test [wakes](power_reconcile_test.go) with an intervening suspend, canceled
  timer and failed start. Consume the wake only after the pool answers.
  Repeated status observations should preserve failure backoff.
- Check [owed delivery](owed_source_test.go) before every path that can
  start the runtime. Protect both current and pending harness references
  from deletion. Clear old prompts when switching harnesses.

## Marks a pool observation earns

- Mark deliveries triggered by a restart or a capability change as drift
  in the transaction recording the report. Include every affected sandbox
  when the shape of sentinels or proxy policy changes.
- Use an intent mark for due wakes only on the transition to active and
  ready. Exercise both the status report and recovery from offline during
  pool reconciliation. Repeated ready reports must preserve backoff.

## Authority and data

- Revalidate deletion, API access and parenthood after a waiting acquire.
  Test [child streams](child_stream_test.go) on another server's authority
  edit and on an egress-only edit.
- Check inherited credentials and policies as well as explicit child inputs.
  Mark power in the transaction answering an agent request, including denial.
- An explicit empty delivery clears old data. Check every sentinel field in
  `readSentinelSend` and `sentinelSend.same` so a stale create cannot undo
  a newer push. Test both [sentinels](sentinels_test.go) and
  [proxy policy](proxy_policy_test.go).
- Validate paths where a host tool consumes them, including imported values.
  Keep anchored source and home checks compatible with valid host paths.
- Resume [stream tests](events_test.go) from an ID the stream issued.
  Check role redaction after reset as well as live updates.
