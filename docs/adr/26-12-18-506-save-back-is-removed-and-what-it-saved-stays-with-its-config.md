# 26-12-18-506 — Save-back is removed, and what it saved stays with its config

- **Status**: Accepted.
  - Supersedes
    [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md)
    (save-back), with what was left of
    [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md)
    and
    [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md);
    [26-11-09-062](26-11-09-062-a-harness-change-wakes-the-pool-like-a-port.md)
    (a harness change wakes the pool); and
    [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md) §2
    (the `logins` route, never built).
  - Narrows, for the harness files and secrets a config keeps:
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
    here migrates); and
    [26-12-15-359](26-12-15-359-a-client-signs-in-to-a-harness-from-its-bundles-declaration.md)
    §2 (sign-out and project copy edit saved documents).
  - Narrows, for the box:
    [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)
    §3 and §4 (the capture lock and capture's consumers of credential
    documents);
    [0059](0059-a-rejected-swapped-credential-is-retried-once.md) (which
    credential files the agent restores); and
    [26-12-07-505](26-12-07-505-defer-stopped-sandbox-upgrades.md) (a project
    that upgrades by hand keeps its pins), for a box built before this ADR's
    release.
  - Narrows, for the console and the event stream:
    [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
    (the harness change band row and `harnessChanges`);
    [26-12-03-793](26-12-03-793-the-console-follows-the-sandbox-event-stream.md)
    §5 (re-reading a harness change); and
    [26-12-07-683](26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)
    (`harnessConfigCandidate` in the summary).
  - Restores [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md)
    §2, which 573 §5 narrowed.

  §5's and §8's protection of a login made in the box over a delivered login, and the consequence that it stays there, superseded by
  [26-12-23-117](26-12-23-117-discobox-puts-its-delivered-logins-back-over-a-login-made-in-a-box.md).
- **Date**: 2026-12-18

  Accepted by merging #2626, 2026-12-19.
  Amended by merging #2643, 2026-12-21.
  Amended by merging #2770, 2026-12-22.
- **Issue**: [#2500](https://github.com/discobox-ai/discobox/issues/2500)
- **Relates to**:
  [26-12-15-359](26-12-15-359-a-client-signs-in-to-a-harness-from-its-bundles-declaration.md),
  which moved sign-in to the client and left this removal to #2500;
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7, whose rule for dropping a column §7 here follows; and
  [26-11-05-143](26-11-05-143-a-start-waits-for-a-compatible-pool-and-its-pending-upgrade.md),
  whose create protocol revision and bounded wait §6 reuses.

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
- Reset deletes every secret in `ConfiguredSecretIDs`
  (`harnessconfigs/reset.go`). `syncConfiguredSecretRoutes` narrows those
  secrets' routes when a bundle moves (ADR 26-11-04-772 §5).
  `harnessSecretOwners` names their config as the owner of a refused login
  (`store/sandbox_attention.go`), one config per secret. The delete hint for
  a built-in and project copy read the list too.
- Sign-out and project copy remove a sign-in's entries from the saved
  documents in `ConfiguredFiles` (`model.go`, `WithoutCredentialEntries`;
  `signin.go`; `projects/copy.go`).
- `FileOverrides` is NULL on a config that hasn't been split yet (ADR
  26-11-04-028 §6). Splitting is a one-time sort of a config's `Files`: each
  entry whose path its bundle doesn't declare was a person's, and moves to
  `FileOverrides`. A write to `FileOverrides` before the split is refused,
  because it would end the split and lose those files at the next bundle
  refresh. Only a re-snapshot splits a config, and a config with no
  readable bundle can't be re-snapshotted (`harnessconfigs/service.go`,
  `unsplitConflict`).
- `UpdateHarnessConfig` checks the revision and writes every column
  (`store/harness_configs.go`).
- The restore loop runs only beside capture. It takes its sentinels from
  capture's state (`KnownSentinels`), and capture's `protect()` keeps it from
  erasing a login made in the box before that login is saved.
- `harness-capture.lock` serializes the agent's install and restore with the
  launchers that write credential files, the sign-in writers of ADR
  26-12-15-359 among them.
