# 26-12-21-261 — The server configuration file names a project's providers

- **Status**: Accepted
- **Date**: 2026-12-21
  Accepted by merging [#2708](https://github.com/discobox-ai/discobox/pull/2708), 2026-12-21
- **Issue**: [#2701](https://github.com/discobox-ai/discobox/issues/2701)
- **Relates to**: [26-10-17-271](26-10-17-271-the-server-configuration-file-names-project-gateways.md),
  whose `projects` map this extends, and whose deferred "other project
  settings in the file" this takes up for providers;
  [26-10-31-694](26-10-31-694-a-providers-credentials-are-sealed-in-its-row-and-never-returned.md),
  whose sealing it keeps, and whose §6 refusal of environment references in a
  provider's stored config still stands;
  [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
  §§3 to 5, whose endpoint and immutable field rules it applies to the file;
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §5, under which only the operator writes providers.
- **Decided by the issue's sponsor** (thedadams, 2026-12-21, on
  [#2708](https://github.com/discobox-ai/discobox/pull/2708)): an entry that
  would change the config of a provider it takes over is not applied while that
  provider has pools (§3), and a conflict refuses a change of the default
  project (§7).

## Context

An operator can add a provider only after the server is running, with
`discobox admin provider create` or the API. A deployment that nobody sets up
by hand needs a script that waits for the server, looks for the provider,
creates it or updates it, and passes it its key. The server cannot report that
a provider has changed since, because nothing told it what the provider should
be.

`server.yaml` already does this job for gateways. The operator writes a
project's gateways under `projects.<handle>.gateways`, and the server creates,
replaces, and deletes them at startup. Providers differ from gateways in these
ways:

- **A provider's name is not unique.** `sandbox_provider_instances` has no
  unique index on the name, and create does not check it. A script that runs
  create twice makes two providers.
- **Pools belong to a provider's row.** A pool stores the provider's ID and
  can never change it. The API refuses to delete a provider that has pools
  (`DeleteSandboxProviderInstance` in
  `server/internal/resources/providers/service.go`). It also refuses to change
  a field marked `Immutable` while there are pools (`refuseImmutableChange`).
  Every field of a disco-vm driver, such as boxd's region, is `Immutable`.
- **A write to the row has a cost.** The server rebuilds a provider when its
  stored bytes change (`buildKey` in `server/internal/sandbox/manager.go`).
  Sealing the same key again produces different bytes. Closing the old provider
  powers off its pools' machines when they are VMs on the server's host.
- **A provider holds a credential.** ADR 26-10-31-694 seals it in the row and
  never returns it.

## Decision

**`server.yaml` names providers under `projects.<handle>.providers`. At startup
the server makes each one match the file, finding its row by name, and seals
its secrets in that row. It never deletes a provider that has pools. The API
refuses to change a provider that the file names.**

### 1. Shape

```yaml
projects:
  default:
    providers:
      boxd:
        type: boxd
        config:
          driver:
            region: nyc
        secrets:
          driver.apiKey:
            valueFrom: {file: /run/secrets/boxd-api-key}
```

- The key (`boxd`) is the provider's name. It follows the API's rules for a
  provider name.
- `type` and `config` are the API's fields of the same names. `disabled` and
  `defaultForNewProjects` may also be set, and are `false` when left out.
- `secrets` maps the key of a secret field to where its value is read from
  (§2). The keys are the ones `--secret` takes.
- The project handles are those of ADR 26-10-17-271 §2: `default`, or a
  project ID. That ADR's rules for a project that does not exist, and for a
  default project also named by its ID, apply to providers too.
- `providers` has no environment variable, as `gateways` has none.

An entry is the whole provider. A field it leaves out is unset on the provider,
even if an earlier write set it. This includes secret fields, which an API
update would keep. A sealed key that the file does not name therefore cannot be
sent to an endpoint that the file does name.

The server refuses to start, and names the entry, when it can tell the entry is
wrong without looking at stored providers or the network:

- the type is one this server cannot build;
- the config does not pass the provider's own validation;
- the config has a field the provider does not read. The API ignores an unknown
  field, but a misspelling in this file must be an error
  ([ADR 0096](0096-the-server-reads-one-schema-checked-configuration-file.md)
  §3);
- a secret cannot be read (§2).

How the server learns which fields a provider reads is left to the
implementation. The catalog's `ConfigFields` is not a complete list today: the
Docker provider reads `hostMounts`, which its catalog entry omits.

### 2. A secret is read from a file or an environment variable, and sealed

- `valueFrom` takes exactly one of `file`, a path on the server's machine, or
  `env`, a variable named `DISCOBOX_PROVIDER_SECRET_<NAME>`. The fixed prefix
  stops a mistyped name from sending another of the server's variables, such as
  its database password, to a provider.
- A secret written as plain text in `server.yaml` is refused, in `secrets` and
  in `config`. The file can then be committed or put in a Kubernetes ConfigMap
  without exposing a key, and `--secret` refuses a value on the command line in
  the same way.
- The server reads each value once, at startup. An unset variable, an
  unreadable file, or an empty value stops the server. Starting with the
  previously sealed key instead would hide a failed rotation.
- The value is sealed in the provider's row exactly as an API write's is. The
  API returns only the field's name, in `secretFields`. The path or variable
  name is not stored.
- To rotate a key, the operator changes the secret and restarts the server.

ADR 26-10-31-694 §6 removed environment references from a provider's config for
two reasons, and neither applies here. A stored variable name worked only on a
server that had the variable, but here the row holds the sealed value. Anyone
who could write a provider could read the server's environment, but only the
operator writes this file, and the operator already controls that environment.
The API still refuses environment references.

### 3. An entry finds its provider by name

Each provider row records who manages it: the file (`managed_by = 'config'`) or
the API (`'api'`, the default, and the value for every existing row). A project
has at most one file-managed provider of a given name.

For each entry, the server looks in this order:

1. **A file-managed provider with that name** is the entry's provider.
2. **One API-managed provider with that name** is taken over. It keeps its ID,
   pools, and boxes. An operator can therefore move a provider made with the
   CLI into the file without rebuilding anything. The server logs the takeover.
   If the provider has pools, its stored config must already match the entry
   (below).
3. **Several API-managed providers with that name** are left alone, and the
   entry is not applied (§5). The server does not guess, because the wrong
   choice would send a key to another provider's pools. The operator renames or
   deletes all but one.
4. **No provider with that name**: the server creates one.

The server then compares the entry with the row, opening the sealed secrets to
compare their values. **If nothing differs, it writes nothing.** Restarting with
the same file leaves every provider as it was, and no other server rebuilds
one. If the config or a secret differs, the server updates the row and marks
its pools to reconcile now, as an API update does.

**Taking over a provider that has pools never changes its config.** If the
entry's `config` differs from the stored one, or the entry leaves out a secret
field that has a value, the entry is not applied (§5). The error names the
fields that differ. The operator adds them to the entry and restarts, or
changes the provider through the API first.

The `Immutable` rule in §5 is not enough here, because an update can still
change other config fields while the provider has pools. The Docker
provider's `host`, the address of the Docker daemon that runs the pools, is one
of those fields. Without the takeover rule, an entry that only says
`type: docker` would unset a custom `host`. The server would then connect to its
default Docker daemon and create the pools' containers again there. The original
containers, with the pools' boxes and data, would stay on the old daemon, where
the server no longer looks.

A secret's value may differ, because the API never returns the stored one for
the operator to copy. `disabled` and `defaultForNewProjects` may differ too,
because they change nothing for existing pools.

Once the file manages the provider, a changed entry is applied as an API update
is, and only the conflicts in §5 stop it.

Changing an entry's key does not rename its provider. It removes one entry and
adds another. To rename a provider that has pools, the operator removes the
entry and restarts, renames the provider through the API (§4 returns it there),
and adds the entry under the new name.

### 4. A provider removed from the file is deleted only if it has no pools

When no entry names a file-managed provider any more:

- **With no pools**, the server deletes it.
- **With pools**, the server keeps it and returns it to the API
  (`managed_by = 'api'`). Its pools and boxes keep working on the key already
  sealed. The server clears `defaultForNewProjects`, so projects created later
  do not get a copy of a provider, and its key, that the operator removed.
  Copies made earlier stay. Nothing else about the provider changes. The server logs a warning that names the provider and its pools. The
  operator can then rotate its key or delete it through the API. Adding the
  entry again takes the provider back over (§3).

The same rule applies to the project that `default` used to name, when the
default project changes.

### 5. An entry that conflicts with stored state does not stop the server

These conflicts depend on what is stored or on the network:

- the entry changes the type or an `Immutable` field, and the provider has
  pools;
- several API-managed providers have the entry's name (§3);
- the entry would take over a provider that has pools, and its config differs
  from the stored one (§3);
- the entry sets or changes an endpoint that the `providerEndpoints` policy
  refuses. The file is held to that policy, as the API is. An operator who
  wants a private endpoint lists it in `providerEndpoints` in the same file.

In each case the server applies none of the entry and leaves the stored
provider as it is, including its key. Applying part of an entry would leave a
provider that matches neither the file nor its earlier state. The server starts,
and reports the conflict as a startup warning and in its log. Where the entry
has a provider, reading that provider also shows the conflict until a later
start applies the entry.

The server starts because a project's admin can cause some of these conflicts by
making a pool, and one project must not be able to stop the server.

If the provider has no pools, a changed `Immutable` field is applied. A changed
type replaces the provider with a new one, since a provider's type cannot be
changed in place.

**A backend that is down is not a conflict.** The server writes the provider,
starts, and retries it with the backoff it uses for every stored provider
(`EnsureExistingSandboxProviderInstances`). API create deletes the row in this
case because its caller is there to be told and can try again. At startup there
is no caller, and the file still asks for the provider. An endpoint whose name
does not resolve at startup is treated the same way. The policy is checked again
when the server connects, so a name that later resolves to a refused address is
still not reached.

### 6. The API reads a file-managed provider and does not change it

- `GET` shows `managedBy: config`, and `discobox admin provider ls` and `get`
  show it.
- An update or a delete is refused with `409`, and the error names
  `server.yaml`. This covers every field, including `disabled`.
- Creating a provider with the name of a file-managed one in the same project,
  or renaming one to it, is refused with `409`. A setup script that still runs
  `provider create` then fails instead of adding a duplicate. Other duplicate
  names stay allowed.
- Making pools on the provider and checking it work as they do today.
- A copy of the provider in another project is managed by the API. This
  includes the copies `defaultForNewProjects` makes. A later change in the file
  does not reach them.

### 7. When the file is applied

The server applies the providers at startup, after it has upgraded stored
provider rows and before it reconciles any pool. It also applies them in the
transaction that changes the default project, as it does for gateways. It
contacts no backend inside a transaction.

**A conflict refuses a change of the default project.** If an entry under
`default` conflicts (§5) with what the new default project holds, the request
answers `409` and names the entry and the conflict. The default project does not
change, and neither project's providers do. Letting the change through could
delete the old project's provider and leave the new project without one. At
startup a conflict only warns, because no caller is waiting. Here the caller can
fix the conflict and try again. Gateways follow the same rule: a change whose
apply fails does not happen (ADR 26-10-17-271 §4).

`installDefaultProvider` is unchanged and runs first. An entry with the
installed provider's name takes that provider over with its default pool. That
provider has a pool, so the entry must state the config the server installed it
with (§3). A deployment that wants only the file's providers sets
`installDefaultProvider: false`.

**Servers that share a database need the same `providers` entries and the same
secrets.** They start one at a time (ADR 26-12-08-417 §2), so two starts never
write at once, but the last server to start decides. During a rolling change, a
server that restarts with the old file puts the old values back, and deletes a
provider without pools that only the new file names. The next server to start
with the new file corrects this. Gateways behave this way today.
[#2234](https://github.com/discobox-ai/discobox/issues/2234) is where an older
configuration is stopped from undoing a newer one, and its solution must cover
providers too.

## Alternatives rejected

- **Create the providers once and let the API change them.** This is how
  `installDefaultProvider` works. A key rotated in the file would never reach
  the provider, and a provider someone deleted would not come back.
- **Apply the file at each start, and let the API change providers in
  between.** A key rotated through the API would work until the next restart
  and then be replaced by the old one, with no error at either point.
- **Make provider names unique in a project.** Existing projects may hold
  duplicates, so the upgrade would have to rename or refuse them. Only
  file-managed providers need a unique name.
- **Name the provider's ID in the entry.** The ID does not exist until the
  provider does, so a new or rebuilt server could not use the file.
- **Never take over an API-managed provider.** An operator with running boxes
  would have to delete every pool to start using the file, or keep two
  providers for one account.
- **Apply the entry when taking over a provider that has pools, and log what
  changed.** The server could create the pools again on another Docker daemon,
  without their boxes and data, before anyone read the log.
- **Change the default project despite a conflict, and return a warning.** The
  file's provider could then be in neither project until someone fixed the
  conflict and restarted the server.
- **Refuse to start on any conflict.** A pool made by a project's admin could
  then keep the whole server down, and the API that would fix it with it.
- **Keep a removed provider file-managed until its pools are gone.** The API
  would refuse to change it and the file would no longer name it, so nobody
  could rotate its key.
- **Allow a plain text secret in the file**, as `encryption.local.key` does.
  The provider's key would be readable wherever the file is copied, while the
  database keeps it sealed.
- **Read the secret each time it is needed and never store it**, as a gateway's
  header is. Every server would need the variable or file at all times, and
  sealing already protects a provider's stored key.
- **Ship a setup command that runs after the server starts.** Every deployment
  would still need a second step that waits for the server, and the server
  would still not know what its providers should be.

## Consequences

- A server started from a file and its secrets has its providers with no later
  step. Restarting it gives the same result.
- Changing a file-managed provider takes a restart, even to disable it or
  rotate its key in an emergency.
- Starting a server with the wrong file deletes the file-managed providers that
  have no pools. Starting it with the right file creates them again with new
  IDs. Providers with pools are never lost this way.
- The directory that holds a local provider's pool disks is `Immutable`, as a
  disco-vm driver's fields are. It is `stateDir` on `libkrun` and `vz`, and
  `storageDir` on `wslc`. If an entry changes that directory while the provider
  has pools, the entry conflicts (§5) and the provider keeps its stored config.
  The API blocks the same change. Neither check is complete while
  [#2722](https://github.com/discobox-ai/discobox/issues/2722) is open.
- A field that is not `Immutable` can still separate pools from their data once
  the file manages the provider. Editing `host` in a Docker provider's entry
  moves the server to another daemon and leaves the pools' containers on the old
  one. An API update does the same.
- A mistake in one provider's entry, or a missing secret file, stops the whole
  server.
- `server/config.schema.json` can describe `config` only as an object, because
  its fields depend on the type. An editor does not complete them, and the
  server checks them at startup.
- An automated deployment still has to create a pool after startup before
  anyone can run a box. It can name the provider, since `discobox admin pool
  create --provider` takes a name.

## Deferred

- **Pools in the file.** Pools raise questions that providers do not: removing
  one would destroy its boxes, one of them is the project's default, and its
  outbound proxy setting is sealed. Revisit when an operator needs a deployment
  that can run boxes with no step after startup.
- **Reloading the file or its secrets without a restart.** Providers are the
  second setting that would use a reload, which is the condition ADR
  26-10-17-271 set for revisiting it. It stays deferred here because nobody has
  asked for it, and #2701 does not need it. Revisit when an operator needs to
  rotate a provider's key without a restart.
