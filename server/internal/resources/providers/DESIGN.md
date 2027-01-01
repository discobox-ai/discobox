# Providers Design

`internal/resources/providers` owns provider-instance API behavior, the
provider-type catalog, the startup resolve pass, and the apply of the
providers the server configuration file names. A provider instance is
backend identity only: type, name, connection config, its credentials, a
disabled flag, who manages it (`managedBy`, the API or the configuration
file), and the last conflict the file's entry for it met (`configConflict`)
(`model.SandboxProviderInstance`). Disabled closes an instance
to new pools and nothing else (ADR 26-11-22-507): the pool service refuses a
create on it (409), and its existing pools reconcile, upgrade, take
sandboxes and delete through it as on an enabled one. An instance whose type
this server cannot build takes no new pools either, its pools take no new
sandboxes, and its pools and sandboxes delete as rows alone (ADR
26-12-03-800). Capacity, sharing policy, and
observed runtime status belong to `Pool` (`internal/resources/pools`).

## Credentials

A config field the definition types `secret` (`sandbox.ProviderConfigFieldSecret`)
holds a credential, and is sealed in the instance's own row, apart from the
rest of the config (ADR 26-10-31-694):

- **Write.** The service splits a written config by the definition's secret
  fields: they go to `encrypted_config`, which the store seals, and `config`
  keeps the rest. A field's key is a dotted path into the config
  (`driver.apiKey` is `apiKey` in the `driver` object, ADR 26-11-11-080 §2),
  sealed, kept and joined at its place. On update, a secret field the body
  leaves out keeps its sealed value, a value replaces it, and null clears it,
  but for a write that sets or changes a `Privileged` field (below). The update reads
  the row locked and writes it in one transaction. The config is validated whole,
  secret fields joined in, as create's is.
- **Read.** Every answer carries `config` without secret fields and
  `secretFields`, the names of those with a value; no value is ever returned,
  not even one still in a row's stored `config`. A row whose sealed fields do
  not open is logged and answered without `secretFields`, so it does not take
  the listing down.
- **Resolve.** `sandbox.ProviderManager` opens the sealed fields through the
  store and joins them into the config the provider's factory and
  `Initialize` decode; a provider imports nothing of the store. A secret
  field still in `config` fails the resolve and never reaches the provider.
- **Rotation** is an update: it changes the sealed fields, which are part of
  what the manager's cache is keyed on. No secret field is `Immutable`.
- **Built once.** An instance is built one resolve at a time; a concurrent
  resolve waits and takes the cached provider. Every start resolves each
  instance from the running engine and the startup pass together, and a
  second build closed the first while it was in use.
- **No project secret** is named, so no binding, request, delegation or raw
  delivery reaches a provider's credential.

## Boundaries

```mermaid
flowchart LR
    handlers[internal/handlers] --> contract[internal/services.SandboxProviderInstanceService]
    contract --> service[Service]
    projects[internal/resources/projects copy and default move] --> service
    startup[internal/service.Service.Start resolve pass and file apply] --> service
    service --> store[internal/store]
    service --> sandboxCatalog[internal/resources/sandboxes.Service]
    service --> pools[internal/resources/pools.ControlPlane]
```

- `Service` validates provider instance API requests and coordinates provider
  runtime ensure behavior. It reaches the provider registry through
  `SandboxCatalogService` (catalog plus `sandbox.ProviderManager`).