- A sandbox agent reports `harnessConfigCandidate` and `harnessConfigState`
  in its status. The agent status schema is `additionalProperties: false`.
- The server's responses carry save-back in `HarnessConfig.saveBack` and
  `configuredFiles`, `SandboxAgentSummary.harnessConfigCandidate`,
  `SandboxEvent.harnessChanges`, and the project's
  `harnessChangesExplained`, which is required. Every response schema is
  `additionalProperties: false`, and `server/REVIEW.md` says a removed
  optional response field stays, deprecated, until no supported server
  sends it.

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

The server snapshots the declaration like the bundle's other fields and sends
it to the pool (§6). It is not added to the `HarnessConfig` response: no
client needs it, and a field added to that strict schema would break an older
CLI. Registration and re-snapshot refuse a bundle that still declares
`saveBack`, with a message that it is retired and where its credential fields
went, as ADR 26-11-02-152 §2 refused a configure declaration. A stored config
whose bundle declares it keeps its last snapshot until the bundle is rebuilt.
The move in §3 copies that snapshot's two credential fields from `save_back`.

### 3. What save-back stored moves into the config's own sets

A server job, the move, takes each config in turn:

- Each entry in `ConfiguredFiles` becomes a `FileOverrides` entry, unless
  `FileOverrides` already holds that path. An entry at such a path is
  dropped: an override shadowed it, so boxes didn't receive it (ADR
  26-11-04-711 §2). `ConfiguredFiles` is then emptied. The same rule
  applies while servers are upgraded one at a time. If an older server saves
  a file at a path that the move has already made an override, the move
  drops the older server's copy. §6, under "Several servers", says what that
  costs.
- When the server splits a config (see "A config not yet split" below), a
  `Files` entry at a path that `ConfiguredFiles` also holds does not go to
  `FileOverrides`. The saved file at that path goes there instead. The
  reason: until the split, the server delivered saved files over `Files`, so
  boxes received the saved file and not the `Files` entry.
- Each secret in `ConfiguredSecretIDs` keeps its value, its routes and its
  binding to the config. `ConfiguredSecretIDs` is then emptied.
- A config with a stored `save_back` gets its `credentialFiles` and
  `credentialSettings`, if it has none of its own. `save_back` itself is
  left as it is (§6, Several servers).

Each config's move is one write under the revision the job read, and it bumps
the revision. A write from a stale read, on a new server or an older one, is
then refused as any stale write is, so it can neither drop the moved entries
nor put `ConfiguredFiles` back. A config whose revision moved under the job is
read again and moved on the next pass.

**When it runs.** The move runs at every server start. It also repeats every
minute while `cluster.Member.MembersBelow` names a live member below this
release's server level, and once more after the last one leaves. That covers
an older server's saves in a rolling upgrade, however the roll orders its
stops and starts. A config with nothing left to move costs one read.

**A config not yet split.** `FileOverrides` is NULL on a config that hasn't
been split (ADR 26-11-04-028 §6), and the move can't add to it without ending
the split. The job splits such a config first, the way a re-snapshot does,
against the file list of the bundle digest the config is pinned to, without
taking that bundle's `saveBack`. A config registered before bundles has no
bundle files, so all of its `Files` entries go to `FileOverrides`. Until a
config is split and moved, servers of this release still deliver its
`ConfiguredFiles` over its `Files`, as today. The next release ends the
wait for a bundle it can't read (§7).

**Sign-out and project copy** stop editing documents. A moved document is in
`FileOverrides`, and ADR 26-12-15-359 §4 says sign-out never edits a person's
file. An entry that references a signed-in, displaced or unbound variable is
left out when a box installs the document (359 §3), so a sign-out's or a
copy's dropped binding still keeps that entry out of every box. This narrows
359 §2's removal of entries from saved documents.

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
- **A refused login** is attributed to every config whose use binding holds
  the secret at a variable that config declares, and to the config a sign-in
  names. A key shared by `claude-code` and its variants shows its refusal on
  the boxes of each. This replaces membership in `ConfiguredSecretIDs`, and
  one owner per secret, in `harnessSecretOwners`. It applies to every bound
  secret, including one a person bound by hand.
