# Pool reconciliation review rules

- Re-probe every changed outbound route, including direct and trust-only modes.
  A previously successful proxy probe cannot certify a replacement direct path.
- Never route a `RepairPool` error through the `ErrPoolNotReachable` requeue.
  A repair can return it before it replaced anything (discovm's first lookup),
  and the next pass would then reconcile in place the runtime the repair was
  owed for.
- A provider that keeps a pool's previous box on purpose — a release that does
  not resolve, bundles that do not apply, an agent that does not restart on
  its new placement — reports it with `sandbox.ReportBoxKept` beside its log
  line. The reconcile still settles cleanly, so nothing else tells the
  upgrade watch the pool runs its previous agent, and the server would report
  itself settled over it (ADR 26-11-14-624 §1).
- A provider that makes or starts a pool's box, or may restart the agent in
  a running one (the apply and the box's units after it), reports it with
  `sandbox.ReportAgentStarted`: a box start before the make or start, an
  in-place start before the apply, never later, and never a box start for a
  box an agent may already run in. Missing one makes the upgrade watch reject
  the new agent's first report and hold health a heartbeat longer; a box
  start for a running agent counts the old agent's heartbeats
  (ADR 26-11-15-294 §1, 26-11-15-602 §1).
- After an in-place start only a report marked `firstReport` counts before
  the settle. Never count an unmarked report from after the start: the old
  agent's heartbeat can land between the record and the restart
  (ADR 26-11-15-602 §3).
- A pass that fails before it writes the pool's row (`resolve`: a provider
  that cannot be built, as a Docker daemon that is off) records no
  `ErrorMessage`, settles nothing and is only logged and retried. Anything
  that says why a pool is failing reads that too: the upgrade watch hears
  every pass's error from `Reconcile` (`passEnded`). Health once read only
  the row and showed nothing in the very case it was built for
  (ADR 26-12-02-231).
- Never let a pass's raw error reach health beyond
  `sandbox.ErrProviderNotReachable`. `passEnded` keeps only that kind: an
  error returned before the row can be the store's, or a provider build's
  made with the instance's secrets filled in, and `/healthz` answers
  anyone. Widening it widens what an unauthenticated caller reads, and is
  the ADR's to decide.
- Do not pace anything that spans clean passes with the engine's failure
  count: a pass that settles without error resets it. Bootstrap attempts keep
  their own count (`PoolBootstrap.Failed`).
- Bootstrap lifecycle changes update all four places that describe it: this
  package's `DESIGN.md` ("Initial bootstrap waits"), `server/internal/model`
  and `server/internal/store` `DESIGN.md`, and `server/providers/DESIGN.md`
  ("Pool Failure and Recovery"). A new field on `PoolBootstrap` or
  `BootstrapEvidence` is such a change, even one that is display only; a
  place with nothing to add says so to its reviewer. A display-only field
  once updated this package's doc alone.
- A new writer of a pool column updates "Who owns which status field" in
  this package's `DESIGN.md`, and `server/internal/store/DESIGN.md` where it
  is a narrow store write: a mid-pass save of the provider's record
  (`RecordPoolHost`) once left the table naming the reconciler its only
  writer. A column `RecordPoolHost` saves (`runtime_state`,
  `host_credential`, `pool_machine_size`) is named in that table's row, in
  `server/internal/store/DESIGN.md`'s ownership bullet, and in both of the
  store's generation-guarded column lists (the reconciler's writes it, the
  intent write leaves it out). Why: `PoolMachineSize` was added to the
  store and the reconciler but not to either doc, the same miss twice.
- Display state a pass writes on the attempt (`PoolBootstrap.Waiting`) is
  cleared by the pass that ends it, not only by progress: a pass can get
  past a wait and report no evidence, and an expiry would then blame the
  wait it got past.
- Text copied from a pool onto its boxes (a `PoolRestart` reason) reaches
  every box with the API enabled, whoever made it. Copy only fixed provider
  words (the cause a provider passes `sandbox.HostStopped`), never an error, a pool's message or
  anything else that could carry another box's or the host's details; the
  pool's own record may say more (ADR 26-12-02-200 §3).
- A field added to `PoolSandboxStartedFrom` is copied by name into the
  `SandboxStartedFrom` `ReportPoolSandboxStates` stores, and
  `TestStateIngestCarriesWhatABoxStartedFrom` checks it arrives. Why: the two
  are separate schemas, and the warm key and commit were added to both and
  dropped between them, so a warm start was stored as a bare `from`.
