# 26-12-14-883 — A harness signs in from a client, and the control plane only writes configuration into a box

- **Status**: Proposed (would supersede
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md),
  [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md),
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md),
  [26-11-04-711](26-11-04-711-a-reset-keeps-a-persons-harness-files-and-a-save-never-writes-them.md)
  and
  [26-11-09-062](26-11-09-062-a-harness-change-wakes-the-pool-like-a-port.md);
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md)
  §2 and §3, keeping §1;
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md)
  §2, keeping §1, and narrow §3 for the claims a harness keys an account
  by;
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §1's sign-in inside the box and its kept configured overlay, §3 and §4;
  [26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md)
  §2's middle layer and §5;
  [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)'s
  credential documents, keeping its literal settings;
  [0059](0059-a-rejected-swapped-credential-is-retried-once.md)'s restore
  loop, keeping its proxy retry; and
  [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
  §1's `harnessChanges`; would amend
  [26-12-03-730](26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)
  §2's gate for the new fields and §4, which becomes every launcher's rule)
- **Date**: 2026-12-14
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)
- **Relates to**:
  [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md), whose
  server-side renewal this keeps;
  [26-11-04-772](26-11-04-772-built-in-harness-credentials-have-explicit-provider-destinations.md),
  whose route narrowing keeps applying to the secrets a config owns;
  [26-11-24-519](26-11-24-519-an-agent-bundle-declares-the-sandbox-json-versions-it-reads-and-the-pool-writes-one-it-reads.md),
  whose agent bundle label is the model for §9's agent gate; and
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7, which sets §9's two releases.

## Context

Save-back (ADR 26-10-26-573) watches the files a vendor CLI owns inside a box,
diffs them against what Discobox delivered, and offers the difference as a
candidate that a person saves into the harness config. Since ADR 26-11-02-152
removed configure, the only way a login reaches every box on a config is a
sign-in inside one box that is then saved. #2408 lists what this has cost:
CLIs that write a new key on first start, five writers of one credential file,
and a capture state machine and a 1,158-line `harness/capture/runtime.cjs`
that branches on the harness ID.

A first proposal for #2408, #2495, kept the credential documents that
save-back stored and decided, file by file, whether a document or a launcher
won. Its four reviews each scored 59 and each found a regression in that
precedence or in the rolling upgrade. The sponsor closed it and asked for a
new design that meets these findings as requirements:

- A bundle never chooses where a person's refresh token is sent.
- A document moved from save-back never shadows a new sign-in.
- No capture command kept for an older agent can overwrite a login made in a
  box.
- A sign-in never deletes a person's own `.claude.json` or Copilot
  `config.json`.
- New secret metadata crosses every hop of a rolling upgrade behind a gate.

The other findings of #2495 apply here too, and the sections below cite them
where they decide something.

On `main` at `55591860c`:

- `harness.secrets` in each bundle's `image.json` declares the variables a
  harness reads (`model.HarnessConfigSecret`). Claude Code, Codex and Copilot
  declare theirs there. omp, opencode and pi declare none, so a variable
  bound to them is exported into the box's environment, where no launcher
  reads it. `harness.saveBack.providers` declares every variable again, with
  `types`, `typeRoutes`, `manualRoutes`, `multipleAccounts`, renewal
  endpoints in `oauth`, and for three of them a `signIn`
  (`pkg/harnesscapture/capture.go`). No client reads `signIn`, and
  `agent_client.go` strips it before a pool sees it.
- A config stores its declaration as a snapshot, in JSON columns such as
  `secrets`, which `SeedBuiltIns` or a refresh rewrites. `UpdateHarnessConfig`
  writes every column its model has (`Select("*")`,
  `store/harness_configs.go`), so a server re-marshals each JSON column from
  its own struct and drops a field it doesn't know.
- `saveBack.watch` lists each harness's local paths: its settings files, its
  credential files and, for omp and opencode, their databases.
  `saveBack.credentialSettings` declares each credential file's fields by kind
  (`secret`, `placeholder`, `string`, `number`, `id-token` and others). A saved
  document puts a `{"$secret": NAME}` object at a credential field and literal
  values at the rest. Codex's carries an unsigned `id_token` with the account's
  claims and email. omp's, opencode's and pi's carry one entry per account,
  with fields such as `type`, `expires`, `accountId`, `email` and `projectId`,
  and pi's GitHub Copilot entry carries its token in `refresh`
  (`pi-normalize.cjs`).
- Capture's protection of a local file is `captureManager.protect`
  (`sandbox-agent/terminal/capture.go`). An existing file at a watched path is
  not reinstalled. When the export command fails, every watched and credential
  file is protected and none is restored.
- An agent sent no `saveBack` starts no capture, runs no restore loop,
  resolves no `$secret`, and clears capture's state on start
  (`terminal/service.go`, `NewService`). Its `FileInstaller` writes every
  delivered file at each install, except one marked `createOnly` that already
  exists.
