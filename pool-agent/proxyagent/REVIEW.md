# Pool proxy integration review

## Persisted policy

- Exercise upgrades with files written by old agents in [secrets_test.go](secrets_test.go).
  Bump `secretsDocVersion` for shape changes and convert on read. Preserve
  grant expiry and required route-list boundaries. A legacy judged or blocked
  route must still deny its required list.
- Older proxy units may run alongside new agents. A version bump alone cannot
  protect them. Put routes with new restrictions under a separate key unknown
  to those readers. Ignoring a new field on a familiar route can widen access,
  and rejecting the whole document can leave an older policy in effect.
- Treat `loadSecretsDoc` results as shared and immutable. Replace entries
  through `updateSecretsDoc`. Add new maps to `forUpdate` and exercise
  [copy isolation](secretsdoc_cache_test.go).
- Preserve the serial and acknowledgement protocol for bound Git pulls,
  including the first load with a missing file or zero serial. Check
  [gitpull_test.go](gitpull_test.go) and older proxies that lack the marker.

## Forwarding

- Restrict the Git forwarder to authenticated CONNECT for the chosen remote
  host and port. Keep tokens out of argv. Reserve 403 for pool policy refusal
  so local routing errors do not send users to their egress rules.
- Keep the [gate](gate.go) inactivity window longer than both the
  [control-plane heartbeat](../../pkg/requestprogress) and the box monitor's
  quiet stream hold. Test renewal on progress and propagate read errors
  unchanged. Converting them to EOF silently completes a truncated transfer.
- Pass broker errors through `forSandbox` so transport details stay in pool
  logs. Report whether a credential was carried from audit data, but leave
  rejection classification to the reporter that knows the retry outcome.
