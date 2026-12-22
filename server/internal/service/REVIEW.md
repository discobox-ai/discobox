# Service Review Notes

- API service methods accept intent; they never perform provider work. Intent
  is the generation bump and desired-state write, committed in the same
  transaction as the reconcile engine's `MarkDirtyTx`, so accepted intent can
  never lose the mark that drives it.
- Avoid strict lifecycle pre-state tables; the reconciler decides work from the
  latest persisted desired and observed state.
- Reconciler writes are guarded by the generation the reconcile loaded
  (`store.WithGeneration`, `UpdatePoolWithGeneration`). A lost guard
  (`store.ErrGenerationConflict`) returns `reconcile.Superseded`, and the
  reconciler settles cleanly on `reconcile.ErrSuperseded`: the newer intent's
  own mark re-runs it against current state. Never retry stale intent.
- Start, stop, and restart are instructions forwarded to the pool agent, not
  desired state: they bump no generation and add no power desired state
  (ADR 0017 §9, ADR 0034).
- A reconciler never marks the resource it is reconciling (`ErrSelfMark`); to
  run again later it returns `Result.RequeueAt`/`RequeueAfter`.
- Provider operations return runtime state for the reconciler to persist; they
  do not write resource rows. Nothing publishes change events — there is no
  event broker (ADR 0081) — so a waiter polls the rows.
- A test that calls `Service.Start` stops the whole service (`Service.Stop`),
  not only its engine, in a cleanup registered after its `t.TempDir()`: the
  asset service writes its blob store there from work the test did not start
  (the release resolution, a fetch detached from a read), and on Windows a
  blob still being written fails the TempDir's removal (#891).
- A loop `Service.Start` leaves running is started with `runUntilStopped`, and
  `Service.Stop` calls the stop function it returns. Never start one with a
  bare `go` that ends only with `ctx`. The server closes the database after
  `Stop`, and `ctx` can outlive `Stop`: tests pass `context.Background()`, and
  a server stopped by `POST /shutdown` or a listener error has not canceled its
  own. The host memory watch was started with a bare `go`. It logged "database
  is closed" into other tests' captured logs (#2805).
- A loop `Service.Stop` waits for must return once its own context ends. The
  asset service's resolutions and fetches run on past their caller's context
  for up to ten minutes. `Stop` waits for a loop that calls them, such as the
  pinning of sandboxes from before bundles, only after `assets.Stop`, which
  ends them.
- The default provider install (`ensureDefaultSandboxProviderInstalled`) is
  not only a first-boot step: a server started with `installDefaultProvider`
  off writes no installed marker, so a later boot installs into a project its
  users have already set up. What it seeds must not overwrite or collide with
  their records — a free pool name, and the project's default pool set only
  when it has none.
- `TestCreateSandboxGivesUpWhenEveryDrawnHandleIsTaken` stores every handle
  `randomname.Generate` can give, `randomname.Count()` of them, so its run
  time grows with the name lists in `pkg/randomname`. Keep it drawing until
  it holds `Count()` handles. A stop after a run of draws with no new handle
  misses a handle often enough to make the test flaky.