- **The remedy for a refused secret.** The console asks the person to sign
  in again only when a sign-in can replace the refused secret. A sign-in can
  replace it when a provider of the owning config takes a sign-in or a key,
  has no routes that a person sets, and signs in at the variable the secret
  is bound at, or at a variable that covers it. Any other refused secret,
  such as a key a person bound for a provider with routes they set, keeps
  the console's remedy that replaces the secret's value. The refusal still
  shows on the boxes of every owner.

Reset (`admin harness reset`, `POST .../reset`) signs out every sign-in on the
config, as it does today. It no longer deletes saved files or saved secrets,
since none are left. With `includeOverrides` it also clears `FileOverrides`
and `EnvOverrides`, which includes files the move put there.

### 5. In the box: the restore loop, the lock and the sentinel history

The restore loop stays, and no longer depends on capture. Every 30 seconds it
looks at each credential file the harness declares and the box was delivered.
It considers only the entries whose delivered form carries a sentinel. A file
whose delivered form carries none, such as Copilot's `.copilot/config.json`,
is never restored.

- **A login made in the box.** When a secret leaf of the file holds a value
  that is neither empty nor a sentinel this box was delivered for that
  variable, the loop leaves the whole file alone. Today `protect()` does the
  same once it sees a login made in the box. A CLI that logs in may change
  other entries of its file, so judging each entry alone could undo part of
  that login.
- **Otherwise**, the loop repairs each considered entry that is absent,
  whose secret leaves are all empty, or whose secret leaves all hold a
  sentinel this box was delivered earlier. A file that is gone counts as
  every entry absent.

ADR 0059's recovery after a 401 still works: a harness that clears or
deletes its login is signed in again. ADR 26-12-15-359 §3's rules for a
signed-in, displaced or unbound variable apply to what the loop writes, as
they do to the install.

`harness-capture.lock` stays, at its path. It serializes the agent's install
and restore with the launchers' credential writers, and an older bundle's
launcher still takes it there.

The agent keeps a bounded history of each variable's delivered sentinels
outside capture, and publishes it in `harness-sentinels.json` whenever it
delivers a sentinel, for every harness. The launchers' `init` and `guard`
read the credential declaration from `harness` (§2).

A harness file that is not a credential document is written again only when
its delivered content changes, or when the file is missing. The agent keeps
a digest of what it last delivered at each path, in `harness-files.json`
beside its database. An edit a person makes in the box, such as to
`.claude/settings.json`, then lasts until the config changes that file.
Without save-back, writing every file at each launch would undo that edit at
the next terminal.

A box built before this release has no `harness-files.json`, so no path in
it has a digest. At the box's first launch on this release's agent, the
agent writes every harness file that is not a credential document, except a
create-only file that already exists. An edit a person made to one of those
files in the box, such as to `.claude/settings.json`, is overwritten that
once. After that launch each
file has a digest, and an edit lasts until the config changes the file.

### 6. Older pools, agents and boxes

**The pool wire.** The server never sends `saveBack` or `captureBaseline`. An
older pool requires a baseline only when `saveBack` is present, so it takes
the result. Adding `credentialFiles` and `credentialSettings` to the pool's
`ResolvedHarnessConfig` advances the create protocol revision of ADR
26-11-05-143 §1, which an older pool's strict decoder needs. A create on an
older pool then waits under 143's bounded create wait while the pool's
reconcile upgrades it. When the wait runs out, the create fails with its
reason. Nothing sends a create without the fields, since an older agent would
write a moved credential document as a literal file.

**Agent status.** `harnessConfigCandidate` and `harnessConfigState` stay in
the sandbox agent's and the pool's status schemas, accepted and ignored. An
older agent still sends them, and removing them from a closed schema would
refuse its whole status.

**A box built before the upgrade** is one whose release pin predates this
release:

- While it runs, it keeps the `sandbox.json` it was built with. Its agent may
  still capture inside the box, but nothing calls its capture routes, so what
  it captures stays in the box. A machine pool writes the file again, at
  every placement, from the record it stored when it placed the box, and
  restarts the box when the file's digest changes. So the sandbox document
  carries `saveBack` and `captureBaseline` as the JSON an older record
  holds, in their old positions. The record doesn't hold the baseline's
  `projectFiles`. As the older release did, the pool fills them in from the
  project layer at each render. A record written before this release then
  renders the same bytes.
