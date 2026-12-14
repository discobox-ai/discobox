# 26-12-14-636 — A harness login is made outside the box, and nothing reads a box back

- **Status**: Proposed. It supersedes
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md),
  [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md)
  and
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md)
  whole. It supersedes §2 of
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md),
  the `signIn` declaration, and the client trust policy of its §3. It
  supersedes §2 of
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md), the
  `logins` endpoint, which was never built. Its §1 and §3 stand. It
  supersedes the part of
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  that has a person sign in inside a box and save the login from there. The
  rest of 26-11-02-152 stands. Every registered harness can run, and
  configure stays removed.
- **Date**: 2026-12-14
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)

## Context

Save-back (ADR 26-10-26-573) watches the files a vendor CLI owns inside a
box. It diffs them against what Discobox delivered, exports a candidate, and
a person saves the candidate into the harness config. Every later box on that
config receives the saved files and secrets. Since configure was removed
(ADR 26-11-02-152), save-back is the only way a login reaches a second box.

Inferring a change from files another program owns has caused most of the
bugs in this area:

- A CLI writes a new key on its first start, and every fresh box offers a
  change nobody made. Codex did this twice, fixed in 127af42b8 and 8277972c3.
- Five parties write a harness's credential file: the vendor CLI, the
  installer, the restore loop, the capture handoff and the launcher's `init`.
  Only the four Discobox writers take `harness-capture.lock`. Fixes 5deea3aa4,
  5a1578b9d, 4ec193450, 99b8f8508 and e4cbc6d26 came from this.
- `sandbox-agent/terminal/capture.go` keeps about 25 fields of state across
  six states held in plain strings.
- `harness/capture/runtime.cjs` is 1,158 lines and branches on the harness ID
  68 times.

A box that signs in holds a real refresh token before the server does.
ADR 26-10-26-573 §5 accepted that the box and the control plane can both
refresh it, and spend a rotating token the other still holds.

These facts hold on main at 3dd31b2bd:

- No client runs a harness OAuth login. The `signIn` declarations of
  ADR 26-11-19-641 §2 on Claude Code, Codex and Copilot are validated and
  stripped, and nothing else reads them. The `logins` endpoint of
  ADR 26-11-19-219 §2 is not in `api/openapi/server.yaml`.
- A bundle declares each credential twice: once in `harness.secrets[]` and
  once in `harness.saveBack.providers[]`. ADR 26-11-04-772 has to require that
  the two copies agree.
- omp, opencode and pi declare no `harness.secrets`. Codex, pi, omp, opencode
  and Claude Code read their login from a credential document:
  `.codex/auth.json`, `.pi/agent/auth.json`, `omp-credentials.json`,
  `opencode-credentials.json` and `.claude/.credentials.json`. Those documents
  reach a box only as `ConfiguredFiles` that save-back wrote.
- `harness-sentinels.json`, which Claude Code's `init` reads, is written only
  by the capture manager. `RestoreSecretFiles` returns early when the harness
  has no save-back definition.
- A secret gets its refresh `tokenUrl` and `clientId` only from
  `applyCapturedCredential`, which copies them from the bundle's `oauth`
  block.
- `HarnessConfig.Env` is copied from the bundle, and a refresh replaces it.
  A person has no environment layer of their own.
- The `anthropic` providers of omp and pi have the same client ID and token
  URL as Claude Code's. The `openai-codex` provider of omp and the `openai`
  provider of opencode have the same ones as Codex's. The three xAI providers
  share the client `b1a00492-…` and `auth.x.ai/oauth2/token`, form-encoded.

## Decision

**Discobox writes configuration into a box and never reads configuration out
of one. A person signs in from the CLI, the console or the desktop app, and
the login becomes a secret bound to the harness config. A person sets default
files and environment variables on the harness config. A login made inside a
box stays in that box.**

### 1. A harness declares its credentials once, as providers

`harness.providers[]` in `image.json` replaces `harness.secrets[]` and the
whole of `harness.saveBack`. Each provider has these fields:

- `id`, and `account`, the label a client shows.
- `envName`, the variable the secret is bound under.
- `types`: `token`, `oauth`, or both.
- `login`: the name of a grant (§2). Only a provider that takes `oauth` has
  one.
- `delivery` (`env` or `file`), `oneOfGroup`, `routes` and `rejectionScope`,
  with their current meanings.
- `document`: the credential document the provider writes into, as a
  home-relative path, and the fragment it writes at a JSON pointer in that
  file (§5).

