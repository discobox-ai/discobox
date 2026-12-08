# Reconcile Engine Review Notes

- A mark made from observing a resource, not from new intent, is
  `MarkDirtyDrift`: a watcher, a status report, the engine's own periodic
  scan, any loop that re-finds a resource. Why: an intent mark cuts a failing
  row's backoff, and an observer of a broken resource fires on every pass, so
  it caps the retry interval at the observer's period. The scan did this with
  `MarkDirty` and held every failing pool and every undeletable sandbox at
  `ScanInterval` instead of `BackoffMax` (#2189). The two calls look
  interchangeable at the call site; they differ only on a row with
  `attempts > 0`.
- A write that changes what a resource should be makes its own intent mark
  (`MarkDirtyTx`, in its transaction), and never relies on the scan or a
  drift mark to get it retried. Why: neither cuts a failure backoff, so an
  edit that fixes a failing resource would wait out up to `BackoffMax`
  before it is tried. A pool edit and a provider instance's config change
  relied on the scan for this until #2189 made the scan a drift mark.