- This release's sandbox agent can boot on a `sandbox.json` that an older
  pool wrote. While servers are upgraded one at a time, a newer server can
  pin a box to this release's agent, and an older server can then build the
  box on a pool that hasn't upgraded. That pool writes a `sandbox.json` that
  declares the credential files only in `saveBack`. When
  `harness.credentialFiles` is absent and `harness.saveBack` is present, the
  agent reads `credentialFiles` and `credentialSettings` from `saveBack`, and
  nothing else from it. Without them, it would write the box's credential
  documents as literal files. The box's pin is this release's, so this
  section doesn't count it as built before the upgrade, and it gets no
  warning.
- The next time the server builds the box, it re-pins the box to the
  current pins, this release's sandbox agent included, and sends the box's
  pool a create with the converted config, in every project. These all build
  a box:
  - a start that the server admits;
  - an upgrade;
  - a repair;
  - a harness change;
  - an unarchive;
  - the reconcile that follows the box's stop;
  - the reconcile that follows the loss of its container.

  The pool writes the converted config when it builds a container or makes a
  machine. Until then the box keeps the earlier `sandbox.json`. A Docker pool
  restarts a container in place when only its pins moved, and a machine pool
  resumes its stored record while the spec fingerprint is unchanged. This
  release's agent reads the credential declaration from that file's
  `saveBack`, as above, so the box writes its credential documents with its
  sign-ins on either pool type. The box gets the converted config when the
  pool next builds its container or makes its machine, for example after a
  spec change.

  The server never builds the box on its older sandbox agent. If the server
  can't resolve this release's sandbox agent, it refuses the build. A box that
  is starting, running, stopping, suspended, or waiting for its source is not
  rebuilt unless something about it changed. In a project that upgrades by
  hand, this rule narrows ADR 26-12-07-505 for these boxes only.
  Their older agent needs a `saveBack` with a baseline to start, or it writes
  credential documents as literal files, and the server keeps neither. A start
  at the pool on its delivered pins, with no server involved (505), keeps the
  old config, and the warning below covers it.
- While it runs, a sign-in on its config can pair the sign-in's token with
  the account claims in the box's saved document (ADR 26-12-15-359 §5). So a
  running box like this gets a warning when its agent does not honor
  sign-ins, its harness declares credential files, and a sign-in applies to
  it. The warning names the harness and says to stop the box and start it
  again. A restart doesn't move the box to this release's agent, because the
  pool restarts it in place on its older agent. The start that follows a stop
  is a start the server admits, which moves the box to this release's agent.
  No box is stopped for the warning, as 359 rejected restarting other
  people's running boxes.

**Several servers.** During a rolling upgrade, an older server still serves
save-back. Its saves land in the old columns, and §3's repeated move takes
them. An older server can also create a box with `saveBack` from the stored
column, and that box counts as built before the upgrade. Once a new server
has re-pinned a built-in to a bundle with no capture commands, such a box's
export fails, and capture's `protect()` then skips its credential files. The
box starts signed out until it is stopped and started again, which moves it
to this release's agent. This lasts only while servers are upgraded one at a
time. Clearing `save_back` would not help: an older agent without it
writes the moved documents as literal files. Keeping `save_back` also lets a
server rolled back to the older release send it again. That server delivers
the moved files from `FileOverrides`, and its reset no longer deletes the
migrated secrets.

While servers are upgraded one at a time, an older server can save a
credential document at a path that the move has already made an override.
For example, it can save a newer `~/.codex/auth.json` after a new sign-in.
The move's next pass drops that document, because the override holds its
path. The older server has already written the new sign-in's token into the
secret. Boxes then get the earlier `auth.json` with the new token. The
earlier document's account fields, such as Codex's account ID, can belong to
the earlier sign-in. Boxes keep getting this mismatched pair until the person
signs in again. Only a save made during the upgrade causes the mismatch, and
the move does nothing to prevent it. The sponsor chose to accept the mismatch
over the two alternatives listed under "Alternatives rejected", on PR #2643:
"Let's do Option 1 to keep things simple".

