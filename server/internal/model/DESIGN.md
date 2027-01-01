# Model Design

This package contains the server-owned persistence model. The Go structs carry
GORM persistence tags plus JSON, `doc`, and `enum` tags; the API layer converts
them to the generated contract types by JSON round-trip (`services.Convert`).
Public REST API schema types live under the root `api/model` package.

A sandbox records source delivery outside its manifest: `SourceDeliveries` is
an additive nullable JSON column keyed by source slug, and `SourceDeliveredAt`
records completion of the last source. Earlier sandboxes retain their existing
completion timestamp and require no backfill (ADR 26-10-23-948).

## Core Entities

| Entity | Description |
| --- | --- |
| `User` | Authenticated person. Owns projects and creates sandboxes. |
| `Project` | Group for sandboxes, provider configuration, harness configuration, and pools. Carries the `default` project flag, default pool/harness config, archive retention, sandbox upgrade policy, and its egress level (ADR 26-10-01-032). |
| `ProjectMember` | Grants a user a role on a project: `project_view`, `project_member`, or `project_admin` (ADR 26-12-14-049 §2). |
| `ServerState` | Generic key/value state for server preferences and one-time initialization flags. |
| `Sandbox` | Main managed runtime/session resource. Belongs to a project and pool; embeds its spec as `SandboxManifest` (harness config, image, source, user, and the skills it was created with, content and all; reads return only their names, from `SkillNames` beside the manifest, which the insert writes and listings read instead of loading the skills; and `SkillsSources`, the directories of its skills sources in the order a later one wins in, each naming a `SourceCodeReferences` key whose `GitSource.Purpose` is `skills`, a list because the references are a map, ADR 26-10-14-294; and `Features`, the repository's features as its client read them from `.discobox/settings.json`, each on or off, carried into the bootstrap so the box provisions every one not turned off, omitted when empty so no older sandbox's fingerprint moves, ADR 26-10-16-423 §§4, 11; and its size, `CPUVCPUs` and `MemoryBytes`, resolved at create from its own and its pool's default and fixed from then, omitted when zero so no older sandbox's fingerprint moves, in columns `size_cpu_vcpus` and `size_memory_bytes`, apart from the request columns ADR 0029 retired, ADR 26-11-23-445 §2) and carries its platform (its pool's, set when it is placed, immutable, outside the manifest so it moves no fingerprint), observed runtime state, the facts the server acts on from its agent's last status (`AgentFacts`, a `SandboxAgentFacts`), its own egress level (outside the manifest, so a change rebuilds nothing; ADR 26-10-01-032), and `DiscoboxAPI`, whether it may call the discobox API (ADR 26-10-27-880 §9). |
| `SandboxAgentReport`, `SandboxResourceReport`, `SandboxStateWatermark` | What a sandbox's pool agent last reported, one row per sandbox in each: the agent's status, reduced to what is acted on or listed (`pkg/agentreport`), its resource use, and which state report was last accepted. `SandboxReports` holds the three. They are apart from `Sandbox` so that a report that changes nothing leaves the sandbox's row alone, and so that only code that serves a sandbox loads them ([ADR 26-12-31-025](../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)). `SandboxReportColumns` is the `sandboxes` columns that held them before, which servers of an older release still use. |
| `HarnessConfig` | Project-scoped harness runtime configuration selected by sandboxes. Records its bundle and the manifest composed from it — never a platform or an image kind, which are its pool's (ADR 26-11-01-122) — the egress hosts the bundle declares, its presentation (`harness.Presentation` embedded as the `presentation_*` columns: description, vendor, icon, accent color, homepage; ADR 26-11-19-641), and the egress level a person set (ADR 26-10-01-032). The included harnesses are seeded as `builtIn` configs; every config can run (ADR 26-11-02-152 §1), and the file overrides a person sets (`FileOverrides`) replace its bundle's files at the same path. `Credentials` holds the bundle's credential declaration (`harnesscred.Declaration`). The server sends `Credentials` to the pool and never returns it from the API. `SavedSaveBack`, `SavedFiles`, and `SavedSecretIDs` read the columns that save-back wrote. Only `store.UpdateHarnessConfigSavedData` writes those columns. `TakeSavedData` moves the saved files into `FileOverrides`, moves save-back's credential declaration into `Credentials`, and empties the list of saved secrets. Until a config's saved data is moved, `CredentialDeclaration` reads save-back's declaration, and a box still receives `SavedFiles` over `Files` (ADR 26-12-18-506 §3). `PersonSet` records that a person named its bundle, which is then fetched only as a person's addresses are (ADR 26-12-14-049 §5). |
| `SandboxProviderInstance` | Project-scoped backend identity: provider type, credentials, and connection config. Capacity and sharing policy live on `Pool`. The operator's `DefaultForNewProjects` provider is copied into each project a person creates, and the copy is `CopiedDefault`. `managed_by` is `config` for one the server configuration file keeps (ADR 26-12-21-261), and `api` for the API's. The partial unique index `idx_provider_config_name` allows one config-managed provider of a name per project. `config_conflict` holds why the file's entry for it was not applied, and its write leaves `revision` alone, since what the provider resolves to did not change. |
| `Pool` | User-visible sharing boundary sandboxes are scheduled into, and its own runtime host (ADR-0006). Embeds its spec as `PoolManifest` (name, immutable provider instance, the pool's size: CPU, memory, storage — CPU and memory size its VM on a provider that sizes one VM per pool, and are each sandbox's default size on any other that acts on them, ADR 26-11-23-445 §3 — and the immutable OS its sandboxes run, `SandboxOS`, empty on a pool from before pools named one; ADR 26-11-11-963 §1; and its own machine's size, `PoolMachineCPUVCPUs` and `PoolMachineMemoryBytes`, on a provider that runs each pool in a machine of its own, no sandbox's, ADR 26-11-23-445 §8, each unset field taking the pool's CPU or memory, `AskedPoolMachineSize`, ADR 26-11-29-024 §1); carries `PoolMachineSize`, the size its provider made that machine at, written beside `HostCredential`, and on its read alone `PoolMachineAskedSize`, the resolved size, never stored, so a size asked since shows as waiting; the runtime lifecycle, the one platform its agent declares it hosts — held to `SandboxOS` when the pool names one, a declaration of another OS not recorded — agent identity and public key, `ready`/`schedulable`/`degraded` flags, reported capacity, image staging, resources, heartbeat, its egress level (ADR 26-10-01-032), and `HostMemoryPressure`, the server's own machine critically short of memory on a pool whose provider runs its VM there, written by the server's host memory watch alone (ADR 26-12-02-595 §2). `PersonSetProxy` records that a person set its outbound proxy, which its pool then reaches only if the address is public or allowed. Sandboxes in one pool share a cache, the pool's CPU and memory, and a kernel/host, each limited to its own size where it has one. |
| `Secret` | Project-scoped encrypted credential (`token`, `oauth` or `ssh-key`), and its `Routes`: where it may be sent; routes only allow (ADR 26-10-27-880, ADR 26-12-08-015), and a route naming no host is the refusal a retired blocked route became. `PersonSet` records that a person set where its value renews. `SecretRoute` is `secretroute.Route`, stored as that package encodes it (hosts, methods, paths, a GraphQL, MCP or SSH block); `NormalizeRoutes` is the one write-side reading of a list. |
| `SecretBinding` | The authorization (ADR 26-10-27-880 §1): a secret bound on a sandbox, harness config or project, for `use` in a variable, to `delegate`, or both, with routes that narrow the secret's, an expiry, and the delegate binding it was handed on under (`ParentID`). An addition (`Adds`, ADR 26-11-03-329) is a use on a sandbox, by sentinel, with or without expiry (ADR 26-11-04-270), that stacks on the plain binding of its variable. A use of an SSH key by sentinel is an SSH identity (`SSHIdentity`, ADR 26-12-12-398 §4), which delivers no variable. A use fills a slot (`UseSlot`): its variable, or an SSH identity's key. One plain use binding per target and slot beside any number of additions, one delegate binding per target and secret. |
| `SecretBindingEvent` | Append-only history of a binding: created, updated, deleted or expired, by whom and why, with a snapshot (§6). |
| `SecretRequest` | An agent's ask for a credential, through the agent credentials protocol: name, variable and lifetime, and its parts (ADR 26-11-02-022), `Use` and `Delegate`, each a `SecretRequestPart` with its resolved routes, the policies it was asked by (display only), its outcome and the binding approving it made or replaced, and for the use part whether it asked to add (`Add`) and how it was granted (`ApprovedAs`, ADR 26-11-03-329 §4); answered once, by a person or the requester's creator (`DecidedBy`, `DecidedAt`), a denial with the answerer's `Message` to the box, if any (`DenialMessage` checks it). `HostTrustRequest`, `AdoptionRequest` and `APIAccessRequest` record the same three. |
| `SecretRefreshRequest` | An ask for a new value of a token (ADR 26-09-25-122 §4): one open per secret, answered or dismissed. |
| `SandboxSecret` | A sandbox's sentinel for one slot (a variable, or an SSH identity's key, `SSHIdentity`), materialized from the binding that delivers it there (`BindingID`); injected into its sandbox and registered with its proxy with that binding's grant and one for each addition stacking on it (ADR 26-11-03-329 §3). |
| `SSHKey` | Project-scoped public key authorizing SSH to the project's sandboxes (ADR 0024). |
| `ProjectGateway` | A gateway every discobox of the project is routed through by its pool's proxy (ADR 26-10-16-470): addressed by `name`, its `match` unique in the project, stored as `gateway.Normalize` writes it. A header value from the server's environment is stored as the variable's name, never its value. `managed_by` is `config` for one the server configuration file keeps (ADR 26-10-17-271), which alone may take a value from the environment, and `api` for the API's. |
| `ProjectSkillsSource` | One skills repository (`url`, `ref`, `directory`) every discobox of the project is created with, in the order added. The creating client copies the list into its create request; the server never adds it to one (ADR 26-10-14-894). |
| `Peer` | Machine permitted to connect to this server, keyed by peer ID (ADR 0095). Not project-scoped. |
| `SandboxEvent` | One change of a sandbox's state on the project's event stream (ADR 26-10-29-316): its `Seq`, the stream's ID, in commit order; its type; and its data, a `SandboxEventData` snapshot of the sandbox's listing fields, existence, power and program state, its last out-of-memory kill (`Sandbox.LastOOMKill`, ADR 26-12-01-242 §3), and what raises a console band on it: its pending approvals and the refusals shown on it (ADR 26-12-02-358). Written by the store with the change; the sandbox's latest (`SandboxLatestEvent`) is kept while the sandbox exists, the rest for 24 hours. |
| `SandboxEventLog` | The event stream's one row: `Head`, the last `Seq` handed out, whose row lock orders the events, and `PrunedThrough`, the highest retention removed. |
| `SandboxLatestEvent` | The `Seq` of a sandbox's latest event, one row per sandbox, with no foreign key (ADR 27-01-01-848 §1). `Sandbox.EventSeq` is the same number as a server before `ServerLevelLockOrder` keeps it; the larger of the two is the latest. |
| `Job` | Non-persisted, read-only API view of a pending reconcile mark. |

## JSON Columns

A JSON document kept verbatim — an agent's status, a provider's config, a
pool's resources, an event's payload — is a `RawJSON` field on a `text`
column. It encodes as the document itself, like `json.RawMessage`, so the API's
JSON round-trip carries it unchanged, and it scans from the string Postgres's
driver hands over as well as the bytes SQLite's does.

## Persistence Scope

Discobox uses one application database/schema. `model.AllModels()` is the single
migration source for persistent application tables; `server/internal/database`
runs `AutoMigrate` over it plus explicit pre/post migration steps. The reconcile
engine migrates its own `reconcile_dirty` table (`server/internal/reconcile`).

Project-owned resources include `project_id` and should use project boundaries
for uniqueness whenever values are only unique within a project. User-owned rows
include `user_id`. Do not add cross-database routing fields.

## Enums

String-typed state fields use package consts plus a registry slice
(`PoolStates`, `SandboxStates`, `SandboxRuntimeStates`, `GitSourceDeliveries`, `GitSourcePurposes`,
`SandboxUpgradePolicies`, `SandboxDesiredStates`, `PoolDesiredStates`). Field
`enum:"..."` tags and the slices must match `api/openapi/server.yaml`;
`enum_contract_test.go` and `enumsync_test.go` enforce it. An empty value that
means "unset" (runtime state not yet observed, upgrade policy = server default)
is deliberately absent from its slice.

## Deletes

**Deletes are real. No model carries `gorm.DeletedAt`.** Deleting a row removes
it, so "deleted" needs no qualifier: a query cannot forget to exclude tombstones,
and a raw SQL or debug query sees the same state the application does.

Do not add `gorm.DeletedAt`, ad-hoc `deleted` booleans, or nullable deletion
timestamps. A tombstone still occupies every unique index its table has, so it
silently makes the deleted thing unrecreatable — deleting a secret would burn its
name, deleting a pool its name, deleting a project its name, deleting a user
their email address. Recreating any of them fails with a constraint error rather
than doing the obvious thing.

Nothing keeps the deleted row either. A sandbox's deletion is an event on
its project's stream (`SandboxEvent`, ADR 26-10-29-316), kept for a day so a
client that reconnects hears of it; that is the stream's contract, not an audit
trail. An audit trail is a feature with its own requirements — what is worth
keeping, and for how long — and belongs to whoever asks for one (ADR 0081). Nothing in the system offers
undelete, and reviving a row is not a feature to add by leaving tombstones lying
around: it is a restore path that should be explicit if it is ever wanted.

See ADR 0010.

## Shared Lifecycle Shape

Orchestrated resources embed `ResourceLifecycle` (`lifecycle.go`): `Sandbox`
and `Pool`. Only `generation`/`observedGeneration` are the orchestration
contract; the rest belong to the resource's reconciler and the API (ADR 0017).

Lifecycle fields:

- `desiredState`: requested existence — `present`, `archived` (sandbox only,
  ADR 0022), or `deleted`. Power state is never requested.
- `state`: observed existence state, written only by the resource's reconciler.
- `generation`: latest accepted intent.
- `observedGeneration`: latest generation the reconciler finished acting on.
- `stateChangedAt`: stamped by `SetState` only on an actual change; anchors
  state timeouts.
- `errorMessage`: failure for the observed generation; cleared by `RecordIntent`.

Helpers: `SetState`, `RecordIntent`, `IncrementGeneration`, `Converged`,
`RecordFailure(state, message)` (the caller picks the failure state), and
`SetDefaults`.

Specs are embedded anonymously and stay flat (ADR 0017 §11): `SandboxManifest`
holds exactly the fields whose change requires a container rebuild, and
`SandboxManifest.Fingerprint()` is the drift check; `PoolManifest` holds the
pool host spec. The fingerprint still hashes the retired harness mode, `run`,
at its old position (`fingerprintedManifest`): it is recorded on containers
that outlive the field, and dropping it from the hash would rebuild every one
(ADR 26-11-02-152 §2).

A sandbox's power state is a separate axis (ADR 0034): `runtimeState`
(`starting`/`running`/`stopping`/`stopped`/`suspended`, empty = not observed) is written
only by pool-agent reports through `Store.ApplySandboxStateReports`.
`SandboxIsLive` answers "is anything relying on this container" across both
axes.

## Relationship Sketch

```mermaid
erDiagram
    USER ||--o{ PROJECT : owns
    USER ||--o{ PROJECT_MEMBER : joins
    USER ||--o{ SANDBOX : creates

    PROJECT ||--o{ PROJECT_MEMBER : grants
    PROJECT ||--o{ SANDBOX : contains
    PROJECT ||--o{ SANDBOX_PROVIDER_INSTANCE : configures
    PROJECT ||--o{ POOL : contains
    PROJECT ||--o{ HARNESS_CONFIG : configures
    PROJECT ||--o{ SECRET : stores
    PROJECT ||--o{ SECRET_REQUEST : queues
    PROJECT ||--o{ SSH_KEY : authorizes
    PROJECT ||--o| POOL : default_pool
    PROJECT ||--o| HARNESS_CONFIG : default_harness

    HARNESS_CONFIG ||--o{ SANDBOX : runs
    HARNESS_CONFIG ||--o{ SECRET_BINDING : binds
    SANDBOX_PROVIDER_INSTANCE ||--o{ POOL : backs
    POOL ||--o{ SANDBOX : schedules

    SECRET ||--o{ SECRET_BINDING : authorizes
    SECRET ||--o{ SANDBOX_SECRET : fills
    SECRET_BINDING ||--o{ SECRET_BINDING : parent_of
    SECRET_BINDING ||--o{ SECRET_BINDING_EVENT : records
    SECRET_BINDING ||--o{ SANDBOX_SECRET : delivers
    SECRET_REQUEST }o--o| SECRET_BINDING : approved_by
    SECRET ||--o{ SECRET_REFRESH_REQUEST : renews
    SANDBOX ||--o{ SECRET_BINDING : binds
    SANDBOX ||--o{ SANDBOX_SECRET : holds

    USER {
        string id
        string email
        string provider
        string subject
    }

    PROJECT {
        string id
        string owner_user_id
        string name
        bool default_project
        string default_pool_id
        string default_harness_config_id
    }

    SERVER_STATE {
        string key
        json value
    }

    PEER {
        string id
        string name
    }

    SANDBOX {
        string id
        string project_id
        string name
        string created_by_user_id
        string pool_id
        string platform
        string harness_config_id
        json source
        json source_code_references
        string runtime_state
    }

    HARNESS_CONFIG {
        string id
        string project_id
        string slug
        string name
        bool built_in
        string bundle
        string bundle_digest
        string run_command
        string relaunch_command
        json files
        json secrets
    }

    SANDBOX_PROVIDER_INSTANCE {
        string id
        string project_id
        string type
        string name
        json config
        bytes encrypted_config
    }

    POOL {
        string id
        string project_id
        string name
        string provider_instance_id
        float cpu_vcpus
        int memory_bytes
        int storage_bytes
        string sandbox_os
        string platform
        bool ready
        bool schedulable
        json healthConditions
        bool degraded
    }


    SECRET {
        string id
        string project_id
        string name
        string type
        string host
        bytes encrypted_value
    }
```

Auth flows are documented in
[`server/internal/auth/DESIGN.md`](../auth/DESIGN.md).
Database resolution and migration are documented in
[`server/internal/database/DESIGN.md`](../database/DESIGN.md).

## Pool Scheduling Status

The pool agent reports three scheduling-relevant booleans directly on the pool
row:

- `ready`: the pool host/runtime is healthy.
- `schedulable`: the pool is willing to accept new sandbox work. The agent
  derives it from its health conditions; the server never does.
- `degraded`: the pool is failing and should be used only as fallback
  capacity. Stored and served; placement does not read it. The agent sets
  it, with `schedulable` false, when its host can't write its disk.

Beside them it reports `healthConditions`
([ADR 26-11-26-003](../../../docs/adr/26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)):
one typed condition per thing it checks of its own host, each with its own
`status`, `message` and `since` (`pkg/poolhealth`). Each kind of state is a
condition of its own: `disk` `low` is a hold (the host is healthy, and takes no new
box until space is freed), and `host` `failed` is a failure (the host can't
write its disk, and the reconciler repairs it,
[ADR 26-12-01-798](../../../docs/adr/26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
§5, through `Pool.HostFailure`), and `gitCache` `impaired` is an impairment
(the pool's Git cache keeps failing to pack, which is reported, and neither
holds the pool nor sets `degraded`;
[ADR 26-12-10-928](../../../docs/adr/26-12-10-928-a-git-cache-that-cannot-pack-recovers-its-stale-lock-and-reports-the-pool-impaired.md)).
`Pool.HostFailure` is also the server's
own record of in-place applies that failed on the host's filesystem
(`Pool.ApplyFailure` with a `HostSince`), when the agent reports no failed host
([ADR 26-12-08-241](../../../docs/adr/26-12-08-241-a-pool-whose-in-place-apply-keeps-failing-is-recorded-and-one-failing-on-its-host-is-repaired.md)
§4).

The agent also reports `available*` capacity and an opaque `conditions` JSON
blob for display and diagnostics. The control plane also reads the edge
credential verdict.

- `conditions.sandboxEdge` (`{status: accepted, expires}`, or
  `{status: refused, expires, since, reason}`, `Pool.SandboxEdgeRefusal`):
  what the agent's probe of its edge made of the credential its sandboxes
  are handed, named by its expiry and never its token. A refusal marks the
  pool for a reconcile, which places a new credential
  ([discovm](../../providers/discovm/DESIGN.md),
  [ADR 26-12-01-339](../../../docs/adr/26-12-01-339-a-pool-probes-its-edge-with-its-sandboxes-credential-and-a-refusal-is-renewed-and-shown.md)
  §4).

It never decides placement from resource figures it is sent. A pool (or box)
that observes a condition that should stop work judges it itself and pushes
back with a typed signal, which the control plane obeys: the agent's
`schedulable: false`, which keeps the pool out of placement, and the health
conditions that say why. A create on a ready pool in service that isn't
schedulable fails at once with the messages of its conditions that aren't
ok. Placement is a gate, not a search (`Store.SchedulablePoolForSandbox`):
the sandbox's pool must be unrevoked, desired `present`, currently healthy,
and schedulable (`Pool.TakesSandboxes`, which the pool capacity metrics also
use). `Pool.Health` derives health from `StatusReportedAt` and the
startup epoch `HealthCheckStartedAt`; `IsReady` is the shared runtime gate.
The nullable timestamps are additive schema changes and preserve old observations.
`ReconciledAt` separately dates the last settled runtime attempt, so a startup
wait can distinguish a previous-run error from a new failure without using
telemetry's `UpdatedAt`.
`services.PoolToAPI` masks stale flags, and the health conditions of a pool
not ready and in service, without altering the stored report.
See [pool health](../resources/pools/DESIGN.md#health-is-independent-of-runtime-reconciliation). No capacity is gated; sandboxes share the pool's CPU, memory,
and storage with no per-sandbox reservation (ADR 0029 §2): a sandbox's size
is a limit its pool applies, never a reservation (ADR 26-11-23-445 §7). Pending/registering runtimes remain gated during image
preload; fresh health may override an old offline verdict. Image preload
progress uses `ProvisionProgress`.

## Pool Deletion

Pool rows are stateful runtime records. A pool must not be deleted or have its
runtime removed while any sandbox row still has `pool_id` pointing at it; the
pool reconciler records `state=failed` with an error instead. Failed active
reconciliation marks a never-created pool `failed` and a created pool
`offline` only when its heartbeat is stale; otherwise it records `errorMessage`
and keeps the state. It never converts the pool to deleted.

Pool delete is intent-based: `desiredState=deleted` is recorded while `state`
stays put until runtime cleanup succeeds. Only successful cleanup may set
`state=deleted`, revoke the pool, clear runtime
state, and delete the row.

Pool repair is not delete. Repair is an in-place recovery operation that
replaces the runtime under the same pool identity and must preserve the pool
row and pool-local state (its bind-mounted state trees).

`Sandbox.PendingHarnessChange` is a durable proposal, separate from its effective
manifest until its pool reserves the stopped runtime. Its indexed
`PendingHarnessConfigID` foreign key keeps that target from being deleted. `HarnessChangeID` fences
its replacement at the pool; `HarnessChangeError` records a refused proposal.
These internal fields are outside the manifest fingerprint and public JSON.
A sandbox's sentinels are its effective use bindings (`SandboxSecret.BindingID`
names the one delivering each): per slot its own binding wins over its
harness config's, then the harness configs attached to it
(`Sandbox.AttachedHarnessConfigIDs`), then the project's. A harness change
re-resolves: the new config's bindings apply where the sandbox binds nothing
itself.

`Sandbox.ParentSandboxID` is current, one-level authority; `CreatedBySandboxID`
is immutable creation history. Neither belongs in the manifest fingerprint.
`AdoptionRequest` is the person's decision record, kept after sandbox purge,
and denied by `system` if still open when either sandbox is archived or deleted;
its current parent, display names and read-only warning are unmigrated read fields.

`Sandbox.DisplayState` projects a running agent whose reported provisioning is
not ready as `starting`, or `error` when blocking preparation failed. Runtime
power state remains the pool observation. Async work after readiness does not
hold back `running`, and provisioning never overrides a stopped box. Clients
without a provision report retain the lifecycle/runtime projection.

`Secret.RouteConstraints` stores independent lists that all must allow beside
`Routes`. A NULL outer list adds no restriction; an empty inner list denies
every destination. Harness policy changes only append normalized unique lists
(ADR 26-11-04-772), preserving historical denials. The column is additive and
API reads expose it as `routeConstraints`.

Successful explicit suspends have `SandboxSuspendReceipt` rows keyed by
sandbox and request ID. They deduplicate successful-freeze completion across
lost callback responses and multiple server instances. They are deleted at
sandbox purge and carry no desired power state.

`HarnessConfig.ExtendsID` names an optional standalone parent in the same
project. `InheritBundle` copies only bundle-derived metadata into a materialized
snapshot, preserving the child's identity, personal files, egress and account.
The nullable indexed column is added in place by AutoMigrate; old rows remain
standalone and keep their pins and personal state.

`SecretRequestPart.ApprovedScope` and its JSON-serialized `Grant` retain the
approval's restriction and independent source route lists, secret revision,
parent, expiry, delivery and mode after a binding changes or disappears. The
original requested routes/policies stay intact. Old approved parts carry
`legacy-unknown`; pending parts have no decision scope.

`SecretGrantReceipt` is a JSON decision snapshot on a handed-on binding and its
approved request part: stable actor, effective routes and lifetime, with no
credential material. Nullable additive columns preserve existing records.

## API access consent

`APIAccessRequest` retains requester, reason, status, deciding person and time
after sandbox purge; one still open when its sandbox is archived or deleted is
denied by `system`. It is a separate consent record; the current permission
remains `Sandbox.DiscoboxAPI`. Adding its table through `AllModels` preserves
existing sandboxes and their settings without a backfill.

## Pool outbound intent

A pool's sealed `proxy_intent` and its bootstrap-origin flag are desired intent
in `PoolManifest`, independently of sandbox egress policy. Applied outbound
revision, restart-required and probes are reconciler observations. The resolved
value and redacted response projection are non-persisted fields on `Pool`;
private runtime material is always excluded from JSON.

## Initial pool bootstrap evidence

`Pool.Bootstrap` is an additive nullable JSON column. New pending pools record
an attempt and generation before dispatch (`NewPoolBootstrap`); existing rows
are not backfilled. `PoolBootstrap` retains per-operation counter high-water
marks, fixed deadlines, first-registration deadline and the attempt's failure
(with when it was recorded) independently of display stamps. A failure ends the
attempt, not the pool: `Next` builds the attempt that replaces an ended one,
owing a runtime repair (`Repair`, cleared by `Repaired` evidence) and counting
the failed attempts before it (`Failed`) for pacing (ADR 26-11-09-593).
`Waiting` is what the attempt's last pass waited on rather than failed with
(an error marked `sandbox.ErrPoolNotReachable`): display, not work evidence.
`Waiting` evidence is taken even past the budget and renews nothing;
progress or `WaitEnded` evidence (a pass that waited on nothing) clears it;
and `Expired` names it, `… (last waiting on: …)` (ADR 26-11-15-089 §5).
First registration permanently ends eligibility. `BootstrapWait` pins a caller
to its admitted attempt and applies the same evidence policy at every gate
(ADR 26-11-07-306). Whole-row lifecycle and manifest writers omit this column.

A recorded reconcile failure on a desired-present, running sandbox retains its
stored failure but displays running, qualified by the same blocking provisioning
rule (ADR 26-11-07-519). Repair-in-flight still wins; archive/delete intent and
non-running power never earn this exception. Events carry optional `errorMessage`
as part of their whole snapshot; its absence clears a previous warning.

## Secret value generations

`Secret.ValueWritten` advances the value timestamp by at least one persisted
microsecond from `ValueWrittenAt` (including legacy rows using `CreatedAt`).
A repeated or backwards clock must still change `ValueGeneration`, so a
replacement invalidates cached values and older rejection reports. The value's
explicit expiry is kept as supplied; renewals in place do not call this method.
`ValueGeneration` names the secret beside the stamp (ADR 26-11-19-927 §5), so
a sentinel repointed to another secret always delivers another generation.

`VerifiedBundle` holds successful whiteout checks keyed by immutable image digest, shared across projects and server restarts. It is internal cache state, not an API resource.