- Simple provider CRUD may call store directly.
- Create requires a type and validates it and its config with
  `ProviderManager.ValidateProviderConfig`, which refuses a type the manager
  cannot resolve (no factory and no registered provider; a definition alone
  does not count). Either refusal is a 400 before anything is written. It then
  persists and `ResolveInstance`s so the new instance's provider initializes
  immediately. A resolve that fails is the backend not coming up (the config
  already passed validation), so it answers 502 and deletes the row again, on
  a context the request's cancellation does not reach: a failed create leaves
  nothing behind. The row is written first because the provider cache is keyed
  on its ID, and resolving runs provider I/O that must not hold the write
  transaction. Create refuses such an instance while startup keeps one (below)
  because create is the one moment the caller can still be told; a persisted
  instance was already accepted. Update validates config against the stored
  type (400 on refusal) and persists name, config, and `Disabled`; type is
  immutable. Create and update refuse a name `services.CheckName` does not
  accept (400). Update, delete, and a create or rename onto a name the
  configuration file keeps are refused for a provider the file manages
  ([below](#providers-in-the-configuration-file)). Update does not re-resolve: the manager rebuilds a cached
  provider on the next resolve because the cache is keyed by what a build
  reads (`buildKey`: type, config, sealed fields, carried endpoints). A rename
  or a change of `Disabled` keeps the cached provider, since rebuilding closes
  the old one and a VM-backed provider's close powers its pools' VMs off.
- Project copy creates the copied instances through this service
  (`CreateSandboxProviderInstance`), so they get the same validation and
  resolve. It hands the create the source's config with its sealed fields
  joined in, so the copy seals them again in its own row. A project copy and a
  default provider's copy take the source's name through
  `services.CopiedName`, since a name stored before the check can hold a
  character it refuses.
- Provider instance deletion must refuse deletion (409) while pools are still
  bound to the instance: pools bind immutably at create, and sandboxes hang off
  the pools. Delete the pools first.
- For the same reason, update refuses (409, naming the fields) a config that
  changes a field the provider's definition marks `Immutable` while pools are
  bound. A field is marked for one of two reasons. A disco-vm driver's fields
  decide what made a pool's host, so after a change nothing could remove the
  old host. `stateDir` on `libkrun` and `vz`, and `storageDir` on `wslc`,
  decide where a pool's disks are, so after a change the pool would start on
  empty disks. The server has no way to move a pool's disks to another
  directory, and deleting the pool deletes them, so the refusal says what a
  delete costs instead of advising one. Fields compare by compacted JSON value at the field's path, and
  an absent field differs from a present one. Writing out the default
  directory where the field was absent is therefore refused too.
- A write (create or update) that sets or changes a field the definition
  marks `Privileged` — an endpoint the provider's secrets are sent to — is
  refused (400) unless it carries every secret field in the same body, and
  unless the new endpoint is one the server's `providerEndpoints` policy
  allows: public, over TLS, or listed by the operator (`checkPrivilegedWrite`,
  ADR 26-11-11-080 §§3–4). The catalog appends that rule
  (`sandbox.EndpointRule`) to every such field's description; it does not
  check the provider's own text, which states the field's form and, for
  disco-vm's drivers, offers no other rule (`discovm`'s test). A field left
  as it is is not checked again. A value the vm upgrade carried from the
  server's environment (`CarriedEndpoints`) is the operator's, and its mark
  goes when a write changes the field.
- The startup resolve pass (`EnsureExistingSandboxProviderInstances`), run from
  `internal/service.Service.Start` once the reconcile engine is up, resolves
  every instance in every project, disabled ones included, except one whose
  type this server cannot build (`ProviderManager.Buildable`): nothing of its
  pools exists to reach. Resolving runs the provider's
  factory and `Initialize`, and a pool-backed provider's `Initialize` schedules
  each of its pools' reconciles. An instance that does not resolve is logged
  and does not fail server start — it belongs to one project, and a stopped
  server cannot serve the API that would fix or delete it. Its pools are
  marked dirty instead, so their reconciles retry the resolve with the
  engine's backoff and carry the error. Only a store error fails the start.
  On a database other servers share, the server runs it again every third of
  a cluster lease's TTL while it runs. Each run lists every instance's
  version (id, project, type, `Revision`) in one query, and reads and
  resolves only an instance created or updated since the last one tried it: one made or changed through another
  server sharing the database. One that failed is tried again after a
  backoff (30s, doubling to 10 minutes), since its pools' reconciles, which
  retry it too, may run on another server; its pools are marked only when a
  version first fails. Resolving it is what starts this server's
  watch of its pools' control-plane channels, so a channel fails over to any
  server, and rebuilds a provider built from an older config.
- So a resolve, and `Initialize` with it, may run inside one of the
  instance's pools' own reconciles: that retry, or the first resolve after an
  update (which does not re-resolve). `Initialize` skips the mark the engine
  refuses there (`reconcile.ErrSelfMark`; that pool is already reconciling)
  and marks the rest, joining any other error. Failing on it leaves the
  provider uncached, so every later pass rebuilds it and fails the same way.
- `EnqueueProviderPools` marks every pool bound to one instance dirty through
  `pools.ControlPlane.SchedulePoolReconciliation`, a drift mark.
- An update that changes an instance's config marks every pool bound to it
  with intent, in the update's transaction
  (`pools.ControlPlane.MarkPoolTx`, each): a new credential or endpoint
  cuts the failure backoff of a pool failing on the old one. The periodic
  scan marks only as drift, so without it the fix would wait out the backoff.
- Provider status reports availability only (`sandbox.ProviderStatus`:
  available, state, message, details, from the required `Provider.Status`). It
  is per registered provider type and surfaced only in the catalog, under the
  item's `capabilities` field; the instance API returns the stored instance
  with no status. Host readiness, capacity, and convergence are pool status,
  owned by `internal/resources/pools`. Do not infer or expose sandbox
  "capabilities" from optional interface assertions; callers that need a
  feature-specific provider operation should depend on that operation
  directly.
- A check (`CheckSandboxProviderInstance`, `POST …/providers/{id}/check`,
  ADR 26-11-15-089) asks one instance whether the server reaches what its
  pools need, and makes nothing. `ProviderManager.CheckInstance` builds it
  with the joined secret and the endpoint-policy dialer a pool's resolve
  uses, and calls the required `Provider.Check`, bounded at 60s. Every
  instance, disabled or not, is checked on its cached provider, resolved as
  its pools resolve it. The
  answer is 200 `ProviderCheck`: `ok`, `unreachable` (an error wrapping
  `sandbox.ErrPoolNotReachable` or `sandbox.ErrProviderNotReachable`, or the
  bound running out) or `refused` (any other error, an instance that does
  not build included), with the error as its message. A problem response means the
  check could not run (no such instance). Nothing is stored: there is no
  health field and no background check, since an answer is true only when
  given and each check spends a call of the provider's account.

## Providers in the configuration file

`server.yaml` names providers under `projects.<handle>.providers.<name>`
([ADR 26-12-21-261](../../../../docs/adr/26-12-21-261-the-server-configuration-file-names-a-projects-providers.md)).
Each entry is a whole provider: its type, its config, `disabled`,
`defaultForNewProjects`, and a file or a `DISCOBOX_PROVIDER_SECRET_*`
variable for each secret field. A field the entry leaves out is unset on the
provider. Each row's `managed_by` column says `config` for a provider the file
keeps and `api` for every other. A partial unique index allows one
config-managed provider of a name per project.

```mermaid
flowchart TD
    start[Service.Start, after MigrateVMProviders] --> prepare[PrepareConfiguredProviders]
    prepare -- wrong entry --> stop[server does not start]
    prepare --> apply[ApplyConfiguredProviders, one transaction]
    move[SetDefaultProject transaction] --> applyTx[ApplyConfiguredProvidersTx]
    apply --> project[per project, under its row lock]
    applyTx --> project
    project --> find{find the entry's provider by name}
    find -- config-managed --> entry[apply the entry]
    find -- one API provider --> entry
    find -- several API providers --> conflict[conflict]
    find -- none --> create[create it]
    entry -- conflict --> conflict
    project --> release[providers the file stopped naming: delete, or return to the API when they have pools]
```

- `PrepareConfiguredProviders` checks every entry against this server before
  anything is written. An error names the entry and stops the start. These
  entries are errors: a type the server cannot build, a secret field written
  in `config`, a secret that is not a secret field of the type, a config the
  provider refuses, and a config field the provider does not read. The last
  check is `ValidateProviderConfig` with `strict` set: each provider's
  validator decodes its config struct with unknown fields refused. The API
  calls it with `strict` off and still ignores an unknown field.
- Prepare also checks each endpoint an entry sets against the endpoint
  policy. A check resolves the name, so it runs here and never inside the
  apply's transaction. A name that does not resolve is not a refusal: the
  policy is checked again at every dial.
- The apply finds the entry's provider by name, in this order: the
  config-managed one, then a single API-managed one, which it takes over with
  its ID, pools, and boxes. Several API-managed providers of the name are a
  conflict, since choosing one could send the key to another provider's
  pools. With no provider of the name, it creates one.
- The apply compares config values as JSON and secrets as plaintexts. When
  nothing differs it writes nothing, so a restart changes no revision and no
  other server rebuilds the provider. When the config value is the same but
  another field changes, such as on a takeover, the stored config bytes stay
  as they are. The manager's build key hashes those bytes, so new bytes
  would rebuild the provider and power off its pools' local VMs. A changed config or secret marks the
  provider's pools with intent, as an API update does.
- Taking over a provider that has pools never changes its config. If the
  entry's config differs from the stored one, or the entry leaves out a secret
  field that has a value, the apply does not take the provider over. The
  conflict message names the differing fields. A secret's value, `disabled`,
  and `defaultForNewProjects` may differ.
- These are the other conflicts: a type change or an `Immutable` field change
  on a provider with pools, and an endpoint the policy refuses. The conflict
  message names a refused endpoint's field and never its value, because the
  message is logged. A conflict
  applies none of the entry. The provider keeps its config and its key, and
  its `config_conflict` column holds the message until a start applies the
  entry. At startup a conflict is a warning. In the transaction that moves the
  default project, a conflict of an entry under `default` refuses the move
  with a 409.
- A changed type on a provider without pools replaces the provider with a
  new one.
- A provider the file stops naming is deleted when it has no pools.
  Otherwise the apply returns it to the API with its key, clears its
  `defaultForNewProjects`, and logs a warning naming its pools.
- The API reads a config-managed provider and answers `managedBy: config`.
  An update or delete of it is refused with a 409 that names `server.yaml`.
  So is a create or rename of an API-managed provider to its name in its
  project. The service makes that name check, not the store, under the
  project's row lock. The store writes whatever the server itself asks
  for, so the default provider's install can never fail a start on a name
  the file holds; the install takes the next free name instead
  ([service DESIGN](../../service/DESIGN.md#default-data)). Create and update lock the project row before the provider
  row, in the [store's lock order](../../store/REVIEW.md#lock-order). The apply
  locks every project it writes, and then their providers, before it changes
  the first. A copy made
  for a new project is API-managed.

## Defaults for new projects

Writing a provider instance is the operator's, because a provider can name the
server's Docker daemon or its files ([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
§§5, 6). `defaultForNewProjects` marks an instance that each project a person
creates gets a copy of. Marking one that runs on the server's machine, or one
whose copies share an account (`boxd`, `archil`), is allowed and returns a
warning saying what it trusts everyone who signs in with.