### 7. The API changes now, and the columns go a release later

In this release:

- The server API drops the harness-changes routes and
  `UpdateHarnessConfigBody.configuredFiles`. An older CLI's save-back
  commands get a 404.
- `HarnessConfig.saveBack` and `configuredFiles`,
  `SandboxAgentSummary.harnessConfigCandidate` and
  `SandboxEvent.harnessChanges` stay in the response schemas, `deprecated`
  and free-form, and the server never sends them. The sponsor decided on
  PR #2639 that this release's CLI is not supported against an older server:
  "This release's CLI is not supported against an older server. No change is
  needed for that combination." The fields stay, deprecated, because the
  sponsor asked for no change. The decision covers this release. It doesn't
  change the rule in `server/REVIEW.md` that a client reads an older server,
  which only an owner can change.
- `Project.harnessChangesExplained` becomes optional and deprecated. The
  server still returns it, so an older CLI still reads projects, and no
  longer reads it.
- The sandbox agent's API drops `harness-config-capture`, `-ack`,
  `-reconsider`, `-changes` and `-changes/discard`.
- The server stops reading and writing `harness_configs.save_back`,
  `configured_files` and `configured_secret_ids`,
  `harness_capture_receipts`, `secrets.saved_env_name` and
  `projects.harness_changes_explained`. The exceptions are §3's move, and
  delivering `configured_files` for a config not yet moved.

The next release runs §3's move once more. A config it still can't split,
because its pinned bundle can't be read, gets every `Files` entry and then
every `ConfiguredFiles` entry as overrides, and the server logs it by name,
as ADR 26-12-08-708 logs a template it can't convert. Its bundle's files are
then frozen as overrides, which a person can see and remove with
`--remove-file`, and nothing is lost. That release then drops the columns and
the table, and drops `harnessChangesExplained` from the API. ADR 26-12-08-417
§7 asks for two releases because an older server writes every model column
(`UpdateHarnessConfig` uses `Select("*")`) and would fail against a dropped
one. The deprecated response fields go once no supported server sends them.

### 8. #2408's invariants still hold

| Invariant | Held by | Test |
| --- | --- | --- |
| A token goes only where the declaration said | Nothing here adds a token URL or route. A migrated secret keeps the refresh settings it was saved with | A migrated OAuth secret renews against its stored token URL after the upgrade |
| A sign-in wins | ADR 26-12-15-359 §3 in every box built on this release, and §6's warning in a box built before | A sign-in over a migrated binding and a moved document: a new box uses the sign-in, and an older running box shows the warning |
| A person's files are left alone | §3 writes `FileOverrides` only at paths it doesn't hold, under the config's revision. §5's loop leaves a file with a login made in the box alone | A file at an overridden path survives the move, and a stale `fileOverrides` write after it is refused. An in-box login survives 60 seconds of the restore loop, and an emptied or deleted entry is repaired |
| Older pools and agents are gated | §6 | A create on an older pool waits and then fails, with no field stripped. An older agent's status with a candidate is accepted |

The migration is tested on a database from the last release that shipped
save-back. A config there holds saved files, at an overridden path and at a
free one, and saved secrets. After the upgrade, a new box on it receives
those files and secrets, a plain reset keeps them, and a box built before the
upgrade gets the converted config at its next start. A second test runs an
older server beside a new one, saves through the older one after the new one
started, and checks that the repeated move takes the save. A third upgrades a
config that was never split.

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
- **Rely on a roll that stops each older server before starting its
  replacement**, so one run of the move at the last start is enough.
  `dev:ha` rolls that way, but nothing requires a deployment to.
  `MembersBelow` already says when the last older server is gone.
- **Let a saved credential document replace the override at its path while
  older servers run.** The box would then get a document and a token from
  the same sign-in. But a box's save would also replace a credential
  document override that a person wrote during the upgrade. The sponsor
  chose to keep the move simple.
- **Record which overrides the move made, and let a later save replace only
  those overrides.** This handles each case correctly, but it needs a new
  database column that only one release's upgrade uses.
