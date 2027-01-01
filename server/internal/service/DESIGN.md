# Service Design

`internal/service` aggregates API-facing resource services and owns process-level
service startup, shutdown, and default data. Resource-specific API behavior lives
in resource packages under `internal/resources`.

## Boundaries

```mermaid
flowchart LR
    server[internal/server] -->|"New(store, oidcStore, engine, Options)"| service[internal/service.Service]
    handlers[internal/handlers] -->|services.Services fields| service
    service --> registry["server/providers (built-in factories)"]
    service --> pm[sandbox.ProviderManager]
    service --> projects[resources/projects.Service]
    service --> harnessconfigs[resources/harnessconfigs.Service]
    service --> sandboxes[resources/sandboxes.Service]
    service --> pools["resources/pools.Service + ControlPlane"]
    service --> providers[resources/providers.Service]
    service --> jobs[resources/jobs.Service]
    service --> others["resources/{secrets,sshkeys,peers,oidc}.Service"]
    service --> assets[resources/assets.Service]
    service --> engine[internal/reconcile.Engine]
    service --> store[internal/store]
```

`Service` embeds one implementation of each `internal/services` contract
(`ProjectService`, `HarnessConfigService`, `SandboxService` via
`*sandboxes.Service`, `SandboxProviderInstanceService`, `PoolService`,
`JobService`, `SecretService`, `SSHKeyService`, `PeerService`, `OIDCService`).
`internal/server.NewApp` assigns the one `*Service` to every field of
`services.Services` but `Assets`, so API calls reach the resource package directly.
That one has no route a person calls — only a pool reaches it — and is not
embedded: `Assets` is `Service.Assets()`, the asset API (ADR 26-10-16-423
§13). `PoolUpgrades` (`PoolUpgradeService`) is `Service` itself, which counts
the pools its control plane's `UpgradeWatch` still waits on for the server's
health; no route reaches it (ADR 26-11-14-624).

Options carries the resolved harness bundle references from configuration to
harness seeding, including any release manifest selection, and the development
bundles, whose build-mode saves re-seed the built-ins and resolve the platform
again.

The root service should:

1. Build the `sandbox.ProviderManager`, `pools.ControlPlane`, and built-in
   provider factories, then compose the resource services around them.
2. Initialize default user/project/harness/provider/pool data.
3. Register resource reconcilers with the injected `reconcile.Engine`.
4. Start the engine, then run startup reconciliation.
5. Fan process-wide settings out to the resource types that need them
   (`SetWorkerAgentAuthManager`).

Keep these responsibilities out of `internal/service`:

- HTTP decoding/encoding and route registration.
- Raw GORM/database access.
- Provider runtime operations such as start, stop, restart, and delete.
- Long-running reconciliation loops.

## Resource Services

Resource packages expose their own service/control-plane/reconciler types:

```text
internal/resources/sandboxes.Service            (+ SandboxReconciler)
internal/resources/pools.Service
internal/resources/pools.ControlPlane           (+ PoolReconciler)
internal/resources/providers.Service
internal/resources/harnessconfigs.Service
internal/resources/jobs.Service
internal/resources/projects.Service
internal/resources/secrets.Service
internal/resources/sshkeys.Service
internal/resources/peers.Service
internal/resources/oidc.Service
internal/resources/assets.Service
```

The root `internal/service.Service` should stay a thin aggregator. It may call
stores directly for default data initialization, but API resource behavior should
belong to the resource package that owns that resource.

## Startup Lifecycle

`internal/server.NewApp` constructs the `reconcile.Engine` and passes it to
`New`; the engine does not depend on `*service.Service` or know which
reconcilers the service needs. `NewApp` then applies the setters, calls
`InitializeDefaults`, and calls `Start`.

`Service.Start(ctx)`:

1. Registers reconcilers: `sandbox` and `sandboxPower`
   (`sandboxes.Service.RegisterJobs`, with
   `Options.SandboxReconcileJobConcurrency` and
   `Options.SandboxPowerReconcileJobConcurrency`) and `pool`
   (`pools.ControlPlane.RegisterJobs`).
2. On a server that started with no other member live
   (`cluster.Member.OthersLiveAtJoin`, ADR 26-12-08-417 §4): invalidates
   previous pool health with `Store.BeginPoolHealthChecks`, before any worker
   or HTTP listener can use old readiness (pool identity and lifecycle
   survive), then fixes the pools the server's health waits on
   (`pools.UpgradeWatch.Begin`, ADR 26-11-14-624): every present pool
   registered before this start. A server joining running ones does neither:
   the pools have a control plane, and which server reconciles a pool is the
   engine's choice, so its health waits on no pool.
