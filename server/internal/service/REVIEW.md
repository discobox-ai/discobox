# Service review

- Test a later boot enabling default provider installation in an existing
  project. Preserve chosen defaults and avoid name collisions.
- Check startup order against [cluster tests](cluster_test.go) and
  [pool health tests](pool_health_startup_test.go). Register reconcilers
  before starting the engine.
- Pair `runUntilStopped` with a stop call and cover partial startup failures.
  Stop assets before waiting on work that may depend on detached asset fetches.
- Test shutdown with a live parent context as in [loops_stop_test.go](loops_stop_test.go).
  Register whole-service cleanup after allocating temporary storage so
  background writes finish before removal.