- **Clear `save_back` once the move copies its two fields.** A box an older
  server creates in the roll would then get its moved documents written as
  literal files rather than skipped, and a server rolled back to the older
  release could not send `saveBack` again.
- **In the next release, move a config that was never split by its
  `ConfiguredFiles` alone.** The person's files that are still in its `Files`
  would be lost at the config's next re-snapshot. Freezing every file as an
  override loses nothing, and shows what it froze.
- **Drop the columns in this release.** An older server in the roll would
  fail its config writes (ADR 26-12-08-417 §7).
- **Remove `harnessConfigCandidate` from the agent status schemas now.** An
  older agent's whole status would be refused.
- **Rename `harness-capture.lock`.** An older bundle's launcher takes it at
  its current path, and the two would stop excluding each other.
- **Rebuild a box built before this release when it restarts.** A restart
  happens in place at the pool, with no build the server could pin to this
  release's agent. Telling the person to stop and start the box uses the
  start the server already admits.
- **Have this release's agent ignore `saveBack`.** While servers are
  upgraded one at a time, a newer server can pin a box to this agent, and an
  older server can then build it on a pool that hasn't upgraded. That box
  would get its credential documents written as literal files.
- **Write every harness file at each launch.** Without save-back, an edit a
  person makes in the box would be lost at the next terminal.
- **Rebuild a box whose `sandbox.json` an earlier release wrote.** A Docker
  pool would rebuild the container, and a machine pool would make the machine
  again, when the file or the stored record holds `saveBack` and the harness
  declares credential files. This release's agent already reads the
  credential declaration from `saveBack`, so the box needs no new file to
  write its credential documents. The sponsor removed both rules on PR #2639
  to keep the change smaller.
- **Seed `harness-files.json` from the older agent's save-back checkpoint.**
  The checkpoint's baseline holds every harness file that agent last
  delivered, so the first record could keep an edit to a file the config
  hasn't changed since. The sponsor removed the seed on PR #2639 to keep the
  change smaller, and accepted the one-time overwrite in Consequences.
- **Restore every credential file whose sentinel is gone**, as ADR 0059 was
  written. Without capture's `protect()`, the loop would erase a login made
  in the box within 30 seconds.

## Deferred

- **Removing `harnessConfigCandidate` and `harnessConfigState` from the agent
  and pool status schemas.** Revisit when a release refuses agents older than
  this one, or no box built before it can still run.

## Open to implementation

- Where the config stores the credential declaration.
- The move's place among the startup steps and `cluster.LockStartup`, and how
  this release's model leaves out the old columns while the move reads them.
- What the deprecated `harnessChangesExplained` returns, and whether
  `UpdateProjectBody` still takes it.
- How the delete hint for a built-in and project copy stop reading
  `ConfiguredSecretIDs` and `SavedEnvName`.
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
- A create on a pool that hasn't upgraded waits, and fails once ADR
  26-11-05-143's wait runs out.
- A box built before this release has every harness file that is not a
  credential document written once, at its first launch on this release's
  agent. A create-only file that already exists is not written. An edit a person made to such a file in the box, such as to
  `.claude/settings.json`, is overwritten that once. After that launch the
  file has a digest, and an edit lasts until the config changes the file.
- A box whose `sandbox.json` an earlier release wrote keeps that file until
  the pool next builds its container or makes its machine, for example after
  a spec change. Its agent reads the credential declaration from the
  file's `saveBack` meanwhile.
- A refusal of any bound secret, hand-bound ones included, shows on the boxes
  of every config that binds it at a declared variable.
- During a rolling upgrade, a box an older server creates on a re-pinned
  built-in starts signed out until it is stopped and started again.
- A config whose pinned bundle can't be read by the next release has its
  bundle's files frozen as overrides.
- Once no box built before this release runs, the control plane is again the
  only refresher of an OAuth login (ADR 0011 §2).
- `harness/DESIGN.md`, `harness/REVIEW.md`, `pkg/harnesscapture/DESIGN.md`,
  `sandbox-agent/DESIGN.md`, the server's design docs and each harness's
  `DESIGN.md` change with the code.
