# Reconcile Engine Review Notes

- `WithErrorType` returns a name from a small fixed set, and never text taken
  from an error. Why: the name is a metric label, and an error's text holds
  IDs and paths, so each failure would create a new time series.
- A reconciler that records a failure on its resource and settles returns it
  in `Result.Failure`. Why: the engine sees a nil error and would not count
  the failure.
- A reconciler that returns `Result.Failure` also logs the failure with the
  resource's ID. Why: the engine logs only the runs it retries. A sandbox
  whose create failed once left no line in the server log (#2676). Limit the
  length of the error text if a sandbox can write any of it. Why: every
  project shares the server log.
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
  A settle that timed out can still land later, and clears or deletes a
  newer claim this node made: don't rely on the bound for correctness
  (#2418).
- Cancel a fenced run once (`claim.fenced`), never re-arm a fired lapse, and
  don't renew a claim found lost. Why: a renewal that pushed back a fired
  lapse canceled and warned again a lease later, and a lost claim left in
  the renewal made every renewal miss it, and warn again (#2288
  merge score).
- A reconciler's write under `context.WithoutCancel` after its run is cut
  short (sandboxes' `recordTeardownError` and pool wait, pools'
  `RecordPoolRestart`) is also made after a fence, onto a resource another
  server may hold. Don't add more until reconcilers can tell a fence from a
  shutdown (#2417).
- Renew each claimed row with a statement of its own, never one statement
  for several rows. Why: on PostgreSQL an UPDATE locks rows in scan order,
  holding each while it waits on the next, and deadlocks (40P01) with a
  transaction marking two of them in another order: across types (an intent
  marks `sandbox/X` then `sandboxPower/X`) and within one (a secret change
  marks many `sandboxSentinels` rows). Per type was not enough (#2288 merge
  score and review).
- Keep a fenced run's own error beside the fence (`errors.Join(cause, err)`),
  fence first. Why: replacing it hid why the run failed, in the log and in
  `last_error`.
- Bound each renewal statement on its own, and apply what a renewal found
  before reporting it failed. Why: with one bound for the whole pass and
  every result dropped on the first error, one locked or slow row left every
  other claim on the node to lapse and its run to be fenced (#2288 merge
  score).
- Time the next renewal from the start of the last one, never from its end,
  and keep a pass inside the interval less one statement's bound. Why: a
  lease is measured from the start of the pass that wrote it, so a slow pass
  that delayed the next one left that pass's later rows renewed past their
  hold, and their runs were fenced though every renewal succeeded (#2288
  review, t9).
