# 26-12-18-506 — Save-back is removed, and what it saved stays with its config

- **Status**: Proposed. Supersedes
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md)
  (save-back), with what was left of
  [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md)
  and
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md);
  [26-11-09-062](26-11-09-062-a-harness-change-wakes-the-pool-like-a-port.md)
  (a harness change wakes the pool); and
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md) §2
  (the `logins` route, never built). Narrows
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §1 (the configured overlay stays), §3 (what reset removes) and §4 (the
  console's explainer and band);
  [26-11-04-711](26-11-04-711-a-reset-keeps-a-persons-harness-files-and-a-save-never-writes-them.md)
  §1 (what a plain reset deletes) and §2;
  [26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md)
  §2 and §4 (three file sets become two);
  [26-11-04-426](26-11-04-426-a-harness-config-follows-its-parents-bundle-and-keeps-its-own-account.md)
  §2 (a child's saved account files);
  [26-11-04-772](26-11-04-772-built-in-harness-credentials-have-explicit-provider-destinations.md)
  §1 (the inventory reads `saveBack.providers`) and §5 (for the secrets §4
  here migrates);
  [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)
  §3 and §4 (the capture lock and capture's consumers of credential
  documents);
  [0059](0059-a-rejected-swapped-credential-is-retried-once.md) (which
  credential files the agent restores); and
  [26-12-07-505](26-12-07-505-defer-stopped-sandbox-upgrades.md) (a project
  that upgrades by hand keeps its pins), for a box built before this ADR's
  release. Restores [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md) §2, which
  573 §5 narrowed.
- **Date**: 2026-12-18
- **Issue**: [#2500](https://github.com/discobox-ai/discobox/issues/2500)
- **Relates to**:
  [26-12-15-359](26-12-15-359-a-client-signs-in-to-a-harness-from-its-bundles-declaration.md),
  which moved sign-in to the client and left this removal to #2500;
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7, whose rule for dropping a column §7 here follows; and
  [26-11-05-143](26-11-05-143-a-start-waits-for-a-compatible-pool-and-its-pending-upgrade.md),
  whose wait §6 reuses.

## Context

Save-back (ADR 26-10-26-573) watches a harness's files in a box, exports a
candidate, and saves the candidate into the harness config when a person
approves it. Since ADR 26-12-15-359, a person signs in from a client and sets
a config's files and environment directly, so save-back has nothing left to
do. #2408 lists the bugs its design caused.

Today, at `bd11b3c8`:

- The six coding harnesses (all but `shell`) declare `harness.saveBack` in
  `image.json`. It holds `version`, `watch`, `exportCommand`,
  `handoffCommand`, `providers`, `settings`, `credentialFiles` and
  `credentialSettings`. `saveBack.providers` repeats `harness.providers`, and
  registration refuses a bundle whose two lists disagree
  (`harness/provider.go`, `providersAgreeWithSaveBack`).
- `credentialFiles` and `credentialSettings` say which files are credential
  documents, whose `{"$secret": NAME}` leaves the agent resolves
  (`pkg/harnesscapture/resolve.go`). The agent's install
  (`sandbox-agent/terminal/service.go`), its restore loop
  (`secretfiles.go`), sign-out's removal of entries (`model.go`,
  `WithoutCredentialEntries`) and the launchers' `init` and `guard`
  (`harness/capture/runtime.cjs`) read them. They reach a box only inside
  `saveBack`.
- The server sends every box `saveBack` and a capture baseline
  (`resources/sandboxes/reconciler.go`, `store.CaptureBaseline`). A pool
  agent refuses a `saveBack` without a matching baseline
  (`pool-agent/sandboxruntime/runtime.go`). A sandbox agent given `saveBack`
  without a baseline does not start (`terminal/capture.go`,
  `newCaptureManager`). The pool wire's schemas are all
  `additionalProperties: false`.
- A save writes `HarnessConfig.ConfiguredFiles` and appends a secret it
  creates to `ConfiguredSecretIDs`. A box receives `FileOverrides` over
  `ConfiguredFiles` over the bundle's `Files`, by path.
- `ConfiguredSecretIDs` is read by three things: reset deletes every secret
  in it (`harnessconfigs/reset.go`); `syncConfiguredSecretRoutes`
  narrows those secrets' routes when a bundle moves (ADR 26-11-04-772 §5);
  and `harnessSecretOwners` names their config as the owner of a refused
  login (`store/sandbox_attention.go`).
- The restore loop runs only beside capture. It takes its sentinels from
  capture's state (`KnownSentinels`), and capture's `protect()` keeps it from
  erasing a login made in the box before that login is saved.
- `harness-capture.lock` serializes the agent's install and restore with the
  launchers that write credential files, the sign-in writers of ADR
  26-12-15-359 among them.
- A sandbox agent reports `harnessConfigCandidate` and `harnessConfigState`
  in its status. The agent status schema is `additionalProperties: false`.
- The project's `harnessChangesExplained` is a required field of the
  `Project` response.

The issue settles three things this ADR follows. Capture stops in the release
that ships this, with no wind-down. A box built before the upgrade keeps its
old `sandbox.json` until its next start or upgrade, which rebuilds it. #2408's
security invariants hold through the migration and on pools that run mixed
versions.

## Decision

### 1. Nothing reads a harness's files out of a box

From this release, no server, pool agent or sandbox agent reads a harness's
files out of a box. This deletes:

- In the agent: capture, its watcher, its persistence and its server routes
  (`terminal/capture*.go`, `server/harnesscapture.go`), and the capture state
  under `/run/discobox/harness-capture`. A new agent deletes any capture state
  an older agent left in the box when it starts.
- In the bundles: the export and handoff commands in
  `harness/capture/runtime.cjs`, each harness's `capture.sh` and
  `*-normalize.cjs`, and `saveBack` in each `image.json`.
- In `pkg/harnesscapture`: the export, candidate, preview and handoff
  protocol. Types that other code still uses, such as `Route`, move first.
- In the server: the harness-changes routes and handlers,
  `resources/harnessconfigs/capture*.go`, `store/harness_capture.go`, and
  the calls it makes to a box's capture routes through the pool.
- In the pool agent: the proxy routes to those capture routes.
- In the CLI and console: `admin harness changes`, `save`, `discard` and
  `reconsider`, the changes review, its band, and the first-time explainer.

The status wait's version moves only for ports again, as before ADR
26-11-09-062.

The launch-time writers stay: Claude Code's `init` for a bound
`CLAUDE_CODE_OAUTH_TOKEN`, the native auth import in omp and opencode, and
the sign-in writers of ADR 26-12-15-359 §3. They write a delivered credential
into the box. None reads one out.

### 2. The credential declaration moves to `harness`

`saveBack.credentialFiles` and `saveBack.credentialSettings` move, unchanged,
to `harness.credentialFiles` and `harness.credentialSettings`. They keep the
rules ADR 26-10-30-457 gave them: only a declared credential file resolves a
`{"$secret": NAME}` leaf, and only at a leaf its settings register.

The rest of `saveBack` is deleted: `version`, `watch`, `exportCommand`,
`handoffCommand`, `settings`, and `providers`, along with the check that it
agrees with `harness.providers`. Every reader of `saveBack.providers` reads
`harness.providers`, ADR 26-11-04-772 §1's inventory included.

The server snapshots the declaration like the bundle's other fields and
publishes it read-only on `HarnessConfig`. Registration and re-snapshot refuse
a bundle that still declares `saveBack`, with a message that it is retired and
where its credential fields went, as ADR 26-11-02-152 §2 refused a configure
declaration. A stored config whose bundle declares it keeps its last snapshot
until the bundle is rebuilt. The migration in §3 copies that snapshot's two
credential fields from `save_back`.

### 3. What save-back stored moves once, at each start, until its columns go

A migration runs at every server start while the old columns exist:

- Each entry in `ConfiguredFiles` becomes a `FileOverrides` entry, unless
  `FileOverrides` already holds that path. An entry at such a path is
  dropped. It never reached a box (ADR 26-11-04-711 §2). `ConfiguredFiles` is
  then emptied.
- Each secret in `ConfiguredSecretIDs` keeps its value, its routes and its
  binding to the config. `ConfiguredSecretIDs` is then emptied.
- A config with a stored `save_back` gets its `credentialFiles` and
  `credentialSettings`, if it has none of its own.
- A config whose `FileOverrides` is still NULL (not yet split, ADR 26-11-04-028
  §6) keeps its `ConfiguredFiles` until the split runs, and the move follows
  it.

The move is idempotent, so running it at every start is safe. In a rolling
upgrade the last server to restart starts after every older one has stopped.
Its run therefore moves what an older server saved during the roll.

A box then receives `FileOverrides` over the bundle's `Files`, by path. The
`configured` file source is gone from `admin harnesses get` and the console,
and `harnesses edit` writes every edit as an override.

### 4. A migrated secret is an ordinary secret

A secret the migration took out of `ConfiguredSecretIDs` is a project secret
bound to the config, like one a person bound with `secret bind`:

- **Reset** no longer deletes it or its binding.
- **Routes.** `syncConfiguredSecretRoutes` narrows sign-ins only. A migrated
  secret keeps the routes it has, and a later bundle that narrows a route
  does not reach it (ADR 26-11-04-772 §5). A sign-in at its variable replaces
  its binding and does follow the declaration.
- **A refused login** is attributed to the config whose use binding holds the
  secret at a variable the config declares, or to the config a sign-in names.
  That replaces membership in `ConfiguredSecretIDs` in `harnessSecretOwners`.

Reset (`admin harness reset`, `POST .../reset`) now signs out every sign-in
on the config. With `includeOverrides` it also clears `FileOverrides` and
`EnvOverrides`, which includes files the migration moved. It deletes no other
secret and removes no other binding.

### 5. In the box: the restore loop, the lock and the sentinel history

The restore loop stays, and no longer depends on capture. Every 30 seconds it
looks at each credential file the harness declares and the box was
delivered. It repairs an entry only when one of these holds:

- the file is gone;
- every secret leaf of the entry is empty; or
- every secret leaf of the entry holds a sentinel this box was delivered for
  that variable earlier.

A leaf with any other value is a login made in the box, and the loop leaves
the entry alone. ADR 0059's recovery after a 401 still works: a harness that
clears its login is signed in again. ADR 26-12-15-359 §3's rules for a
signed-in, displaced or unbound variable apply to what the loop writes, as
they do to the install.

`harness-capture.lock` stays, at its path. It serializes the agent's install
and restore with the launchers' credential writers, and an older bundle's
launcher still takes it there.

The agent keeps a bounded history of each variable's delivered sentinels
outside capture, and publishes it in `harness-sentinels.json` whenever it
delivers a sentinel, for every harness. The launchers' `init` and `guard`
read the credential declaration from `harness` (§2).

### 6. Older pools, agents and boxes

**The pool wire.** The server never sends `saveBack` or `captureBaseline`. An
older pool requires a baseline only when `saveBack` is present, so it takes
the result. The server sends `credentialFiles` and `credentialSettings` only
to a pool that reports it reads them. An older pool would refuse them. A box
create or start on a config with a credential declaration waits for such a
pool, the way ADR 26-11-05-143 waits for a compatible pool. Without that wait,
an older agent would write a moved credential document as a literal file.

**Agent status.** `harnessConfigCandidate` and `harnessConfigState` stay in
the sandbox agent's and the pool's status schemas, accepted and ignored. An
older agent still sends them, and removing them from a closed schema would
refuse its whole status.

**A box built before the upgrade** is one whose release pin predates this
release:

- While it runs, it keeps the `sandbox.json` it was built with. Its agent may
  still capture inside the box, but nothing calls its capture routes, so what
  it captures stays in the box.
- Its next start or upgrade rebuilds it onto the current pins with the
  converted config, in every project. In a project that upgrades by hand,
  this narrows ADR 26-12-07-505 for these boxes only. Their older agent needs
  a `saveBack` with a baseline to start, or it writes credential documents as
  literal files, and the server keeps neither.
- While it runs, a sign-in on its config can pair the sign-in's token with
  the account claims in the box's saved document (ADR 26-12-15-359 §5). So a
  running box like this gets a warning when its agent does not honor
  sign-ins, its harness declares credential files, and a sign-in applies to
  it. The warning names the harness and says a restart rebuilds the box. No
  box is restarted for it.

**Several servers.** During a rolling upgrade, an older server still serves
save-back. Its saves land in the old columns, and §3's run at the last
restart moves them. An older server can also create a box with `saveBack` from
the stored column, and that box counts as built before the upgrade. A server
rolled back to the older release delivers the moved files from
`FileOverrides`, and its reset no longer deletes the migrated secrets.

### 7. The API changes now, and the columns go a release later

In this release:

- The server API drops the harness-changes routes, `HarnessConfig.saveBack`,
  `configuredFiles` on `HarnessConfig` and `UpdateHarnessConfigBody`,
  `SandboxAgentSummary.harnessConfigCandidate`, and the
  `urn:discobox:harness-config-revision-conflict` problem type. None is a
  required response field, so an older CLI still reads harness configs. Its
  save-back commands get a 404.
- The sandbox agent's API drops `harness-config-capture`, `-ack`,
  `-reconsider`, `-changes` and `-changes/discard`.
- `Project.harnessChangesExplained` becomes optional and deprecated. It is
  still returned, so an older CLI still reads projects, and the server no
  longer reads it.
- The server stops reading and writing `harness_configs.save_back`,
  `configured_files` and `configured_secret_ids`,
  `harness_capture_receipts`, `secrets.saved_env_name` and
  `projects.harness_changes_explained`, except for §3's migration.

The next release runs §3's move once more, then drops those columns and the
table, and drops `harnessChangesExplained` from the API. ADR 26-12-08-417 §7
asks for two releases because an older server writes every model column
(`UpdateHarnessConfig` uses `Select("*")`) and would fail against a dropped
one.

### 8. #2408's invariants still hold

| Invariant | Held by | Test |
| --- | --- | --- |
| A token goes only where the declaration said | Nothing here adds a token URL or route. A migrated secret keeps the refresh settings it was saved with | A migrated OAuth secret renews against its stored token URL after the upgrade |
| A sign-in wins | ADR 26-12-15-359 §3 in every box built on this release, and §6's warning in a box built before | A sign-in over a migrated binding and a moved document: a new box uses the sign-in, and an older running box shows the warning |
| A person's files are left alone | §3 writes `FileOverrides` once, at paths it doesn't hold. §5's loop never rewrites a login made in the box | A file at an overridden path survives the migration. An in-box login survives 60 seconds of the restore loop, and an emptied one is repaired |
| Older pools and agents are gated | §6 | An older pool gets no new field, and a start on it waits. An older agent's status with a candidate is accepted |

The migration is tested on a database from the last release that shipped
save-back. A config there holds saved files, at an overridden path and at a
free one, and saved secrets. After the upgrade, a new box on it receives
those files and secrets, a plain reset keeps them, and a box built before the
upgrade gets the converted config at its next start.

## Alternatives rejected

- **Wind capture down over several releases**, with a no-op export and a
  kept baseline for older agents. The issue rules it out. Not sending
  `saveBack` at all removes the need: an older pool and agent need a baseline
  only beside `saveBack`.
- **Delete `credentialFiles` with `saveBack`, and have launchers write every
  credential file from its sentinel.** A moved Codex, omp, opencode or pi
  document carries claims, such as Codex's account ID, that no sentinel
  holds. Those configs would sign out at the upgrade, and the issue requires
  their boxes to keep their files and secrets.
- **Make each migrated secret a sign-in.** No claims are stored for it. A
  sign-in displaces its group's other variables and beats the box's own
  bindings, so the upgrade would change which credential running boxes use.
  Reset would also sign it out, which the issue rules out.
- **Mark migrated secrets so route sync keeps narrowing them.** That keeps a
  second kind of harness-managed secret beside sign-ins, only for logins made
  before this release. A sign-in at the variable brings it back under the
  declaration.
- **Keep a project's manual pins for a box built before the upgrade.** Its
  agent needs what the server no longer has (§6).
- **Drop the columns in this release.** An older server in the roll would
  fail its config writes (ADR 26-12-08-417 §7).
- **Remove `harnessConfigCandidate` from the agent status schemas now.** An
  older agent's whole status would be refused.
- **Rename `harness-capture.lock`.** An older bundle's launcher takes it at
  its current path, and the two would stop excluding each other.
- **Restore every credential file whose sentinel is gone**, as ADR 0059 was
  written. Without capture's `protect()`, the loop would erase a login made
  in the box within 30 seconds.

## Deferred

- **Removing `harnessConfigCandidate` and `harnessConfigState` from the agent
  and pool status schemas.** Revisit when a release refuses agents older than
  this one, or no box built before it can still run.

## Open to implementation

- Where the config stores the credential declaration, and the pool
  capability's name.
- The bound on the sentinel history, and its file.
- How the server tells a box built before the upgrade from its pins, and the
  warning's text and place.
- Whether what remains of `pkg/harnesscapture`, the credential documents and
  `Route`, keeps that package name.

## Consequences

- A login made inside a box stays in that box. To share one, a person signs
  in from a client or binds a secret.
- A plain reset of an upgraded config changes only its sign-ins. A migrated
  login goes with `secret unbind` or `secret delete`, and a moved file with
  `harnesses update --remove-file` or `reset --include-overrides`.
- A saved file shadowed by an override is dropped.
- A later bundle's narrower routes don't reach a migrated secret.
- In a project that upgrades by hand, a box built before this release moves
  to the current pins at its next start.
- An older CLI loses its save-back commands.
- Once no box built before this release runs, the control plane is again the
  only refresher of an OAuth login (ADR 0011 §2).
- `harness/DESIGN.md`, `harness/REVIEW.md`, `pkg/harnesscapture/DESIGN.md`,
  `sandbox-agent/DESIGN.md`, the server's design docs and each harness's
  `DESIGN.md` change with the code.
