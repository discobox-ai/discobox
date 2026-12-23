# Projects Design

`internal/resources/projects` owns the Project resource: the ownership and
membership boundary every other resource is scoped to, and the default-project
flag the `default` alias resolves.

- `/api/projects` admits any authenticated principal. A person lists the projects
  they hold a role in. The operator, a non-user principal, and a person
  discobot asserted list every project (ADR 26-10-07-005 §2).
- Create requires the operator or a person, and set-default the operator,
  checked in the service. The creator owns the project and is its first
  `project_admin`. Every `/api/projects/{id}` route reaches this package already
  authorized: `auth.PersonAuthorizer` holds a person to their role, and
  `auth.ProjectAuthorizer` admits the operator and resolves `default` to the
  operator's default project. People are refused that alias.
- The default flag moves only to a project the operator is a member of, because
  the server finds its default project through that membership.
- A person discobot asserted (ADR 26-10-07-005 §2) is a member of what
  discobot says, so none of this writes or reads a member row for them: they
  own a project they create without becoming its member, the authorizer
  admits them to the project their assertion names, and set-default refuses
  them, since their `default` is that project and the flag is a column the
  project's other members share.
- A project is addressed by ID. Its name is the only human-facing handle, and
  is unique per owner (`idx_project_owner_name`) so clients can resolve it
  unambiguously; create and rename check it first to report a conflict rather
  than an index violation. There is no slug (ADR 0023 §5).
- `UpdateProject` edits only the project's own settings: name,
  `ArchiveRetentionSeconds` and `SandboxUpgradePolicy` (`automatic` or
  `manual`). Zero retention and an empty policy are values, not absence:
  they restore the server default, which the project then tracks (ADR 0022 §4,
  ADR 0082 §3). Membership and ownership are not editable here.