The `oauth` block (`tokenUrl`, `clientId`, `encoding`) is deleted, because
the grant supplies those values. `signIn` and `multipleAccounts` are deleted.
A harness has one login per provider per config. A person who wants a second
account of one provider makes a child config, which has a login of its own.

Registration and refresh refuse a bundle that declares `harness.secrets` or
`harness.saveBack`, and the error names `harness.providers` as the
replacement. Every built-in bundle moves to `providers` in the same change.
No custom bundle exists, so no custom row is translated.

### 2. A login names a grant the client already knows

A grant is a fixed OAuth client and flow, defined once in Go in
`pkg/harnesslogin`. The CLI, the console and the server import that package.
A bundle can name only a grant in the table. The table is the trust policy.
It replaces the separate client approval of ADR 26-11-19-641 §3. A bundle
that needs a grant the table lacks offers API keys until someone adds the
grant in code.

| Grant | Providers | Flow |
| --- | --- | --- |
| `anthropic` | Claude Code `anthropic`, omp `anthropic`, pi `anthropic` | PKCE with the fixed redirect `platform.claude.com/oauth/code/callback`. That page shows a code, and the person pastes it into the client. |
| `openai` | Codex `openai`, omp `openai-codex`, opencode `openai` | Codex's device-code protocol. Its fixed `localhost:1455` redirect works only when the client runs on the machine with the browser. |
| `github-copilot` | Copilot `github` | GitHub's device flow. GitHub does not renew this token, so the secret is a `token`. |
| `xai` | omp `xai-oauth`, opencode `xai`, pi `xai` | OAuth device authorization (RFC 8628) against `auth.x.ai`, form-encoded. |

No flow listens on a local port. Each one shows a URL and then takes a pasted
code or polls. A login works the same over SSH, in the console and in the
desktop app.

The desktop app is not in this repository. It implements the same four flows
from the same table, and this ADR names the table as the contract it copies.

### 3. A client stores a login through one endpoint

`PUT /projects/{projectId}/harness-configs/{harnessConfigId}/providers/{providerId}/login`
takes what the grant returned: the access token, the refresh token, the
expiry, the scopes, and the account and plan when the grant reports them. For
a provider that takes only `token`, it takes the key.

The server looks up the provider and its grant. It sets `tokenUrl`,
`clientId` and the request encoding from the grant, and the routes from the
provider's declaration. A client cannot choose any of them. In one
transaction the server creates the secret, or replaces the value of the
provider's existing login secret under the same secret ID, and binds it to
the config under the provider's `envName`. A replaced value keeps its
sentinel, so a running box picks up the new login on its next resolve.

`DELETE` on the same path unbinds the login secret and deletes it.

A login belongs to the config it was made on. A child config inherits its
parent's providers and not its parent's logins, as
[ADR 26-11-04-426](26-11-04-426-a-harness-config-follows-its-parents-bundle-and-keeps-its-own-account.md)
says of its account.

### 4. A login secret records its provider

A secret the login endpoint creates records the harness config ID and the
provider ID. On every bundle refresh, the server updates that secret's
routes, `tokenUrl`, `clientId` and encoding from the provider and its grant.
A secret bound by hand records no provider, and the harness never changes its
policy, as ADR 26-11-04-772 §2 requires.

A reset deletes no secret and removes no binding. A person removes a login
with the login endpoint's `DELETE` or with the ordinary secret delete.

`ConfiguredSecretIDs` is deleted. It had two jobs. Its secrets followed the
provider's routes, and a reset deleted them. The provider record takes the
first job. Nothing takes the second.

### 5. The sandbox agent renders credential documents from the bindings

For each provider whose variable is bound in the box, the agent writes the
provider's fragment into its `document`, at the fragment's JSON pointer. A
fragment holds `{"$secret": "ENV"}` placeholders
([ADR 26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md))
and placeholders for the binding's `scopes` and `subscriptionType`, which
ADR 26-12-03-730 delivers beside the sentinel. A refresh token in a
document is always a placeholder.

The agent first resolves the file from its layers: the bundle's `Files`, then
the person's `FileOverrides`. It writes the fragments over that result last.
A credential field always comes from the bindings. Every other field comes
from the layers. A pointer whose provider is not bound keeps what the layers
wrote.

The agent renders again when the box's sentinels or secret metadata change,
so a login added while a box runs reaches it. A secret bound by hand renders
the same way as one the login endpoint created.

Claude Code's `init` stops writing `.claude/.credentials.json` and the
`primaryApiKey` in `.claude.json`. Its provider declarations write them. The
omp and opencode launchers keep their native `auth import`, and they import
the file the agent rendered.