- The sentinel context, `harness-sentinels.json`, is published only by
  capture (`publishSentinelContext`). It carries each variable's sentinel,
  the box's earlier sentinels (`KnownSentinels`, at most 32 per variable and
  128 variables) and ADR 26-12-03-730's `scopes` and `subscriptionType`.
  Claude Code's `init` reads it.
- omp's `omp auth import` replaces the same provider's key and the login of
  the same account, which omp identifies by provider, `accountId` and `email`
  (`harness/omp/DESIGN.md`). The launcher imports only after
  `omp-capture guard` has read omp's store.
- `ConfiguredSecretIDs` is reset's list, the owner set that shows a refused
  login on every box of a config (`store.harnessSecretOwners`), and the set
  ADR 26-11-04-772 narrows on a bundle upgrade
  (`harnessconfigs.syncConfiguredSecretRoutes`). A login saved over an owned
  secret keeps its ID, binding and sentinel (`harnessconfigs/capture.go`,
  #1022).
- Renewal reads `TokenURL`, `ClientID` and `TokenRequestEncoding` from the
  sealed secret value (`secrets/oauth.go`), and `oauthRenewable` requires a
  refresh token and a token URL. Capture copies a bundle's `oauth` into each
  secret it creates, so a third-party bundle chooses where a saved login
  renews. A secret's update writes its model's own columns, and a renewal
  writes `encrypted_value` alone (`store/secrets.go`).
- The pool wire's `SecretMetadata`, `HarnessSecret` and
  `ResolvedHarnessConfig` (`pool-agent/api/openapi/pool.yaml`) and the box's
  `SandboxSecretMetadata` (`api/openapi/sandbox.yaml`) refuse a field they
  don't know. The pool already reads the box's agent bundle label before the
  box starts, to choose the `sandbox.json` version
  (`assetcache.Cache.AgentReads`, ADR 26-11-24-519). A box's primary waits
  for its first runtime-config document, which carries its sentinels
  (`sourcesready`).
- A box keeps the agent it was pinned to until it is upgraded. A harness
  change moves only the harness pins (`sandboxes/harness_change.go`), so a box
  can run an older agent with a newer harness bundle.
- `HarnessConfig.Env` is the bundle's and is replaced on every snapshot.
  `FileOverrides` is a person's (ADR 26-11-04-028). A config whose
  `FileOverrides` is NULL has not been split, and its person's files still sit
  in `Files`.

The login grants are few, and harnesses share them:

| Grant | Protocol | Variables |
| --- | --- | --- |
| `anthropic` | Browser authorization with PKCE, code pasted back | Claude Code `CLAUDE_CODE_OAUTH_TOKEN`, omp `OMP_ANTHROPIC_CREDENTIAL`, pi `PI_ANTHROPIC_CREDENTIAL` |
| `openai` | Codex's device protocol | Codex `CODEX_OAUTH_TOKEN`, omp `OMP_OPENAI_CODEX_CREDENTIAL`, opencode `OPENCODE_OPENAI_CREDENTIAL` |
| `github` | GitHub's device flow, not renewed | Copilot `COPILOT_GITHUB_TOKEN` |
| `xai` | Login endpoints not yet checked; renewal at `https://auth.x.ai/oauth2/token`, form encoded, as omp, opencode and pi declare | omp `OMP_XAI_OAUTH_CREDENTIAL`, opencode `OPENCODE_XAI_CREDENTIAL`, pi `PI_XAI_CREDENTIAL` |

The variables that share a grant declare the same client ID and token URL in
their `oauth` today.

## Decision

**A person signs in to a harness from a client, outside any box. The client
runs the login and sends the tokens to the server, which stores them in a
secret the config owns and binds it. A credential reaches a box only as a
binding's sentinel, and each harness's launcher is the only writer of its
credential storage. No config holds a credential document. A person sets
default files and environment variables on the config. Nothing reads
configuration out of a box.**

### 1. No config holds a credential document

A credential reaches a box only through a binding: its sentinel in the
environment, or in a file the harness's launcher writes from the sentinel
context (§5). No file that a config delivers resolves a `$secret` object. The
agent's resolution (`pkg/harnesscapture/resolve.go`) and its restore loop
(`sandbox-agent/terminal/secretfiles.go`) are deleted.

The server refuses a request that adds or changes a person's file holding a
`{"$secret": …}` object at one of the harness's local paths (§2), and the
error says to bind a secret instead. A file the request leaves unchanged is
accepted, so a set that already holds one can still be edited. Anywhere else
such an object is literal text, as ADR 26-10-30-457 has it. An older server
still sends `saveBack` during a rolling restart (§9), and an older agent that
receives it resolves `$secret` at a declared credential path, so the refusal
keeps any agent from resolving a document a person writes from now on.

The documents that save-back stored are converted once (§8). What a launcher
needs from each credential entry is recorded on the bound secret, and what a
person set beside the credentials stays as the person's file. A sign-in never
touches a file, so it can't delete a person's settings, and no document is
left to shadow it.

### 2. A harness declares its credentials and its local files

`harness.secrets` becomes the one declaration of a credential variable.
`saveBack` leaves the bundle format, and registration and refresh refuse a
bundle that carries it, naming the fields that replace it. Each `secrets`
entry keeps `name`, `required`, `oneOfGroup`, `delivery`, `rejectionScope` and
`routes`, and gains these fields:

- `label`: what a person picks, such as "Anthropic API key" or "Claude
  subscription". Bounded plain text.
- `types`: `token`, `oauth` or both, moved from the provider.
- `login`: the grants that produce this credential, by name, such as
  `["anthropic"]`. A variable whose `types` holds `oauth` names at least one,
  and registration refuses a grant name the server doesn't know.
- `providerClaims`: the names of the non-secret values a sign-in records and
  a launcher needs, such as Codex's `chatgpt_account_id`. Absent means none.
- `accountClaim`: which of those names the account, if any. Codex's is
  `chatgpt_account_id`. §4 reads it.
- `typeRoutes`, `manualRoutes` and `multipleAccounts`, moved from the
  provider. `multipleAccounts` keeps its rule that `NAME_<n>` is declared
  with `NAME`.

A provider's `id`, `host`, `oauth` and `signIn` are not carried. `id` and
`host` named what capture read. `oauth` and `signIn` let a bundle name an
endpoint, which §3 takes away from it.

The snapshot stores these new fields in a column of their own,
`credential_declarations`, keyed by variable name, and the API shows them in
each `secrets` entry. An older server rewrites `secrets` from its own struct,
and a column its model lacks is never written by it, so a write by an older
server during a rolling restart can't erase them (§9). A declaration whose
variable `secrets` no longer holds is ignored.

omp, opencode and pi declare their provider variables here, each with
`delivery: file` and `required: false`. The server sends the pool one
`HarnessSecret` entry for each bound numbered name, such as
`OMP_ANTHROPIC_CREDENTIAL_2`, with the base entry's delivery. The agent
matches delivery by exact name (`sandbox-agent/config/config.go`), so numbered
names stay out of the environment too, with no change to the pool wire.

`harness.localFiles` is moved from `saveBack.watch` unchanged, into a column
of its own, `local_files`: the paths the harness writes in a box. The server
sends every bundle file and every person's file at one of these paths with
`createOnly` set. The installer of every agent already skips a `createOnly`
file that exists, so a settings change or a login made in a box is never
overwritten, which is what capture's `protect` gives a watched path today. A
file at a local path reaches every new box, and any box where the path is
absent. Unlike capture, the installer writes such a file again after the box
deletes it.

`credentialSettings` is not carried. The launchers know their own formats
(§5), and only §8's conversion reads the stored declaration.

### 3. A grant's endpoints belong to Discobox, not to a bundle

Each grant's protocol, login endpoints, client ID, scopes, token URL and token
request encoding live in one Go table, keyed by the grant's name, in the root
module's `pkg`. The four grants in Context are the table. The server reads its
renewal half. The clients read all of it. Supporting another grant is a
Discobox change, never a bundle change. A grant may have its renewal half
before its login half: `xai` does, so a saved xAI login keeps renewing, and no
client offers an xAI sign-in until its login endpoints are checked against the
vendor CLI. Each grant's endpoints are checked that way when it is
implemented.

A secret a config owns that holds a refresh token records its grant's name in
a new column on the secret, `login_grant`. The server renews an owned secret
only through its grant, taking the token URL, client ID and encoding from the
table each time, so a vendor's move reaches every saved login with one
Discobox change. An owned secret with no `login_grant` is not renewed. A
sign-in also writes the table's values into the sealed value, so an older
server that renews it during a rolling restart sends the refresh token to the
same place. §8 gives every secret saved before this decision a grant or no
refresh token.

An `oauth` secret a config doesn't own, which a person made through the
ordinary secret API and bound by hand, keeps the token URL that person gave
it, as today. A bundle is not involved in that choice.

Before a client starts a login, it shows the hosts the access token will be
sent to: the variable's declared routes for the type. A bundle still chooses
these, as it does for a key bound to it today, and the person sees them first.

### 4. A client runs the login, and one route stores it

A client offers, for a harness config, each variable in its `secrets`: a
sign-in for each `login` grant the client knows, and a key prompt for each
variable whose `types` holds `token`. A harness with both kinds offers both. A
`manualRoutes` variable is offered neither. It stays on the ordinary secret
and binding API.

The client sends the result to
`POST /projects/{project}/harness-configs/{id}/credentials`. The request
carries the config revision the client read, the variable's name, the type,
the grant's name for `oauth`, the token or tokens, the access token's expiry,
the `scopes` and `subscriptionType` the grant returned, the `providerClaims`
the variable declares, and ADR 26-11-19-219 §3's display `account` and
`plan`. For a `multipleAccounts` variable it may ask for another account in
place of a name, and the server picks the lowest `NAME_<n>` the config hasn't
bound.

Who may call it is ADR 26-11-19-219 §2's rule: a directly authenticated user
with authority to edit the config. A sandbox, a pool and an issuer-asserted
user are refused, so no box can write a login that every box on its config
receives.

The server, in one transaction:

- Locks the config, then the secrets it touches in ID order, as every writer
  of more than one secret does. It refuses the request with a conflict when
  the config's revision has moved. A client that can't tell whether its
  request landed reads the config again and signs in again. It never resends
  a refresh token the server may already have rotated.
- Checks that the config declares the variable, the type and the grant, that
  each claim name is declared, and that no value is a sentinel Discobox
  issued.
- Updates in place an owned secret bound at the variable, when its type is
  the request's and, where the variable declares an `accountClaim`, so is
  its account. The secret keeps its ID, binding and sentinel, and its holders
  are marked for the new value generation (#1022). A changed plan or scope is
  an in-place update. Otherwise the server creates an owned secret with the
  declaration's routes for the type (`typeRoutes`, else `routes`) and moves
  the binding to it. An owned secret the binding moves off is deleted. A
  secret the config didn't own is unbound and kept, and the client says it is
  still there. A new account or a new type therefore gets a new sentinel, and
  a box still holding the old one is refused rather than run with another
  account's claims.
- Unbinds the config's other variables in the same `oneOfGroup`, so Claude
  Code never holds a key and a subscription at once. An owned secret unbound
  this way is deleted.
- Writes the config through its revision-checked update, owned set included,
  and marks its boxes for delivery.

The route never writes a file.

The owned set is `ConfiguredSecretIDs`, read as the secrets this config owns.
The route adds to it. A secret leaves it when it is deleted. The refusal owner
and ADR 26-11-04-772's route narrowing read it as they do today, so a secret
made by a sign-in is narrowed on a bundle upgrade, and its refusal shows on
every box of the config.

The server never runs the login. It receives no authorization code and calls
no grant endpoint until it first renews.

The CLI and the console share one Go implementation of the grants' protocols,
in the `cli` module, over the table in `pkg`. Disco calls the same route with
the same grant names, using the same protocols or the CLI's. Which of these it
does is Disco's choice, and the server renews from its own table whichever it
is. A client refuses HTTP redirects on its token requests and sends only the
protocol's fields.

### 5. The launcher writes credential storage, and a login made in a box stays there

ADR 26-12-03-730 §4 becomes every launcher's rule. Before each launch, the
first one and every relaunch, a harness's launcher writes its credential
storage from the sentinel context:

| Harness | Writes |
| --- | --- |
| Claude Code | `.claude/.credentials.json`, and the key and the fields it needs in `.claude.json`, keeping the rest of that file |
| Codex | `.codex/auth.json`, with an unsigned `id_token` built from `providerClaims`, as the normalizer builds it today |
| Copilot | Nothing: `COPILOT_GITHUB_TOKEN` is in the environment |
| omp | `omp auth import` of an entry for each bound provider variable, numbered ones included |
| opencode | `opencode auth import` of `cred_discobox_<provider>` entries |
| pi | `.pi/agent/auth.json` entries for each bound provider variable |

The agent publishes the context itself, and capture's
`publishSentinelContext` is deleted. The context carries a version, and a
launcher writes nothing from a context without it, such as one capture left in
the home. For each bound variable the context carries its sentinel and ADR
26-12-03-730's metadata, which gains `type` (`token` or `oauth`),
`providerClaims`, and §8's `credentialEntry` where the secret has one. It also
carries the sentinels retired from this box, from two records, bounded as
capture bounds `KnownSentinels`. The server keeps, for each box and variable,
the sentinels it has retired from that box, and delivers them beside the
current ones. The agent keeps every sentinel it has been delivered, across
restarts. The server's record survives a box's agent being replaced, which the
box's would not, since an older agent clears capture's state. The agent's
record covers a sentinel that an older server retired during a rolling
restart, which the server's would not.

A launcher writes one credential entry at a time: the whole file for a
harness that keeps one credential in it, or one account's entry in a store
that keeps several. It writes an entry when:

- the entry is absent; or
- every credential value in it is empty, Discobox's refresh-token
  placeholder (`discobox-refresh-happens-in-the-control-plane`), a current
  sentinel, or a retired one.

Any other value is a login made in the box, and the launcher leaves that
entry. Nothing reads it or saves it. An entry whose values are all retired
sentinels and whose variable is no longer bound is removed. That is how a
switch from a subscription to a key in a `oneOfGroup` clears Claude Code's
OAuth file.

omp keys an account by provider, `accountId` and `email`, and its import
replaces that account's login. Its launcher reads omp's store with
`omp auth export` and applies the rule above to each matching entry there
before it imports, as `omp-capture guard` does today. Its entries therefore
carry `email`, as delivered documents do today. Where a harness keys accounts
by a claim, `providerClaims` may hold it, email included. This narrows ADR
26-11-19-219 §3, which keeps the display account out of delivery. It doesn't
widen what reaches a box today: Codex's, omp's, opencode's and pi's delivered
documents already carry the email.

opencode's import adds or updates only Discobox's `cred_discobox_*` entries.
Whether it makes Discobox's entry active over an in-box login is opencode's
`DESIGN.md` to state. It may happen only on a launch whose binding changed.

This rule covers what three mechanisms do today:

- A rotation, a rebind or a new sign-in moves the sentinel or the claims, and
  the next launch rewrites the entry, since its values are known sentinels.
- Claude Code empties its file after a 401 (ADR 0059), and the next launch
  rewrites it. 0059's restore loop also fixed only the next launch, so the
  loop goes. 0059's proxy retry stays.
- An in-box login is left in place, as capture's `guard` and `protect` leave
  it today.

The launcher takes a lock for its write, as `harness-capture.lock` serializes
Discobox's writers today, because two terminals can launch at once. It is the
only Discobox writer of these files now. The vendor CLI still takes no lock,
and the rule above, not the lock, keeps an in-box login.

A launcher that lacks a value its format needs, such as the `type` of a
variable that takes both types, or Codex's claims, writes nothing for that
variable and leaves its entry as it is. The harness starts signed out for that
provider if no entry is there, until a delivery carries the value (§9).

ADR 0011 §2's rule that the control plane alone renews holds again for a login
made outside a box, since no box holds its refresh token. A login made in a
box is the vendor CLI's own grant and renews itself.

### 6. A person sets files and environment variables on the config

Files stay in `FileOverrides` (ADR 26-11-04-028), under §1's and §2's rules.
The CLI already creates and edits them. Editing them in the console is new
work.

Environment variables get a person's layer, `HarnessConfig.EnvOverrides`, a
column of its own beside `Env`, as `Egress` sits beside `ImageEgressHosts`:

- A bundle snapshot, a refresh and a re-pin never read or write it. A variant
  and a project copy treat it as they treat `FileOverrides`.
- `envOverrides` on create and update replaces the set. The CLI adds,
  replaces and removes one name at a time.
- It holds plain values. A name the harness declares in `secrets` is refused,
  as is a name starting `DISCOBOX_`. Values are stored and shown unsealed.
  Secrets keep their binding path.
- The server merges it over `Env` by name into the `env` it already sends the
  pool, so the pool wire doesn't change. A box's own create environment and
  the pool's proxy variables still win over it, as they win over `Env`.

Hiding a variable the bundle sets is deferred, as hiding a bundle file is
(ADR 26-11-04-028 §7), on the same condition: someone needs it.

### 7. Reset clears what a person set

`POST .../reset` clears `EnvOverrides`, and clears `FileOverrides` to an empty
set on a split config. On a config not yet split it leaves `FileOverrides`
NULL, as reset does today, because setting it would end the split while the
person's files still sit in `Files`. It leaves bindings and owned secrets
alone, so a reset never signs a config out. A login is undone by unbinding it
or signing in again. `includeOverrides` goes, with the console's choice
between keeping and clearing a person's files.

This reverses ADR 26-11-04-711 §1. That rule kept a person's files because a
second set held what boxes saved, and reset removed that set. After §8 the
saved files and a person's are one set, and nothing but a person writes it.
Keeping it would leave reset with nothing to do except the environment.

### 8. Saved data is converted once

The first release converts every config at startup, under the startup lock of
ADR 26-12-08-417 §2. The conversion reads only what the database already
holds and the grant table: never a bundle, and never the new declarations,
which a config gains only at its next seed or refresh. Each config write goes
through the revision-checked update and bumps the config's revision, so a
server that read the row before the conversion can't write the old content
back.

For each document at a path that the config's stored `saveBack` declares in
`credentialSettings`, in `ConfiguredFiles` and in `FileOverrides`, each
`{"$secret": V}` object marks a credential entry. An entry is the object the
`$secret` sits in, or, where `credentialSettings` declares a collection with a
wildcard (`credentials.*`, `*`), the member of that collection that holds it.
For each entry:

- The secret bound at V records the entry as a template, in a new column on
  the secret, `credential_entry`: the entry exactly as the document held it,
  its `{"$secret": V}` objects and placeholders included, the key it sat
  under where its collection is a map, and the ID of the harness. A launcher
  of that harness writes a converted entry by putting V's current sentinel
  wherever the template names V, so it rebuilds what the document delivered:
  omp's Copilot entry with the sentinel in both `access` and `refresh`, pi's
  Copilot entry with its fixed `access` placeholder, and omp's Gemini entry
  with its `projectId`. The template stays on the server and only a launcher
  reads it, so its `$secret` objects are never resolved as a file. A sign-in
  replaces the template with `providerClaims`.
- For an `id-token` field, the claims the token carries are recorded in
  `provider_claims` as well, so Codex's launcher reads them the same way
  after a conversion as after a sign-in.
- `scopes` and `subscriptionType` are written into the sealed value where it
  records none.
- A value a secret already records is kept.

Then the document loses what was converted. A file whose every top-level
field `credentialSettings` declares, which is every credential file but two,
is dropped whole. Otherwise each declared field is removed and the rest stays:
`.claude.json` keeps its MCP servers and trusted folders and loses
`primaryApiKey` and `hasCompletedOnboarding`, which the launcher writes, and
Copilot's `config.json`, which declares no credential field, stays whole.

Then, for each config:

- A split config's `ConfiguredFiles` entries move into `FileOverrides`,
  unless that set already holds the path. Each config moves only its own
  entries.
- A config not yet split, whose `FileOverrides` is NULL, gets its
  `ConfiguredFiles` entries in `Files` at their paths, replacing the entry
  there. Delivery already placed them over `Files`, so its boxes receive the
  same files. Setting `FileOverrides` would end the split and lose the
  person's files still in `Files`. The split that a refresh runs
  (ADR 26-11-04-028 §6) then treats these files as it treats a person's: a
  path the bundle doesn't declare moves into `FileOverrides`, and a change to
  a path the bundle declares is lost, as that section already accepts.
- `local_files` takes the stored `saveBack.watch`, so the config has its local
  paths before its next seed or refresh, and a config that is never refreshed
  keeps them.
- Every entry in `Files` and `FileOverrides` at one of those paths is stored
  with `createOnly` set. An older server sends files as they are stored, so it
  sends these create-only too, and an older agent's installer then leaves an
  in-box login or settings change alone with no capture running (§2).
- `configured_files` and `save_back` are set to NULL. An older server sends no
  `saveBack` for a config without one, so its boxes stop capturing during the
  roll.

For each owned secret that holds a refresh token:

- If its token URL and client ID are a grant's in the table, `login_grant`
  records that grant, and renewal follows the table from then on. Every
  built-in's saved login matches.
- Otherwise its refresh token is removed from the sealed value. No server,
  older or newer, renews it again, so a refresh token never goes to an
  endpoint a bundle chose. Its access token works until it expires, and then
  the person signs in again. Startup logs each config and variable this
  touches. Only a bundle that declared endpoints matching no Discobox grant
  causes it.

Each owned secret stays bound and owned.

`credential_entry`, `provider_claims` and `login_grant` are columns on the
secret, not fields of the sealed value. An older server that renews a secret
writes only `encrypted_value`, and its other writes cover only the columns its
model has, so it leaves these alone.

The conversion is tested on a database from the last release that shipped
save-back. The test covers a built-in config before its seed, a variant, a
config not yet split, a `.claude.json` that holds a key beside a person's MCP
servers, omp with two numbered accounts, pi with a GitHub Copilot entry,
Codex, and a third-party bundle whose owned secret names its own token URL.
After it, a box on each config starts signed in on its first launch.

### 9. The rolling upgrade

Each hop that carries something new is gated on what the receiving side has
declared.

**Server to server.** ADR 26-12-08-417 §7 lets an older server run against the
newer schema during a rolling restart. The first release's schema change is
additive: `env_overrides`, `credential_declarations` and `local_files` on the
config, `login_grant`, `provider_claims` and `credential_entry` on the
secret, and the retired sentinel history. Every new field is in a column an
older server doesn't model, so none of its writes erases one. §8 sets
`save_back` to NULL, so an older server stops capturing on a converted config.
One that refreshes a config writes `save_back` again and may capture on it
until it stops. A secret such a capture creates has no `login_grant`, so no
newer server renews it, and the second release converts it as §8 does. The
older server that made it renews it to the bundle's token URL until that
server stops. This is the one way a bundle's endpoint receives a refresh token
after the conversion, and it needs an older server to refresh a config during
the roll. The same refresh writes `secrets`, `files` and the digest but not the
new columns, so a custom config's `credential_declarations` and `local_files`
describe its previous bundle until a newer server refreshes it. Built-ins are
corrected at the next seed. A box that an older server creates during the
roll on a converted config gets no credential document. Its harness starts
signed out for the credentials that document carried until the box is
upgraded. A rebind that an older server makes during the roll, for a box on an
agent from before the release, is in neither sentinel record. If that box is
later upgraded, its launcher reads the old sentinel as an in-box login, and
the harness stays signed out for that provider until a person signs out
inside the box.

**Server to pool.** The pool wire's `SecretMetadata` is closed. A pool that
takes `type`, `providerClaims`, `credentialEntry` and the retired sentinels
says so in its status, with a capability of its own beside `secretMetadata`.
The server strips these for a pool that hasn't said it, as it sends
`secretMetadata` only to a pool that has. When a pool first reports the
capability, the server marks that pool's boxes for secret delivery, so they
receive the fields. `HarnessSecret` and `ResolvedHarnessConfig` keep their
shape. The server sends no `saveBack`, no capture baseline and no
`configuredFiles` to any pool, which every pool already accepts: a pool
requires a baseline only beside a `saveBack`.

**Pool to agent.** The box's runtime config is closed too. The agent bundle
declares, in a label, that its agent takes the new fields. The pool reads that
label before the box starts, as it reads the `sandbox.json` versions an agent
reads (ADR 26-11-24-519), and sends the fields only to such an agent. The
box's first runtime-config document therefore carries them, and its primary
waits for that document, so the first launch has them. This replaces ADR
26-12-03-730 §2's status gate for these fields: a status arrives only after
the pool's next poll, which can be after the first launch. The label's name is
left to the implementation.

**An agent from before the first release.** It is sent no `saveBack`, so it
starts no capture, runs no restore loop and resolves no `$secret`. Its
installer honors `createOnly`, so §2 keeps it from overwriting anything at a
local path. No capture command runs in it, so none can overwrite an in-box
login. It publishes no sentinel context, and a launcher writes nothing without
a versioned one (§5), whether the box still runs the harness bundle it was
made with or a newer one a harness change gave it. The box keeps the
credential files already in its home. An in-place sign-in keeps their
sentinel working, and a sign-in to another account or type leaves them
refused. The box loses 0059's repair after a 401. Upgrading the box re-pins
its agent, and its first launch on the new agent rewrites every entry that
holds a current or retired sentinel.

**An agent from this release on a pool from before it.** It receives none of
the new fields. Its launchers write what needs none of them, and §5 leaves the
rest as it is until the pool is upgraded and the server sends its boxes their
secrets again.

**Releases.** The first release stops capturing and converts. It deletes the
capture routes, the pool agent's relay, the clients' review and save band, and
capture in the server and the agent. Its model drops `save_back`,
`configured_files`, the capture tables and `harness_changes_explained`. It
reads `save_back` and `configured_files` only in §8's conversion, by direct
SQL. It gives each NOT NULL column it stops writing a default, so its inserts
succeed. The second release runs §8's conversion once more where
`configured_files` still exists, applies §8's grant rule to every owned
secret again, and then drops those columns and tables.

**Tests.** The rolling upgrade is tested with an older pool, an older agent
and an older server against the first release. An existing box keeps its
delivered login, and a login made in it survives terminal creates, revives
and launches, on its original harness bundle and after a harness change. A
write by the older server leaves the new declarations in place. A new box on
a converted config starts signed in on its first launch. An older pool that
takes `secretMetadata` keeps creating and updating boxes. A sign-in on a
config whose `.claude.json` holds a person's settings keeps them. A box
upgraded after a sign-in to another account rewrites its file on its first
launch.

### 10. API changes

The first release's API changes are breaking, and the CLI ships with its
server as it did for ADR 26-11-02-152:

- `HarnessConfig` loses `saveBack`, with `HarnessCaptureSignIn`, and
  `configuredFiles`. `secrets` gains §2's fields, and `localFiles` and
  `envOverrides` are added. The update body loses `configuredFiles` and gains
  `envOverrides`. The reset request loses `includeOverrides`.
- The project loses `harnessChangesExplained`. `SandboxEvent` loses
  `harnessChanges`, and the agent summary loses `harnessConfigCandidate`. The
  harness-changes endpoints go.
- `POST .../harness-configs/{id}/credentials` is added. A secret shows its
  `loginGrant`, read only.
- `SecretMetadata` on the pool wire and `SandboxSecretMetadata` in the box's
  runtime config gain `type`, `providerClaims` and `credentialEntry`, and the
  runtime config gains the retired sentinels, each behind §9's gate.
- The status wait stops moving its version for a harness change (ADR
  26-11-09-062), since no current agent publishes one.

## Alternatives rejected

- **Keep save-back and fix its bugs.** Each fix so far has added a rule about
  a file a vendor owns. A vendor release can add a field, a writer or a format
  without telling Discobox, and every harness then needs another fix.
  Writing configuration in is the half Discobox controls.
- **Keep the saved credential documents and decide precedence file by file.**
  This was #2495's design. A document wins until its variables move, which
  needs per-file generations, stale tracking in running boxes, and a sign-in
  that edits a person's files to clear credentials out of them. Each of its
  reviews found a new case where a document shadowed a sign-in or a sign-in
  damaged a file. Converting the documents once leaves the launcher as the
  only writer, and a sign-in never touches a file.
- **Keep sending `saveBack` to older agents, with a capture command that
  saves nothing.** What an older agent protects is what that command reports,
  so a mistake in it overwrites an in-box login. It also keeps the server
  building capture baselines. `createOnly` gives the same protection through a
  field every agent already honors.
- **Gate the new metadata on the agent's status.** The pool learns the
  status at its next poll, up to 15 seconds after the box starts, and the
  first launch needs `type`. The agent bundle's label is known before the box
  starts.
- **Store the new fields inside existing JSON columns or the sealed value.**
  An older server rewrites `secrets` and the sealed value from its own
  structs and drops fields it doesn't know. A column it doesn't model is never
  written by it.
- **Convert against the new declarations.** A config holds them only after
  its next seed or refresh, and a config that doesn't track its bundle may
  never. Matching a secret's endpoints against the grant table, and keeping
  each entry whole as a template, needs nothing the database doesn't hold.
- **Keep the sentinel history only in the box.** An older agent clears it on
  start, and a box upgraded after a sign-in to another account would then read
  its own retired sentinel as an in-box login and never rewrite it.
- **Keep renewing an owned secret whose endpoints match no grant.** That is
  the one remaining way a bundle could choose where a refresh token goes.
  Removing the refresh token costs one sign-in, only for such a bundle.
- **Keep `oauth` endpoints in the bundle and check them against the table.**
  It keeps two copies of each endpoint and a rule that they agree. The table
  is one copy, and the bundle has nothing left to get wrong.
- **Declare the whole login flow in the bundle (ADR 26-11-19-641 §2).** A
  bundle that names URLs needs a client trust policy (641 §3), and that policy
  can only approve grants the client already knows.
- **Have the client create and bind an ordinary secret, with no new route.**
  The client would choose the token URL the server renews against, which
  ADR 26-11-19-219 §2 refused, and nothing would mark the secret as the
  config's. A refusal would then show only on the box that hit it, and
  ADR 26-11-04-772's narrowing would never reach the secret.
- **Keep ADR 26-11-19-219 §2's `logins` route.** It saves normalized files
  with the login, which is save-back's export moved into every client.
- **Run the login on the server.** It puts a browser callback and the
  authorization code on the control plane, and needs per-attempt state there.
- **Have the server render a credential document for each binding.** ADR
  26-12-03-730 rejected it: the formats are each harness's, and the launchers
  already know them.
- **Keep a restore loop for launcher-written files.** 0059's loop fixed only
  the next launch. The launcher writing before each launch does the same, with
  one writer instead of two.
- **Let a person's file reference a secret with `$secret`.** It brings back
  an unbound reference that fails an install, a document that shadows a
  sign-in, and a reset that has to tell login files from settings. A binding
  already delivers a secret.
- **Split a config not yet split during the conversion.** Splitting needs the
  bundle's declared paths. A refresh to learn them moves the bundle's digest
  and upgrades boxes nobody asked to upgrade. Putting the saved files into
  `Files` delivers what boxes get today and leaves the split to the existing
  refresh.
- **Create a new secret on every sign-in.** Each new secret is a new
  sentinel, so every running harness holding the old one is refused until it
  relaunches, which #1022 fixed for save-back. A sign-in to the same account
  and type updates in place, a changed plan included.
- **Keep an owned key when a sign-in unbinds it from its `oneOfGroup`.** It
  would let a person switch back without entering the key again, but it leaves
  owned secrets bound nowhere and a rule for when they go. Switching back is
  one key prompt.
- **Let a person's environment hold secrets.** Bindings deliver secrets with
  routes and sentinels. A second path would put a real value in a box's
  environment.

## Consequences

- A fresh project signs in to each of the six coding harnesses from the CLI,
  the console or Disco, and a new box on the config starts signed in.
- A login made in a box stays in that box. No box offers a change, and the
  console's save band, its explainer dialog and `H` go.
- A real login is typed into a box only when a person chooses to, which
  reverses ADR 26-11-02-152's consequence that it always is.
- Each launcher gains a writer for its credential storage, the reverse of
  what `capture.sh` and the normalizers held. It writes from known inputs and
  reads back only whether an entry holds a login of the box's own.
- A reset clears a person's files and environment, including the settings
  that boxes saved before the upgrade, and keeps every login.
- Adding a login grant is a Discobox release. A third-party bundle can name
  only grants Discobox has. Its saved logins whose endpoints match none need a
  new sign-in after the upgrade, and its launcher must write credentials from
  the sentinel context, since no config delivers a credential document any
  more.
- A box on an agent from before the first release keeps working with the
  files it has, without 0059's repair, until it is upgraded. A box created
  by an older server during the roll starts signed out for the credentials a
  saved document carried.
- The server API and the bundle format change in the first release. The pool
  wire and the box's runtime config change only behind §9's gates.
- Delivery updates `harness/DESIGN.md`, `harness/REVIEW.md`, each harness's
  `DESIGN.md`, `server/internal/resources/harnessconfigs` and
  `sandbox-agent` design docs, and deletes `pkg/harnesscapture/DESIGN.md`
  with the package once `Route` and the types other code uses have moved.
- #1434 concerns code this removes. #1475 §2 is replaced by this design. Its
  §1 is independent.
