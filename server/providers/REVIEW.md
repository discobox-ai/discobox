# Provider review

## Placement and repair

- A driver reports backend state. Keep Docker readiness and container logic
  in the engine and orchestration in the reconciler. A provider call can run
  inside that pool's own reconcile, so waiting for the same reconcile deadlocks.
- Check `RunsOnServerHost`, `SharedAccount`, `BoxesInPoolVM` and
  `PoolVMOnServerHost` against the actual execution and isolation model.
  [Registration tests](providers_test.go) cover the local VM declarations.
- Distinguish service outage, host failure and an agent's explicit refusal.
  Mark the host unresponsive only with evidence against that host. A
  starting container alone proves neither readiness nor failure.
- During an in-place apply, check `HandOverFailure` before keeping an old
  box. Use the units' slot decision. Persist changed host state even on a
  requeue before `begin`. See [handover tests](poolruntime/units_command_test.go).
- Test cleanup on a shared daemon with a sibling pool, an absent agent and
  a retry after partial deletion. Use primary reads for orphan decisions.
  Check ownership labels, anonymous volumes, console helpers and pool trees.

## Calls that can outlive their caller

- A missing runtime record cannot establish that a sandbox is gone.
  Exercise lost create responses on every operation that settles on
  not-found. Preserve [Remove's narrow exception](poolruntime/provider.go)
  for a missing agent and an unreported sandbox. A deadline or edge
  credential refusal still needs a retry.
- A create recovery deadline bounds waiting and starting another attempt.
  Cutting an admitted create on that timer can leave a live sandbox behind.
  Preserve fencing when retrying a start against an older agent.
- For bounded writes use `withCallDeadline` and `expiredCallError` so the
  agent also stops waiting. Otherwise a stale queued policy update can
  overwrite a newer one after a retry. Consider the agent's full boot
  sequence when budgeting a start. Create and tree import have separate
  lifetimes. Exercise [teardown deadlines](poolruntime/teardown_deadline_test.go).
- Release per-call leases and test [reuse of a spent lease](poolruntime/agent_client_lease_test.go).
  Drop cached connections across guest boots. A channel must close when
  its [cluster lease](poolruntime/channel_lease_test.go) is lost.

## Host boundaries

- On replacement, close the previous driver before publishing its successor
  and refuse starts through stale references. Try a provider edit with a
  running VM and a repair with existing disks.
- Verify a required [fence](poolruntime/fence_test.go) before placing any
  credentials. Use resolved outbound settings during bootstrap and redact
  command failures that can echo them. Test with an empty daemon cache.
- Keep host diagnostics available through agent failure. Bound each
  readiness probe and release its resources on cancellation.
- Stage and validate a guest build before replacing a working one.
  [Publication tests](dockerworker/guestimagebuild_test.go) cover partial
  builds. Check the [guest contract](../../vm-image/REVIEW.md) when adding devices.
