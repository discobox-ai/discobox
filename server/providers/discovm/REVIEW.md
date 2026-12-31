# Machine provider review

## Identity and recovery

- Check the scope, network placement and fence before installing credentials,
  including on adopted machines. Exercise a stale name and a machine
  that exists but cannot currently be queried.
- Preserve the recorded authentication method across host removal. Check
  the account before destructive replacement. Test an account change while
  sandbox machines still exist.
- Keep key material out of provider records, logs and errors. Restrict
  sentinel resolution to the recorded sentinel and declared hosts. Recover
  the machine's existing sentinel after a lost record where possible.
  See [sentinel tests](poolkey_sentinel_test.go).
- An agent address recovered from a record is only suitable for a channel
  that pins the enrolled pool key. An HTTP header cannot establish who
  controls a reused address. Keep the upgrade token scoped to the channel.
- Exercise expiry, rejection and machine replacement in [edge tests](pooledge_test.go).
  A 401 without `PoolAgentHeader` can signal an edge refusal. Classify it
  as such only after seeing the agent mark responses. Bound renewals and
  check that routine lookups reuse tokens.

## Driver changes

- Check any dependency update against the linked drivers' declarations,
  `Check` behavior, start readiness, error categories and command semantics.
  Validate [Archil's systemd integration](archil_systemd_test.go) when
  changing the way a guest starts.
- Give service calls a deadline. Convergence also runs on periodic scans,
  so measure per-pool API traffic. Keep unknown machine state distinct from
  confirmed absence and a service refusal distinct from silence.
- Test deletion with snapshots left in the pool scope and with the host
  already absent. A failed attempt must leave enough identity to retry.
- Verify base changes against [base selection tests](base_test.go) and
  a freshly created machine. An existing guest may still run its old base.
