# Provider Review Notes

- Backend-owned pool runtime drift detection should not mutate orchestrated
  resource lifecycle rows in place. For rows that still exist it marks the pool
  for reconciliation (`sandbox.PoolManager.SchedulePoolReconciliation`, a drift
  mark that never cuts a failure backoff); direct provider cleanup is reserved
  for managed runtime orphans with no DB row.
- A pool list that decides what is an orphan is read from the primary
  (`sandbox.PoolManager`'s `ListPoolsForProviderInstance`, the drift
  watcher's, and `ListPools`, pool-sync's, do). A cleanup that lists runtimes
  itself lists them before it reads the rows, as the Docker drift watcher
  does. Why: a pool's row commits before its runtime exists, so rows read
  first, or from a replica that lags them, miss a pool created a moment ago,
  and its fresh container is removed as an orphan (#1473). Pool-sync cannot
  keep that order, since the control plane pushes the set and the agent
  scans after it is read. It sends the set's age instead, to an agent that
  declared `poolSyncListAge`, and the agent spares what was made since, less
  `poolSyncListMargin`; an older agent is sent the bare set and spares
  nothing (#1643).
- When a retry loop gains a per-attempt bound, recheck every doc and comment
  that quotes the loop's total. Why: pool-sync's attempts were described as
  bounded by `poolSyncRetryBackoff` (about 15s) after #1876 gave each attempt
  a one-minute `poolSyncAttemptTimeout`, which made the pass, and the age of
  the set it sends, minutes long (#1643).
- Provider code can run inside a pool's own reconcile: `ReconcilePool` and
  `RepairPool`, and `Initialize`, which the pool reconciler's resolve runs
  whenever it rebuilds the provider (after an update, or a startup resolve
  that failed). A mark of that pool there is refused with
  `reconcile.ErrSelfMark`. On a path that only reconciles, do not mark the
  pool: the reconcile's own `Result` re-runs it, as pool-sync and the
  registration timeout do. Where one call marks many pools, as `Initialize`
  does, skip `ErrSelfMark`, since that pool is already reconciling, and keep
  marking the others. An error returned from a resolve leaves the provider
  uncached, so every later pass fails the same way (#377).
- Keep pool-runtime drift detection separate from sandbox-runtime
  reconciliation. Even when both are Docker containers, drift detection may only
  observe pool runtimes; sandbox containers are owned by the pool-agent
  sandbox runtime and reached through sandbox reconciliation.
- Do not delete persisted pools as a repair strategy for failed reconciliation
  or pool downsizing unless the control plane has proven no sandbox is assigned
  to that pool. The engine may recreate the pool host container (and a driver its
  VM) for an existing pool, but must preserve the pool host row and pool ID.
- Pool repair must preserve state: container recreation keeps state in the
  bind-mounted state trees, which outlive the container, and the engine
  replaces the VM only when it is missing or unhealthy. A VM `HostedHere` whose Docker daemon does
  not answer is unhealthy whatever its running state says. Set `HostedHere`
  only for a VM this process runs and reaches without a network: for any other,
  a silent daemon may be the path's fault, and a restart kills a healthy pool.
  Never invoke repair from a pool host delete path.
- A pool repair that loses state is the exception to the rule above, and
  there is one: a disco-vm pool repair after a restart that didn't hold
  removes the machine and loses the agent's state on its root (ADR
  26-12-01-848 §3). Escalate to it only on that record, never on a first
  repair. Why: a restart mends most failures and keeps every sandbox's
  record. A recreate keeps none.
- `failed` is only for pools that never completed create, and even there it
  is the last attempt's verdict: the pool reconciler starts a new bootstrap
  attempt after backoff, so never treat it as abandonment. Gate any
  new terminal-failure transition on `!Pool.EverCreated()`. A created pool
  that fails a reconcile/repair keeps its state and records the error against
  that generation (`offline` only when its heartbeat is also stale) and keeps
  being re-driven (`SchedulePoolRepair`), not latched. Do not add checks that
  treat every `state==failed` or `errorMessage` pool as terminal (the pool
  reconciler's pending stamp and `failReconcile`, the docker watcher, and
  `poolruntime`'s `settledFailure`, all special-case `EverCreated`). A
  sandbox waiting on a pool is where this was missed twice (#454, #1300): a
  created pool's message ended a create's wait, and the box that then ran was
  settled `failed` with it.
- Keep Docker out of `poolruntime` and `internal/sandbox`. Container mechanics
  belong in `dockerworker.Engine`; anything backend-specific belongs behind
  `dockerworker.Driver`. A new Docker backend implements only the driver: VM
  lifecycle, the Docker lease and the two agent leases (the channel's must not
  wait for the agent to be ready; see the note on it below), `PoolLogs`, and
  `GuestImageBuildSpec`
  (the last two may return `sandbox.ErrPoolLogsUnsupported` /
  `sandbox.ErrGuestImageBuildUnsupported`).
- A driver where every pool-agent dial opens a new connection into the guest
  (vz's VSOCK, libkrun's socket that libkrun maps to one) leases one keep-alive
  client the VM owns (`dockerworker.NewPoolAgentClient`), closed when the VM
  stops or is replaced. Never build an `http.Transport` per lease there: every
  pool-agent call takes its own lease, so a per-lease transport dials the guest
  for every proxied request and every poll of an attached console (#1335).
  The same holds for a remote driver reached through a credentialed edge
  (archil): its client is built once per credential (`discovm`'s
  `serviceEndpoints`) and shared by every lease, or each call opens a new TLS
  connection to the edge and leaves another idle one behind.
  wslc is the exception: its dials are streams on one multiplexed relay
  session, so a per-lease transport opens no new guest connection.
- An error a pool-agent dial returns, including one the keep-alive client
  makes up (`dockerworker.PoolAgentClient` failing a dial a `Close` overlapped),
  must be one `poolruntime`'s `poolAgentUnanswered` reads as unanswered (a dial
  `*net.OpError`, a reset or refusal, or `sandbox.ErrPoolEdgeRefused`).
  Anything else settles a create as failed instead of waiting out a rebooting
  guest (#1355).
- A credentialed edge refusing the server's own credential must come out of
  the lease's transport as `sandbox.ErrPoolEdgeRefused`, never as the edge's
  401 response (`discovm`'s `edgeCredential`, once the agent is seen to mark
  its answers): a 401 reads as the agent's answer, and settled the first
  create after a revoke as failed (#1879). This is the third miss of this kind
  on this path, after #1355 and #1043.
- A pool container whose healthcheck is still `starting` is not a failed
  reconcile. Report it as `sandbox.ErrPoolNotReachable` and let the pool
  reconciler come back: a failure on a pool with sandboxes assigned repairs it,
  which removes and recreates that container and restarts the healthcheck —
  and a pool container restarts for ordinary reasons (a Docker restart, a
  development image rebuild), usually with something attached and waiting on
  it. The same sentinel is what lets a caller that can wait (the attach wait,
  ADR 0039 tier 1) wait instead of failing, so do not flatten it into a plain
  error anywhere on the acquire or reconcile path.
- The control-plane channel's lease (`AcquirePoolAgentChannelClient`) must not
  wait for the pool's agent to be ready. The agent makes its first report, and
  answers its healthcheck, only once the server has opened the channel: dialed
  on the API's lease, which the local Docker driver refuses while the check is
  starting, the channel opened only after the check had failed, and every new
  Docker pool container was repaired just as its agent came up (#2265). Every
  other call keeps the API's lease, which waits.
- Mark `sandbox.ErrPoolHostUnresponsive` next to `ErrPoolNotReachable` only
  when the provider has just answered that the host is up and the host
  itself doesn't answer. Never mark it for a driver's service that doesn't
  answer, or for a host this same pass started, which is still booting. The
  pool reconciler restarts a pool silent past its bound over it, so a wrong
  mark restarts every pool of a provider that is down, or one mid-boot
  (ADR 26-12-01-798 §2).
- `begin`, and the reconcile's every write of the pool row
  (`store.UpdatePoolWithGeneration`), stores the lifecycle and runtime columns
  only: `state`, `runtime_state`, the error, never `Ready`, `Schedulable` or
  `Degraded`, which the agent's own reports write. What closes placement is
  the stored `registering` state. Setting those flags in memory before `begin`
  persists nothing, so do not order code, or justify it, as if it did (ADR
  26-11-17-503's review believed it did, for a round).
- A running pool container proves only that systemd is up: it is PID 1, and
  the agent's unit restarts a failing agent for ever. A wait for a pool's agent
  must ask the agent, through the container's healthcheck where it has one, or
  its unit in either slot (`bundle.AgentUnits`, `Type=notify`) where it has none (VSOCK on
  `libkrun` and `vz`), and be bounded. A wait on container state alone passes a
  box whose agent never comes up, and nothing re-drives a registered pool that
  then goes offline.
- A pool's host that a driver cannot find (no VM yet, the pool container
  removed for a replacement) or a booting VM that has not bound the agent's
  socket is `sandbox.ErrPoolNotReachable` on the pool-agent acquire path,
  never `sandbox.ErrNotFound`: the pool row stands and the reconciler brings
  the host back. `ErrNotFound` there reads as the sandbox having no runtime, so
  a start is told to repair it and a delete, archive or policy push skips the
  pool (#893). `Engine.AcquirePoolAgentClient` and
  `Engine.AcquirePoolAgentChannelClient` map it for every dockerworker driver; a runtime that does not go through the engine
  (discovm's missing machine) maps its own.
- The one place an unreachable pool becomes `ErrNotFound` on purpose is
  `poolruntime.Provider.Remove` of a sandbox with no state
  (`placedPoolClient`), and only after the acquire itself refused or the
  agent it reached did not answer the remove. Such a
  sandbox is most likely to sit on a pool that never came up, and a pool
  cannot be deleted while it holds sandboxes, so a delete that waited on it
  would hold both forever. The pool's reaper collects what it made. A path
  that newly asks a pool on delete must not make the delete depend on that
  pool coming back (#1095).
- A `poolruntime.Provider` method whose not-found a reconciler settles on
  (`Remove`, `Archive`, `Update`, `PowerDown`, the power instructions behind
  `instruct`) must not find its pool from provider state
  alone (`agentClientFromState`): a create that failed, went unanswered, or
  was superseded by a newer intent made its container but wrote no state, so
  not-found there settles the row while the container keeps running. Fall back
  to the row's pool: `agentClientForSandbox`, which waits on it, for `Archive`,
  `Update`, `PowerDown`, `instruct` and any new such method; `placedPoolClient` for
  `Remove` only, per the note above. This was missed three times, for `Remove`
  (#1095), `Archive` (#1322) and then the power path (#2251, a box that never
  powered down); check any other method on that path that still reads state
  alone. The same mistake can sit in a caller: a reconciler that skips the
  provider call when the row's runtime state is empty (the sentinel delivery
  did, #2251) never reaches that container either. A row always names its
  pool, so call the provider and settle on the pool's own not-found.
- `createOnPool`'s recovery deadline (`waitCtx`) bounds the host wait and the
  start of each attempt, never the attempt itself: send `client.Create` under
  the caller's `ctx`. An attempt the agent took is queued behind the lost one
  on the sandbox's lock, and cutting it records a create failed that the pool
  then finishes, a live sandbox with no state (#2251). It was moved onto
  `waitCtx` once without a stated reason (cd958f252).
- A `poolruntime` call the agent was not there to answer (`poolAgentUnanswered`:
  refused, reset or closed under it, or refused by its edge) is `sandbox.ErrPoolNotReachable`
  (`poolAgentLostError`) wherever its caller waits or retries, never the bare
  transport error: that reads as the agent's answer, and the caller settles
  it. Create, then the power instructions after an upgrade replaced every
  agent, then archive and remove after a restart (#1043) each shipped without
  it; check every new call to the agent against it. `Remove` of a sandbox with
  no state is the exception, by the #1095 note above: unanswered there is
  not-found too. Not so one not answered within `poolAgentCallDeadline`: that
  agent took the remove and is still there, queued behind work (most likely
  the create that never finished) that may still complete, and not-found
  would drop the row while it leaves a box running, secrets in its egress,
  that nothing deletes. Nor an edge's refusal of the server's credential:
  the agent is up, and the remove is waited out like any other. #1095 is
  about a pool that is gone, not one that is slow. `Archive`'s fallback pool
  is waited on, so its unanswered archive is `ErrPoolNotReachable` like any
  other.
- Every `poolruntime.Provider` call to the agent that writes a sandbox runs
  under a deadline of its own, armed by `withCallDeadline` (which also tells
  the agent the budget, so it stops waiting too) and mapped by `expiredCallError`
  to `poolCallExpiredError`: `poolAgentStartDeadline` when the
  call can start the sandbox, `poolAgentCallDeadline` otherwise. The create
  and the tree import are the only exceptions (ADR 26-12-05-248 §1). The bound
  is armed per method, so a new one starts unbounded unless it is added: an
  unbounded write shipped for teardowns (#1728) and again for updates and
  power calls (#2085), and one hung pool held reconcile slots until restart.
  A bound on a call that can start a machine must exceed what the agent does
  under that request (`machineStartTimeout` for each boot, two when the
  placement moved, and the stops and root upgrade around them): the agent
  stops a machine whose start request ends, so a shorter bound fails a slow
  start on every retry. Re-check the sum when that path gains a step.
- A server-side deadline on a call that replaces state whole (egress,
  gateways, sentinels, the secret environment) is safe only if the agent
  stops waiting at the same point: armed any other way than
  `withCallDeadline`, the agent is sent no `X-Discobox-Call-Budget-Ms`, and
  on an edge that does not carry the cancel the cut call stays queued on the
  sandbox's proxy-record lock and lands after its retry, putting back a secret the user
  unbound or egress they narrowed, with nothing to notice it (#2085).
- A server-side bound and the agent-side budget on the same call end in the
  same error, whichever fires first: the agent's 503 `call-budget-spent` is
  `errAgentBudgetSpent`, and `expiredCallError` reads it as the deadline,
  or as the caller's own end when the budget sent was the caller's shorter
  deadline. The
  agent always gives up first, so a call path that maps that answer any
  other way (a plain 500, "pool-agent request failed") settles an archive as
  failed, spends a wake, and answers a start 500. A test of a bounded call
  goes through the agent's real router at least once, since a hanging stub
  handler never applies the budget.
- The pool host console must never carry `LabelPoolAgent` (drift detection
  reconciles and deletes what does) or the pool agent's
  `discobox.sandbox.managed` label. It is not a pool runtime and not a sandbox.
- Do not gate the console on pool readiness, registration, health, or a
  provider instance being enabled. It is opened when those are false; each
  check would withhold it exactly then. For the same reason it must keep
  reaching the host through the driver's Docker client, never through the pool
  agent.
- Deliver a Docker console command's signal to its process group, never with
  `ContainerKill`: that reaches the container's main process alone, unlike a
  terminal's Ctrl-C, which reaches the foreground group, and a non-interactive
  bash waiting on a pipeline carries on past a SIGINT its children never saw
  (`bash -c 'journalctl -f | grep oom'` would ignore Ctrl-C).
- Keep console teardown in `RemovePool`, by label (`LabelPoolConsole` and
  `agentcontainers.LabelPool`), never by a name. Nothing reconciles a console container, so
  pool deletion is the only thing that removes one a command left behind (its
  server died, or its removal failed against the daemon being debugged), and
  the persistent console an earlier release kept has no other way out.
- A path that removes a pool for good — `RemovePool`, or the drift watcher's
  cleanup of a container with no pool row — goes through
  `Engine.RemovePoolRuntime`, never a bare `ContainerRemove`: an older pool's
  legacy volume is *named*, which `RemoveVolumes` leaves, and the console and
  network go with it (#32, missed on both paths).
- Do not bind a host path into a pool container for transport to the control
  plane; it goes over the control-plane channel. A pool container binds from
  the host only its state trees, the Docker socket it drives, the
  `docker.socket` mask and the operator's `hostMounts` (ADR 26-12-02-625 §2).
  Why: the server socket's directory, bound so the agent could dial it, is in
  the user's tmpfs runtime directory; after a WSL restart Docker Desktop's
  helper recreated the missing bind source as an empty root-owned directory,
  and the CLI could no longer take its launch lock there (#1544).
- Do not mount a named volume into the pool container. No daemon runs in it: the
  agent drives the hosting daemon through the bound socket, and pool state
  belongs in a `layout` tree, where `RemovePool` and the reapers can find it.
  The `/var/lib/docker` volume pools once mounted held nothing and leaked on
  every delete (#32).
- Every `ContainerRemove` of a container on the sandbox base image — a
  sandbox, a pool, its console, a snapshot build, an export, a one-shot —
  passes `RemoveVolumes`. The image's `VOLUME`s for container-runtime state
  (ADR 26-11-23-993) give each such container anonymous volumes, which a
  removal without it leaks.
- What `RemovePool` removes of the agent's containers on a shared daemon is
  found by `agentcontainers` (both identity labels exact, and a sandbox or that
  pool's snapshot build), never by the pool label alone: that label alone is
  no authority to delete, and a sibling pool's containers must stay. A
  failure there fails the delete, a connection failure included, so the
  reconciler retries it; only a dedicated daemon, which `DeleteVM` destroys,
  may be skipped unreached.
- What `RemovePool` deletes of a pool's state comes from `layout.PoolTrees`,
  never a list of its own. Only an explicit pool deletion removes them
  (identity included) and at once; the watcher's orphan path must not, since a
  row restored from a backup still needs its identity key and data (ADR 0063,
  ADR 26-10-01-876). The agent's `reapUnknownPools` keeps its own data, cache
  and proxy roots because it must never reach identity: a tree added to
  `layout.MountRoots` goes into both.
- What a pool's agent declares it takes is read again where it is used after
  `EnsurePool` (`PoolManager.GetPool`, the primary), never off the row the
  reconcile loaded: that row predates the agent `EnsurePool` just started, and
  for a new pool declares nothing. Pool-sync gated its list age on the loaded
  row, so a new pool's first sync, the one likeliest to miss a sibling, went out
  without it (#1643). The re-read is the latest report, which after an
  in-place restart may still be the old agent's; only `agentReported`
  (`resources/pools`) tells the new agent's apart, so a gate that must not
  misjudge a replaced agent uses that, not the re-read alone.
- Cite an ADR only for what it decided. A retention or reaping rule justified
  by an ADR that does not say it is a finding (#32 cited ADR 0063 for the
  removal of a pool's identity directory, which that ADR never decided).
- Do not add optional provider metadata, status, or lifecycle interfaces.
  `sandbox.Provider`, `poolruntime.RuntimeProvider`, and `dockerworker.Driver`
  state required behavior directly. Optional feature interfaces need a runtime
  product reason, not a smaller diff.
- Drivers must not implement Docker readiness polling or carry anything of a
  pool in VM user data; the engine owns readiness waits and places the
  bootstrap in the pool's box (ADR 26-10-24-953 §§2, 4).
- A readiness wait bounds every attempt by its deadline, not only the polling
  between attempts: the reconcile context never ends, and a wedged guest
  accepts a connection and never answers it (#1101). It also starts no attempt
  once the deadline has passed: one would fail only on the deadline, and the
  pool would then report `context deadline exceeded` in place of the daemon's
  own error. Anything a driver does under the acquire context, an SSH
  handshake included, must end when that context does; a hijacked Docker
  call (an attached exec, an attach) does only on the moby client the root
  `REVIEW.md` names (#1361). The start's agent wait broke this rule once
  already (ADR 26-11-17-503).
- Compare a pool container against the image the engine would launch *now*
  (`Engine.resolvePoolImage`), never against `cfg.SandboxBaseImage` directly.
  When the configured image cannot be pulled the engine may launch a
  superseded local tag; a drift check written against the configured image
  reads that as drift and removes and recreates a working pool on every
  reconcile until the registry answers. The same rule covers the console.
- A steady-state reconcile of a running pool must not grow a dependency whose
  failure reaches repair. A reconcile that fails for a pool with sandboxes
  assigned repairs it, and repair removes the working container. Something a
  running pool only *might* need — its moved bundles, a release that does not
  resolve right now — is logged and retried (`applyMovedPoolBundles`), and
  what a replacement needs is resolved before the container it replaces is
  removed. The same holds for anything a running pool's host holds that
  merely ages, such as a disco-vm driver's provisioning key: a renewal that
  fails leaves the pool on what it holds while that still works.
- Do not reintroduce VM adoption. `vz`, `wslc`, and `libkrun` all end their VMs
  with the server process (see [VM Lifetime](DESIGN.md#vm-lifetime)); a runtime
  lock, a recorded PID, or an "is that launcher still mine" check is the
  protocol ADR 0062 §9 excludes. A libkrun launcher must keep both lifetime
  mechanisms — `PR_SET_PDEATHSIG` *and* the watchdog pipe — because each covers
  what the other cannot.
- The guest image belongs to no provider. `vm-image/` is one build for every VM
  backend, pinned once in `guestimage.DefaultVMImage`. A change that a backend
  needs and the other cannot take belongs in a separate artifact with its own
  release line, as libkrun's kernel is — not in a build arg or an architecture
  branch in that Dockerfile (ADR 0101).
- A driver that resolves a guest image asks for the artifacts it boots and no
  others. Extracting a kernel this backend cannot load costs every host that
  runs it hundreds of megabytes of cache to hold something nothing reads.
- **A guest build must not disturb a working guest until it has one.** Export to
  a staging directory beside the destination and swap; never write into the
  directory a VM may be booting from, and never publish a build that exported
  nothing — the resolver skips an incomplete local build silently and boots the
  published image instead, which looks like a build that did nothing.

- A fenced explicit start refusal has its own pool problem type
  (`sandbox-start-not-authorized`); never let it fall through to the generic
  409 mapping for an already-existing sandbox. During an agent upgrade, a raw
  missing `start-admitted` route is a pool wait, while a typed runtime 404
  remains the runtime's refusal. Never fall back to sending an unfenced start.

- On pool outbound rotation, restart the agent and proxy before draining the
  build mediator. Wait for the drain before restarting BuildKit and registry;
  rewriting their environment files alone leaves running consumers on old routes.

- VM outbound bootstrap must work on the pinned guest with an empty Docker
  image store. Deliver executable code and settings through copy/exec; do not
  add a guest-image service or a new configuration protocol as a prerequisite.
  The temporary command container keeps its init process in its own root: a
  chroot in init makes later Docker exec resolve paths in the host root.

- Anything a VM host executes outside Docker lives under the engine's host
  state root (`HostStateRoot`, else `/var/lib/discobox`) — the one directory
  every VM backend guarantees writable and executable. `/run` and `/tmp` may be
  `noexec`; keep only boot-local markers, logs, overlays and private settings
  there, and read scripts with `sh` rather than executing them.

- Initial bootstrap's attempt pin spans placement and compatible-client
  discovery. First registration starts fresh recovery/readiness clocks;
  incompatible discovery explicitly leaves bootstrap work policy. A clock
  armed before a long apply is already expired when registration arrives.
- A containerd image load exposes no incremental extraction counters after
  archive transfer. Record its fixed executor deadline before waiting for
  that silent response; phase heartbeat ticks are display only.

- A tree placed in a disco-vm machine (a pool's box, `poolruntime`) goes
  through `provisioner.Place` or `provisioner.Provision`, never a bare
  `guest.CopyTo`: the archil and boxd guests' old copy, cut short, left the
  directories it found `0700` for good, and `Place` restores them after each
  copy. See `pool-agent/REVIEW.md`, "A machine's placement" (#1990).

- A fenced pool box (`BoxPlacement.Fence`, a held driver's pool machine) gets
  nothing of the pool's placed or run before `FenceBox` reads its rule set
  back: not the agent, not a unit. `poolMachine.converge` places the
  provisioning key before it calls `ProvisionBox`; a held driver issues none
  and has no provider key to deliver, so nothing lands there before the fence
  today, and a change that gives a held pool machine a key places it after the
  fence. Why: a pool listener started before the fence is reachable from the
  host and the driver's other guests (ADR 26-11-11-963 §6). The fence admits
  on its device what keeps the device's addresses (neighbor discovery, DHCP
  and DHCPv6 client replies): it loads before the network on every boot, so a
  rule that drops one costs the pool its way out after its first reboot. The fence's rule set is compared with what `nft` lists, as text: one
  rule per device (a set's elements list in no fixed order), and any change to
  it is run against the base's `nft` (`TestFenceRulesListBackFromNft`, and
  `TestFenceBoxOnALibkrunPoolMachine` on KVM). It replaces its own table
  alone, never the ruleset, which holds BuildKit's CNI rules.
- A package the sandbox base image installs from a third-party apt repository
  usually has a matching `sandbox-agent/features` install script that installs
  it on boxes running a provider's own image. A change to how one trusts that
  repository's key checks the other. The GitHub CLI's keys are pinned in both
  places: the image's `GH_APT_KEY_FINGERPRINTS` checks the downloaded keyring,
  and the cli feature ships its own copy,
  `sandbox-agent/features/cli/githubcli-archive-keyring.asc`. Both hold the
  fingerprints GitHub publishes in cli/cli `docs/install_linux.md`, and a
  change to either moves both. NodeSource's key is pinned the same way:
  `NODESOURCE_APT_KEY_FINGERPRINT` here and the node feature's
  `nodesource-repo.gpg.key`, held together by
  `TestTheSandboxBaseShipsTheNodeTheFeatureWouldInstall`. Why: the keyring is
  served beside the packages it signs, and the feature still fetched it
  unchecked after the image's copy was pinned (#1168).
- A change to the sandbox base image (`dockerworker/sandbox-image`, or the
  apt setup it runs, `scripts/ubuntu-apt`) is also
  a change to every archil machine's base, once `oci-base:pin` moves
  `discovm.DefaultOCIBase` to the release that ships it. Check it still boots
  as a VM guest under Archil: systemd started in its own PID and mount
  namespace, not as PID 1 of the guest, with `systemd`, `systemd-sysv`,
  `dbus` and `nftables` kept (ADR 26-11-16-619 §4), `sudo` too (a sandbox
  machine's wiring runs it), and no unit it masks for
  a container needed there. Why: the image is tuned for a container, and the
  Docker tests that build it never boot it as an Archil guest.
- Do not mark an error a provider's build (its factory, its driver's
  constructor) returns with `sandbox.ErrPoolNotReachable`: a build error
  reaches every resolver, and the sandbox paths read that sentinel as a pool
  coming back and wait minutes on it, instead of failing on a daemon that is
  down. Mark a service that does not answer there with
  `sandbox.ErrProviderNotReachable`, which only the provider check reads.
- Run a held phase's work under the context `sandbox.PoolProgressReporter.Hold`
  returns, never the caller's own (`_, release := Hold(...)`): a report a
  driver makes from inside it, such as the guest image fetch inside the
  engine's `starting_vm`, reaches the hold only through that context. Under
  any other, it compiles and passes every test that does not report from
  inside, while the heartbeat restates the bare phase over the fetch's byte
  counts every five seconds (#1145). A driver that refines a held phase
  reports the held phase again once its refinement is over, or the hold
  restates the refinement to the end of the held call.
- A VM-backed driver's `Close` runs on a provider rebuild (an instance's row
  changed), not only at server shutdown, and it powers VMs off in order, which
  takes seconds. Anything that publishes a replacement provider must close the
  previous one first: the replacement's driver knows no running VM and would
  boot a second guest on the same `data.raw` and `cache.raw` (#1317). For the
  same reason a closed driver must refuse to start a VM: a reconcile can still
  hold the old provider, and `Close` stops only the VMs it found.
- Every apply over a running pool's box checks
  `poolruntime.HandOverFailure` on a `ProvisionBox` failure before its own
  handling, a branch that keeps the box included (a new box has nothing
  to hand over, and fails on any error). Why: the units step's handover outcomes (a slot
  still draining, a new agent that never took over) reach the server only
  through that failure; a maker that kept the box over them and settled
  clean read a stalled takeover as success.
- A maker that asks a pool's box about its slots before an apply asks
  `poolunits` (`DrainingAfterTakeOver`, through `poolruntime.SlotDraining`),
  never reads unit states and decides itself. Why: which slot serves, which
  drains and whether a takeover happened are the units step's judgments; a
  second copy on the server drifts from it (the first draft of #2266's fix
  hard-coded the slot pairing and its own reading of `systemctl show`).
- A maker's pass that returns before `begin`, on an error the reconciler
  requeues without settling (`sandbox.ErrPoolSlotDraining`), saves the
  runtime state it changed itself (`maker.RecordHost`). Why: `begin`'s write
  of the row is what saved it before, and nothing else does; lost, every pass
  of a drain places a fresh sandbox credential and runs the driver's check
  again (#2266's probe first dropped them).
- Every failure of a command run in a pool's box with the outbound
  routing's environment is redacted with it (`pooloutbound.Resolved`): the
  apply's, the units step's (`unitsError`) and the builder restart's
  (`RestartPoolBuilder`). Why: each runs with the outbound environment,
  whose proxy credentials its stderr may echo into the pool's recorded
  error.

- A provider whose driver reports its VM `HostedHere` declares
  `PoolVMOnServerHost` in its definition, and the other way round (vz,
  libkrun, wslc). Why: they are one fact read in two places. `HostedHere`
  is what the engine learns from a running driver; the definition is what
  the pools service reads with no provider resolved, to mark the pools whose
  VM shares the server's machine with its memory (ADR 26-12-02-595 §2). A
  provider that set one alone would either restart a VM for a guest that a
  network path silenced, or have its pools miss the memory warning.
  `TestPoolVMOnServerHostIsTheHostedHereProviders` pins the set.
- A new provider type says in its definition whether its pools run on the
  server's machine (`RunsOnServerHost`) and whether they share one account
  (`SharedAccount`). Why: a person's discobox on a provider that leaves out the
  first reaches the server's network (ADR 26-12-14-049 §6).
