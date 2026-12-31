# Reconcile review

- Test re-mark during execution, including a failing run. Check both new
  intent and observation against [backoff](backoff_test.go) and
  [drift](reconcile_drift_test.go).
- Guard renewal and settlement by claimant. Keep a settling row in `running`
  and out of local admission until settlement completes. The worker ID can
  be reused across claims by one process.
- Use the run context for work and a separate bounded context for settlement.
  Detached resource writes after cancellation may race the next holder.
  Preserve both the fence and underlying error. See [fence tests](fence_test.go).
- Renew rows individually to avoid lock-order deadlocks with multi-resource
  intent transactions. Bound each attempt, apply partial progress and measure
  the next interval from the start of the pass.
- Filter saturated partitions before limiting candidates. Include a test
  where a later eligible key would otherwise starve.
- Keep metric error types finite. IDs, paths and raw error messages make
  unbounded labels.