- `UpdateProject` also sets the project's egress level (`Project.Egress`,
  ADR 26-10-01-032), written by `store.SetProjectEgress` alone, and in the
  same transaction marks the proxy policy push of every discobox in the
  project through the sandbox service (`Sandboxes`), which is how the change
  reaches running ones. Pools and harness configs do the same for their own
  levels, and the project's gateways for theirs; see the sandboxes package's
  [DESIGN.md](../sandboxes/DESIGN.md#proxy-policy). A
  copy carries each copied pool's level and the level a person set on each
  harness config.
- `SetDefaultProject` moves the flag; there is no unset, since `default` is the
  CLI's `--project` default and must always resolve. The move is one
  transaction. In it the gateways service (`Gateways`) applies the server
  configuration file's gateways again (ADR 26-10-17-271 §4), and the
  providers service (`ProviderInstances`) applies its providers again (ADR
  26-12-21-261 §7), because each file's `default` entry follows the flag. A
  move whose apply fails does not happen. A provider entry under `default`
  that conflicts with what the new default project holds refuses the move
  with a 409 naming the entry. Before the move writes anything it locks the
  old and new default and every project the two applies lock
  (`ConfiguredProjectsTx`), all in ID order, the order a startup apply on
  another server takes them in.
- `DeleteProject` refuses the default project and any project still holding
  sandboxes or pools; those own runtime that has to drain through its own
  reconcilers. Once empty, `store.DeleteProject` removes the project's own
  configuration rows, including enrolled SSH keys, in one transaction. The
  store checks the default flag and remaining project references in that
  transaction. The service reports a blocker as a 409 conflict.
- `Project.HarnessChangesExplained` is deprecated. The server returns it as
  true for every project and no longer stores it. An older console therefore
  never shows its explanation of saving harness changes, a feature that no
  longer exists. `UpdateProject` accepts the field and ignores it (ADR
  26-12-18-506 §7).
- The default project itself is created by `internal/service`'s
  `InitializeDefaults`, which is startup policy: it also owns the one-time
  provider/pool installation gated on `server_state`.

## Members (`members.go`)

A `project_admin` adds, changes, and removes members by ID
([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
§4). A new member's ID is a person's, or the caller's own. The store keeps at
least one `project_admin` and keeps the operator in the default project, both
checked in one transaction that locks the project row. After a change the
service asks for a re-check of held requests and marks the proxy policy of the
project's sandboxes, because a person in a project changes which addresses its
pools reach.

## Default providers

A project a person creates gets a copy of each provider instance the operator
marked `defaultForNewProjects`, and each copy is recorded as `CopiedDefault`.
A default that cannot be copied is skipped, and the create response names it in its warnings. A
person who copies a project needs `project_admin` in the source and gets its
harnesses and their bound secrets, but no sign-in and none of its providers or pools. Addresses and
images in what they copy count as set by a person.

## Copying (`copy.go`)

Creation seeds the built-in harnesses into every project, then optionally
copies from a source project. The operator copies providers, pools, and
harnesses from any project. A person copies only harnesses, with their bound
secrets, from a project they are `project_admin` of; their providers come from
the operator's [defaults](#default-providers). A person discobot asserted
copies from the project their assertion names, and only that one. See
[ADR 0023](../../../../docs/adr/0023-projects-are-created-by-copy-and-deleted-only-when-empty.md)
for what is copied and why.

- The copy plan is resolved and authorized before the project row is written.
  `copyFromProjectId` accepts `default`, resolved here because `POST /api/projects`
  has no project path for the authorizer to resolve. Selecting pools implies
  providers: a pool binds to a provider instance in its own project.
- Provider instances and pools are created through the owning services
  (`ProviderInstances`, `Pools` — consumer-side interfaces satisfied by those
  resource packages) so create-time behavior still runs: provider config
  validation and instance resolution, pool reconcile scheduling. Built-in
  seeding goes through `HarnessConfigs.SeedBuiltIns`.
- A provider instance or pool named before names were checked can hold a
  character `services.CheckName` refuses. Its copy is named by
  `services.CopiedName`, which writes such a character as its Go escape, so the
  create accepts it, and cuts the result to the API's 200 characters. The source keeps its name.
- A disabled provider instance is copied disabled, and its pools are left
  behind: it takes no new pools, and the pool service would refuse them
  (ADR 26-11-22-507 §1).
- Harness config copies, their secrets, and the bindings on them and on the
  project are written through the store, each recorded as the system's copy. A seeded built-in takes only the
  source's name, file overrides, environment overrides, and egress level, never its bundle; a user-created config is copied
  whole. A server job moves what save-back saved into each config's file
  overrides and bound secrets. If that job has not yet reached the source
  config, the copy is made as the job would leave it (`TakeSavedData`). The
  source's saved files join the copy's file overrides, and the secrets that
  save-back saved are copied with their bindings (ADR 26-12-18-506 §3). A
  source config that is not yet split has no file override set of its own
  (`FileOverrides` is nil). Its saved files are copied unchanged, and the job
  moves them out of the copy later. Each secret is opened and re-sealed under a new ID, once per copy.
  A sign-in from a client is not copied, and neither is any binding of it.
  Two copies of one rotating refresh token would each invalidate the other on
  renewal. A copied file keeps its entries for the sign-in's variable. No box
  installs those entries while nothing binds the variable. Reads come straight from the store.

Ordering is load-bearing: providers and harnesses are database-only and roll
the project back on failure, so pools — which schedule real hosts — run last. A
pool failure leaves the project and the pools already created in place.

The seeded built-ins take their source names in one transaction before any
harness config is created: a source config may hold a renamed built-in's
original name. Each built-in that changes name takes its ID as a temporary
name first, because two of them may have swapped names. A project from before a
harness was added lacks that built-in, and may use its name for another config.
The copy keeps the source's name, and the seeded built-in gets the first free
numbered name ("Shell 2").

Harness roots are copied before variants, remapping parent IDs into the
destination project. Variant insertion reads the current destination parent's
snapshot inside `HarnessConfigsTransaction`, under the same project lock as
publication and deletion. It never copies the source parent's personal state.