### 6. A login made inside a box stays in that box

A person can still sign in with the vendor CLI inside a box. That login works
in that box. Nothing saves it, and nothing offers to.

The agent keeps its restore loop, `WatchSecretFiles`, over the declared
documents. When a document no longer holds its delivered sentinel, the loop
reads the credential field at the provider's pointer:

- When the field is empty, absent, or holds a known old sentinel alias, the
  CLI cleared its login, as Claude Code does after a 401. The loop renders the
  document again.
- When the field holds any other value, the person signed in inside the box.
  The loop leaves the file alone.

The agent's secrets delivery publishes `harness-sentinels.json`. The capture
manager no longer exists to do it. `harness-capture.lock` is renamed
`harness-credentials.lock`. It still orders the agent's install and restore
writes against the omp and opencode launchers' imports.

### 7. Only the control plane renews a token

No box holds the refresh token of a login made outside it, and no box saves
its own login. The race ADR 26-10-26-573 §5 accepted is gone.
[ADR 0011](0011-oauth-secrets-refresh-server-side-on-resolve.md) §2 holds
with no exception. The server renews an OAuth secret on resolve, once per
secret at a time.

### 8. A person sets default files and environment variables

`FileOverrides` stays as
[ADR 26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md)
and
[ADR 26-11-04-711](26-11-04-711-a-reset-keeps-a-persons-harness-files-and-a-save-never-writes-them.md)
define it. A file in it may hold `{"$secret": "ENV"}`. On write, the server
refuses a reference whose `ENV` is not the `envName` of one of the harness's
providers. It does not require the variable to be bound, so a person can
write the file before signing in. A reference to an unbound variable resolves
to nothing, as it does today.

`HarnessConfig.EnvOverrides` is a new map from name to value, in its own
`env_overrides` column. It sits beside `Env` the way `Egress` sits beside
`ImageEgressHosts`:

- Only a person writes it. Seeding, refresh and reset leave it as it is.
- It belongs to its own config. A child does not inherit it.
- It holds plain values. The server refuses a name that is the `envName` of
  one of the harness's providers. Secrets keep their binding path.
- It cannot remove a bundle variable. A person blanks one by setting it to an
  empty string.
- It reaches the box in the runtime layer's environment.
  `sandboxconfig.mergeEnv` already lays the runtime layer over the image
  layer by name, so the merge does not change.
- `UpdateHarnessConfigBody.envOverrides` replaces the whole map under the
  revision the caller read, as `fileOverrides` does.

### 9. A migration moves saved data once

A startup step runs once, after `SeedBuiltIns`, so every built-in row is
already split (ADR 26-11-04-028 §6):

1. Each `ConfiguredFiles` entry becomes a `FileOverrides` entry, unless
   `FileOverrides` already holds that path. Credential documents move too.
   §5 renders the credential fields over them, and a saved document's other
   entries keep resolving. An omp account saved under a `_2` variable keeps
   working while its secret stays bound.
2. A hand-registered row whose `FileOverrides` is nil has not been split. The
   step inspects the row's old bundle, as `extendConfig` does, and splits the
   row before it moves the row's files. When the old bundle cannot be
   reached, the step moves the whole legacy `Files` set into `FileOverrides`.
   Nothing is lost, and those paths stop following later bundle changes until
   the person deletes the overrides.
3. Each secret in `ConfiguredSecretIDs` keeps its binding and gets the
   provider record of §4. A reset no longer deletes it.
4. The step drops the `configured_files`, `configured_secret_ids`,
   `save_back` and capture-baseline columns.

The step is tested on a database from the last release that shipped
save-back. That database holds a split built-in row, an unsplit
hand-registered row whose bundle cannot be reached, and an omp config with a
`_2` account.

### 10. The API, the CLI and the console change together

These leave the API in one release, with no deprecation:

- the `saveBack` and `signIn` schemas;
- `configuredFiles` on `HarnessConfig` and `UpdateHarnessConfigBody`;
- `SandboxEvent.harnessChanges` and `SandboxAgentSummary.harnessConfigCandidate`;
- the four `harness-config-changes` endpoints;
- the box's capture routes in `sandbox.yaml` and `sandbox-agent-only.yaml`.

`HarnessConfig` gains a read-only `providers` list. Each entry gives the
provider ID, its account label, its grant, and whether a login is bound.
It also gains `envOverrides` and the login endpoint of §3. The desktop app
ships an update in step that reads `providers`, and it stops showing "Signs
in inside a box".