3. Converts every secret of the retired `exchange` type into a token secret
   sent nowhere (`secrets.Service.RetireExchangeSecrets`, ADR 26-11-12-957
   §2): its value is sealed, so this waits for the keyring rather than
   running in the database migration. Then it brings stored secrets' formats
   up to date (`Store.RefreshSecretFormats`),
   before anything mints a sentinel, and seals the credentials an older
   server kept in a provider's config in the clear
   (`Store.SealProviderCredentials`, ADR 26-10-31-694 §4), before anything
   resolves a provider. Then it upgrades each provider row of the retired
   `vm` type to its disco-vm driver's own type (`Store.MigrateVMProviders`,
   ADR 26-11-11-080 §8): after the seal, so the key it moves is sealed to
   sealed, and before the engine, whose reconciles resolve providers by
   type; the same step takes `deliverProviderKey` off every linked driver's
   row (§9). It is the one place the server reads a driver's environment
   variable. Then it checks and applies the server configuration file's
   providers (`providers.Service.PrepareConfiguredProviders` and
   `ApplyConfiguredProviders`, ADR 26-12-21-261 §7). This runs after the
   upgrade, so the apply compares the entries with current rows. It runs
   before the engine, so a pool's first reconcile in this run already sees
   its provider as the file describes it. An entry that is wrong for this
   server, such as a type it cannot build, stops the start. An entry that
   conflicts with stored providers becomes a startup warning.
   Then it starts, in the background, the job that moves what
   harness save-back saved into each config's own files and secrets
   (`harnessconfigs.Service.KeepMovingSavedHarnessData`, ADR 26-12-18-506
   §3). The job runs one pass at once. It runs another pass every minute
   while a live server below `model.ServerLevelNoSaveBack` shares the
   database, and a last pass after the last such server leaves. Then it starts the engine, whose reconciles resolve
   providers, and marks every pool for a reconcile, so each settles once in
   this run whether or not the release moved; the upgrade watch goes on it.
   It also marks `sandboxReports`, whose every pass arms the next.
   The mark (`SchedulePoolStartupPass`) cuts a failure backoff carried over
   from the last run, keeping the failure count (ADR 26-12-08-903); the
   release-move mark of every pool stays drift.
4. Starts the asset service (`assets.Service.Start`): its hourly removal by
   reference, and resolving the release's bundle references. Then pinning
   the sandboxes from before bundles (`KeepPinningUndelivered`), and the
   host memory watch (`pools.Service.WatchHostMemory`, ADR 26-12-02-595),
   which keeps every local pool VM's pool carrying whether the server's own
   machine is critically short of memory. Both end with `ctx`, or at `Stop`.
5. Runs `providers.Service.EnsureExistingSandboxProviderInstances`, resolving
   every enabled provider instance. An instance that does not resolve is
   logged and its pools marked for retry. Only a store error fails the start,
   which then stops everything it started (`Service.Stop`) before it returns.
   On a database other servers share it then runs again every third of a lease's TTL (`watchProviderInstances`), resolving each instance
   created or changed since, through another server; on SQLite it does not.

It runs once the server has stopped serving, after the cluster member drains
(`cluster.Member.Drain`): the pools' channels, whose streams the server no
longer takes, let their leases go as it drains, alongside the stop rather
than after it. `Service.Stop(ctx)` stops the
engine first, waiting for in-flight reconciles,
then every loop `Start` left running, waiting for each to return: the job that
moves saved harness data, the check of the other servers' levels, the provider
instance watch, so it builds no provider after the providers close, and the
host memory watch. The caller closes the database after `Stop`, so a loop that
ended only with `ctx` would write to a closed database. Then it stops the asset
service, waiting for every fetch and resolution in flight,
whoever started it, and the work it runs when the release moves. Then it waits
for the last loop, the pinning of sandboxes from before bundles: a pass may be
inside a resolution that only the asset service's stop ends. Then it stops the
secret service, waiting for an OAuth token renewal in flight without canceling
it (a refresh already sent has spent the stored refresh token), then shuts
down the provider manager so providers release backend resources (for example
a wslc pool VM session) deterministically.

The engine is runner infrastructure: registration, claiming, and wakeup
([`internal/reconcile/DESIGN.md`](../reconcile/DESIGN.md)). Startup
reconciliation decisions belong in the resource service because they are
application policy, not engine behavior.

## Default Data

`InitializeDefaults(ctx, userID, ...)` runs on every boot and is idempotent:

