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
- Every write that settles or renews a claimed row is guarded by
  `claimed_by = me`, and a run's context is its own (`execute`'s `ctx`), never
  `e.ctx`. Why: with several servers on one database a claim can pass to
  another node mid-run; an unguarded settle deleted the row that node was
  running, and a run on `e.ctx` kept reconciling after its claim lapsed
  (#2288).
- A row this node runs stays in `running` until its settle is written, and
  `claimOne` excludes every row in `running`. Why: `claimed_by` names the
  node, not the claim, so a settle landing after this node re-claimed the row
  clears the newer claim or deletes its row; a run canceled by its lapse
  returns with its lease nearly gone, so nothing else keeps the row from
  being claimed again in that window (#2288 review).
- Bound every settle write (`settleContext`), and never on `e.ctx`. Why: a
  row stays in `running` until its settle is written, so a settle hung on a
  dead connection holds its type's concurrency until TCP gives up, and the
  fence fires exactly when the database is unhealthy; on `e.ctx` a settle
  made while the engine stops would be dropped (#2288 rebase review).