The CLI gains these commands:

- `discobox harness login <config> [provider]` runs the grant's flow, or asks
  for a key when the provider takes only `token`. Without a provider it lists
  the config's providers to choose from.
- `discobox harness logout <config> <provider>`
- `discobox harness env set|unset|ls <config>`
- `discobox harness files edit|rm|ls <config> <path>` edits a `FileOverrides`
  entry, starting from the effective file.

The console offers the same actions on its harness screen: a provider list
with each login's state, sign-in and sign-out, an environment editor, and the
file editor its `f` key opens today.

The CLI's `harness changes|save|discard|reconsider` and the console's
save-login review are deleted.

### 11. The capture code is deleted

- In the sandbox agent: `sandbox-agent/terminal/capture.go`,
  `capture_watch.go`, `capture_persistence.go`,
  `sandbox-agent/server/harnesscapture.go`, and the state under
  `/run/discobox/harness-capture`.
- In the bundles: the export and handoff commands of
  `harness/capture/runtime.cjs`, each harness's `capture.sh` and
  `*-normalize.cjs`, and `saveBack` in each `image.json`.
- `pkg/harnesscapture`. Types that other code still uses, such as `Route`,
  move out first.
- On the server: the harness-changes endpoints,
  `server/internal/resources/harnessconfigs/capture*.go`,
  `server/internal/store/harness_capture.go`, and the pool agent's relay.
- In the CLI: `cli/internal/cli/harness_capture.go` and
  `tui_harness_changes.go`.

## Alternatives rejected

- **Data-driven login flows declared in the bundle.** ADR 26-11-19-641 §2 put
  each provider's flow kind, client ID, URLs and scopes in `image.json`, and
  clients ran what a bundle declared. A bundle could then send a login to any
  host, so §3 of that ADR needed a separate client trust policy to approve
  each grant. Six harnesses use four grants, and the grants change only when
  a vendor changes them. A table in code is the policy and the definition in
  one place.
- **Store a login through the existing secret API.** A client could call
  `POST /secrets` with every OAuth field and then bind the secret to the
  config. That needs no new endpoint. But the client would then choose the
  token URL, the client ID and the routes, which ADR 26-11-19-219 §2 already
  refused to let it do, and the create and the bind would not share a
  transaction.
- **Each launcher writes its own credential file.** Claude Code's `init`
  already writes its file from the sentinel context (ADR 26-12-03-730). Doing
  the same for the other four harnesses puts credential code in five scripts,
  and per-harness branching is what made `runtime.cjs` 1,158 lines.
- **The login endpoint writes the credential document into the config.** That
  keeps `ConfiguredFiles` under a new name. ADR 26-12-03-730 rejected having
  the server render a document for a bare binding, and a secret bound by hand
  would get no document.
- **A person's file at a credential document's path wins whole.** A person
  who edited `.claude.json` would sign every box on the config out without
  meaning to.
- **Account slots for several accounts of one provider.** The login endpoint
  could take a slot number and the document could render each bound slot.
  A child config gives a second account the same result with no new concept.
- **Drop saved credential documents in the migration.** The bundle now
  renders them, so they could be discarded. A saved omp document can hold a
  `_2` account that no provider renders any more, and dropping the document
  would sign that account out without a word.
- **Accept the old bundle format and translate it.** That keeps a second
  parser as a compatibility shim. No custom bundle exists to need it.

## Consequences

- A person on a fresh project signs in to each of the six coding harnesses
  without opening a box, and a new box on that config starts signed in.
- A file or environment variable a person sets on a harness config reaches
  every new box on that config, and a bundle refresh keeps it.
- No code reads a harness's files out of a box.
- A second account of one provider needs a child config. An account saved
  under a `_2` variable keeps working through its migrated document while its
  secret stays bound, but the login endpoint cannot replace it.
- A third-party bundle with a provider outside the four grants offers API
  keys only, until a grant is added to `pkg/harnesslogin`.
- The desktop app must ship its four flows and its `providers` reading in the
  same release as the server.
- #1434, a Claude Code login saved without review, closes with this change,
  because the code path it is about is deleted.
- This replaces the design of #1475 §2. Its §1, reveal, is independent and
  stays.
- The implementing change updates `harness/DESIGN.md`, `harness/REVIEW.md`,
  each harness's `DESIGN.md`, `sandbox-agent/DESIGN.md` and
  `server/DESIGN.md`, deletes `pkg/harnesscapture/DESIGN.md`, and updates
  the `add-harness` skill.