- Tells the store whether an older server shares the database
  (`checkOlderServers`), before anything else here. Only the steps of
  `database.Migrate` write before it. The check of the other servers' levels
  repeats it every `oidc.CheckInterval`
  ([store](../store/DESIGN.md#while-an-older-server-shares-the-database)).
- Upserts the local user and resolves the user's default project by membership
  and the `Default` flag, creating it with a generated ID on first boot.
- Seeds the built-in harness configs (`harnessconfigs.Service.SeedBuiltIns`).
- Applies the server configuration file's gateways
  (`gateways.Service.ApplyConfiguredGatewaysTx`, ADR 26-10-17-271), in one
  transaction, now that the project its `default` entry names exists. It is
  idempotent; a failure stops startup.
- Installs a default sandbox provider instance and a `Default` pool (set as the
  project's `DefaultPoolID`) exactly once, gated on the
  `defaults.default_sandbox_provider.installed` `server_state` row rather than on
  the records. After that they are ordinary user-owned records; deleting them is
  permanent. The provider type follows the host OS: `libkrun` on linux/amd64
  when KVM, passt and the native library are usable,
  otherwise reachable `docker` with an isolation warning; `vz` on macOS, `wslc` on
  Windows, and a disabled `unsupported` instance elsewhere. The host probe runs
  before the transaction, and a fallback warning is published only after seeding
  commits. If neither Linux driver passes its host check, initialization fails
  before writing the provider or pool and reports both failures. The libkrun
  instance records this server's Unix listener for its VM's control-plane
  forward. The installed marker skips this preflight on later boots.
  `WithoutDefaultProviderInstallation` skips this step: no provider, no pool,
  no project default and no installed marker are written, and existing ones
  are left alone, so a later boot without it installs them then. That late
  install meets a project its users have set up: the pool takes the first free
  name after `Default` (`Default 2`, …), and becomes the project's default
  pool only if it has none. The provider keeps its name unless the server
  configuration file keeps a provider of that name in the project (ADR
  26-12-21-261 §6). It then takes the first free one after it, such as
  `libkrun 2`. The install locks the project's row before it reads the
  names, as the file's apply does, so it never fails a start on a name the
  file holds.
  `internal/server` passes it when the server's `installDefaultProvider`
  setting is off — a server that drives only remote providers, such as a
  control plane in a container against a shared database.

`EnsureHarnessAvailable` delegates to `harnessconfigs`; `internal/server` calls
it after `NewApp` and refuses to serve when the default project has no harness.

## Intent Transactions

Accepted API intent is committed atomically with the reconcile engine's dirty
mark that drives it (transactional outbox).

```mermaid
sequenceDiagram
    participant Handler
    participant Resource as resource Service / ControlPlane
    participant Store as internal/store
    participant Engine as internal/reconcile.Engine
    participant Reconciler as resource Reconciler

    Handler->>Resource: create/update/delete request (via service.Service)
    Resource->>Store: transaction: generation bump + desired state + MarkDirtyTx
    Store-->>Resource: committed intent
    Resource-->>Handler: API response
    Engine->>Reconciler: Reconcile(id)
    Reconciler->>Store: load latest desired + observed state
    Reconciler->>Store: observed state, ObservedGeneration
```

Each resource package owns its intent writes; `internal/resources/jobs` only
projects the pending dirty set as API jobs
([`internal/resources/jobs/DESIGN.md`](../resources/jobs/DESIGN.md)).

## Sandbox Lifecycle Intent

Sandbox lifecycle is desired-state reconciliation over the shared
`model.ResourceLifecycle` fields: `desiredState` (existence only: `present`,
`archived`, or `deleted`), `state`, `generation`, `observedGeneration`,
`stateChangedAt`, and `errorMessage`. Power (start, stop, restart) is not
orchestrated: those are instructions forwarded to the pool agent and bump no
generation. The intent mapping, archive/purge/repair, and power rules are owned by
[`internal/resources/sandboxes/DESIGN.md`](../resources/sandboxes/DESIGN.md).

## Provider Catalog and Pool Wiring

`internal/service` composes the provider catalog and pool control plane because
it sits at the application boundary. `New` calls
`server/providers.RegisterBuiltInSandboxProviderFactories` with the provider
manager, the `pools.ControlPlane`, and the provider-facing `Options`
(development image sync, control-plane streams, the cluster member that leases
pools' channels, server defaults, wslc command).

Pool-backed providers reach the control plane only through
`pools.ControlPlane`, which implements the narrow `sandbox.PoolManager`
interface handed to provider drivers
([`internal/resources/pools/DESIGN.md`](../resources/pools/DESIGN.md)). Providers
must not depend on resource services.

## Error Mapping

Server-owned sentinels live in `internal/apperrors`. Resource packages map store
errors to API errors (`apperrors.NotFound`, see
[`internal/resources/DESIGN.md`](../resources/DESIGN.md#not-found-mapping)). Do not
leak database-specific errors or GORM errors to handlers.
