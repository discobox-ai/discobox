# Pool review

- Exercise [bootstrap retry](reconciler_bootstrap_retry_test.go) when a
  repair returns `ErrPoolNotReachable` before replacing the host. Do not
  treat it as an ordinary reconcile waiting for contact. Clear display
  waits when they end, even without new progress.
- Report retained runtimes with `ReportBoxKept` and signal a possible
  agent start before starting or applying. In [upgrade tests](upgrade_test.go)
  distinguish a late heartbeat from a fresh first report.
- Check new status writers against both generation-guarded store updates
  and mid-pass host writes. Include an agent report during provider work.
- Keep raw provider failures out of public health, including errors before
  a row was updated. A restart reason copied to sandboxes must be safe
  for every sandbox to read.
- Re-probe changed [outbound routes](outbound_test.go), including trust-only
  edits and a change from a proxy to direct access.
