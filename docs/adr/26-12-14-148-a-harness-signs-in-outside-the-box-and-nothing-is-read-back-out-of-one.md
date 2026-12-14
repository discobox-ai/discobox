# 26-12-14-148 — A harness signs in outside the box, and nothing is read back out of one

- **Status**: Proposed (would supersede
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md),
  [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md),
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md)
  and
  [26-11-04-711](26-11-04-711-a-reset-keeps-a-persons-harness-files-and-a-save-never-writes-them.md);
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md)
  §2 and §3, keeping §1's presentation;
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md)
  §2, the `logins` route that saved files with a login, keeping §1's reveal
  and §3's display fields;
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §1's "the person signs in there" and its kept configured overlay, §3's
  reset and §4;
  [26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md)
  §2's middle layer, `ConfiguredFiles`; would narrow
  [0059](0059-a-rejected-swapped-credential-is-retried-once.md)'s restore of
  a delivered file to a file holding no credential of its own; and would amend
  [26-12-03-730](26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)
  §1, §2 and §4, generalizing its launcher rule to every harness)
- **Date**: 2026-12-14
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)
- **Relates to**:
  [26-11-04-772](26-11-04-772-built-in-harness-credentials-have-explicit-provider-destinations.md),
  whose route narrowing keeps applying to the secrets a config owns (§2), and
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7, which sets the two releases in §7.

## Context

Save-back (ADR 26-10-26-573) watches the files a vendor CLI owns inside a
box, diffs them against what Discobox delivered, and offers the difference as
a candidate a person saves into the harness config. Configure was removed in
its favor (ADR 26-11-02-152), so the only way a login reaches every box on a
config today is to sign in inside one box and save it.

Inferring a change from files another program owns has caused most of the
bugs in this area, as #2408 lists. On `main` at `57d6acd7a`:

- A CLI that writes a new key on first start makes every fresh box offer a
  change nobody made. Codex did it twice (`127af42b8`, `8277972c3`).
- Five parties write a harness's credential file: the vendor CLI, the agent's
  installer, the restore loop, the capture handoff and the launcher's
  `init`. The four Discobox writers take `harness-capture.lock`
  (`harness/claude-code/capture.sh`, `harness/opencode/credentials.sh`,
  `harness/omp/launch.sh`, `sandbox-agent/terminal/capture.go`). The vendor
  CLI does not. Five fixes came from that (`5deea3aa4`, `5a1578b9d`,
  `4ec193450`, `99b8f8508`, `e4cbc6d26`).
- `sandbox-agent/terminal/capture.go` keeps its state machine in plain
  strings, and `harness/capture/runtime.cjs` is 1,158 lines that branch on
  the harness ID about 68 times.

What a box needs from the control plane is narrower than what save-back
builds. Every credential a harness uses is already a project secret bound to
the config and delivered as a sentinel. ADR 0011 already renews an `oauth`
secret on the server. ADR 26-12-03-730 already lets Claude Code's launcher
write its login file from a bare binding. What is missing is a way to create
that secret without a box, and a place for a person's environment variables.

Where things are declared and used today:

- `harness.secrets` in each bundle's `image.json` names the variables a
  harness reads, with their routes and delivery (`model.HarnessConfigSecret`,
  `server/internal/model/model.go:469`). Claude Code, Codex and Copilot
  declare theirs there. omp, opencode and pi declare none there, so a
  variable bound to them is exported into the box's environment, where no
  launcher reads it.
- `harness.saveBack.providers` names the same variables again, with renewal
  parameters (`oauth`), `typeRoutes`, `manualRoutes`, `multipleAccounts`
  (omp's numbered `OMP_*_CREDENTIAL_<n>`), and for three of them a `signIn`
  (`pkg/harnesscapture/capture.go:39`). For omp, opencode and pi it is the
  only declaration.
- `saveBack.credentialFiles` names the paths whose `{"$secret": NAME}`
  objects the agent resolves to sentinels
  (`sandbox-agent/terminal/service.go:1123`) and the restore loop repairs
  (`sandbox-agent/terminal/secretfiles.go:116`). Every other file is literal
  (ADR 26-10-30-457). An older agent receives it only inside `saveBack`, and
  refuses a `saveBack` without its export and handoff commands
  (`Definition.Validate`). With a `saveBack`, an older pool refuses a create
  that carries no capture baseline
  (`pool-agent/sandboxruntime/runtime.go:1783`), an older agent refuses to
  start capture without one (`sandbox-agent/terminal/capture.go:86`), and a
  failing export command stops the restore loop for every credential file
  (`capture.go:340-360`).
- A file-delivered variable is kept out of the environment by its exact name
  (`sandbox-agent/config/config.go:261`), so omp's numbered names would be
  exported even if `OMP_*_CREDENTIAL` were declared `delivery: file`.
- A login saved over a secret the config owns updates that secret in place,
  keeping its sentinel in every box (`harnessconfigs/capture.go:513`, #1022).
  A new secret would mean a new sentinel, and every running harness holding
  the old one would be refused.
- `ConfiguredSecretIDs` is more than reset's list. It is the owner set that
  shows a refused login on every box of the owning config
  (`store.harnessSecretOwners`, `server/internal/store/sandbox_attention.go`),
  and the set ADR 26-11-04-772's route narrowing rewrites on a bundle upgrade
  (`syncConfiguredSecretRoutes`, `harnessconfigs/secrets.go`).
- The capture manager also keeps each variable's earlier sentinels
  (`KnownSentinels`, `sandbox-agent/terminal/capture.go:45`) and publishes them, with ADR
  26-12-03-730's metadata, in `harness-sentinels.json`, which Claude Code's
  `init` reads.
- `signIn` is published on every config in `saveBack` (`HarnessCaptureSignIn`
  in `api/openapi/server.yaml`) and stripped before a pool sees it
  (`server/providers/poolruntime/agent_client.go:131`). No client reads it.
  ADR 26-11-19-219 §2's `logins` route was never built. No client runs a
  harness login: `cli/internal` has no sign-in command.
- `HarnessConfig.Env` is the bundle's, replaced on every snapshot. No layer
  holds a person's variables.
- The pool wire (`ResolvedHarnessConfig`, `HarnessSecret` in
  `pool-agent/api/openapi/pool.yaml`) and the box's runtime config
  (`SandboxSecretMetadata` in `api/openapi/sandbox.yaml`) refuse a field they
  don't know.

The grants that matter are few, and harnesses share them:

| Grant | Protocol | Used by |
| --- | --- | --- |
| `anthropic` | Browser authorization with PKCE, code pasted back | Claude Code `CLAUDE_CODE_OAUTH_TOKEN`, omp `OMP_ANTHROPIC_CREDENTIAL`, pi `PI_ANTHROPIC_CREDENTIAL` |
| `openai` | Codex's device protocol | Codex `CODEX_OAUTH_TOKEN`, omp `OMP_OPENAI_CODEX_CREDENTIAL`, opencode `OPENCODE_OPENAI_CREDENTIAL` |
| `github` | GitHub's device flow, not renewed | Copilot `COPILOT_GITHUB_TOKEN` |
| `xai` | Device code, per pi's notes; its endpoints are not yet declared anywhere | omp `OMP_XAI_OAUTH_CREDENTIAL`, opencode `OPENCODE_XAI_CREDENTIAL`, pi `PI_XAI_CREDENTIAL` |

The variables sharing a grant already declare the same client ID and token URL
in their `oauth` blocks.

## Decision

**A person signs in to a harness from a client, outside any box. The client
runs the login and hands the tokens to the server, which stores them in a
secret the config owns and binds it. Each launcher writes its harness's
credential storage from the bound sentinel. A person sets default files and
environment variables on the config. Nothing reads configuration out of a
box, and save-back is removed over three releases.**

### 1. A harness declares its credentials once, in `harness.secrets`

`harness.secrets` becomes the one declaration of a credential variable.
`saveBack.providers` is folded into it, and `saveBack` leaves the bundle
format. Each entry keeps its current fields (`name`, `required`,
`oneOfGroup`, `delivery`, `rejectionScope`, `routes`) and gains, moved from
the provider unchanged unless said:

- `label`: what a person picks, such as "Anthropic API key" or "Claude
  subscription". New. Bounded plain text.
- `types`: `token`, `oauth` or both.
- `oauth`: the token URL, client ID and request encoding the server renews
  with (§2).
- `login`: the grants that produce this credential, by name (`["anthropic"]`).
  New. Absent means the variable takes a key only.
- `providerClaims`: the names of the non-secret claims a login records for
  this variable (§3). New. Absent means none.
- `typeRoutes`, `manualRoutes` and `multipleAccounts`. `multipleAccounts`
  keeps its rule: `NAME_<n>` is declared with `NAME`.

A provider's `id`, `host` and `signIn` are not carried. They existed for
capture to name what it read, and for a client to start a login from bundle
data.

omp, opencode and pi declare their provider variables here with `delivery:
file` and `required: false`. The server sends the pool one `HarnessSecret`
entry per bound numbered name (`OMP_ANTHROPIC_CREDENTIAL_2`), each with the
base entry's delivery, so the agent's exact-name match keeps numbered names
out of the environment too, with no change to the pool wire. Their
signed-out status does not change.

A harness also declares `credentialFiles`, moved out of `saveBack`: each a
home-relative path and the JSON paths of the credential values in it, at
least one. Copilot's `.copilot/config.json` names `authTokens`. Registration
refuses a credential file that names none. These are the only files whose
`$secret` objects resolve (ADR 26-10-30-457 is unchanged), and §5's rule reads
the credential values from them.

Registration validates the shape. A `login` names grants by a bounded
identifier, never a URL. A name a client does not know is not an error: that
client offers the key prompt only, or nothing for an `oauth`-only variable.

### 2. A client runs the login; the server stores what it returns

A grant's protocol, endpoints, client ID and scopes live in the client, keyed
by the grant's name, and in no bundle. The four grants in Context are the
table. Supporting another grant is a client change. Each grant's endpoints are
checked against the vendor CLI when it is implemented; xAI's are not known
yet.

A client offers, for a harness config, every variable in its `secrets`: a
sign-in for each `login` grant it knows, and a key prompt for each variable
that takes `token`. A harness with both kinds offers both.

The client sends the result to one route on the config,
`POST .../harness-configs/{id}/credentials`. The request carries the config
revision the client read, the variable's name, the type, the tokens, the
access token's expiry, the `providerClaims` the variable declares, and the
display `account` and `plan` of ADR 26-11-19-219 §3. For a `multipleAccounts`
variable it may ask for another account instead of a name, and the server
gives it the lowest `NAME_<n>` the config has not bound.

Who may call it is 219 §2's rule: a directly authenticated user with
authority to edit the config. A sandbox, a pool and an issuer-asserted user
are refused, so no box can write a login every box on the config receives.

The server, in one transaction:

- Locks the config, then the secrets it touches in ID order, as every writer
  of more than one secret does, and refuses the request with a conflict when
  the config's revision has moved. A client that cannot tell whether its
  request landed reads the config again and signs in again rather than
  resending a refresh token the server may already have rotated.
- Checks that the config declares the variable and the type, that each claim
  is declared, and that no value is a sentinel Discobox issued. An `oauth`
  value takes its token URL, client ID and encoding from the declaration's
  `oauth`, never from the request, as 219 §2 required. A `manualRoutes`
  variable is refused here and stays on the ordinary secret and binding API.
- Updates in place a secret the config owns and binds at that variable, with
  the new value, claims and display fields. Its ID, binding and sentinel stay,
  and its holders are marked for the new value generation, as save-back does
  today (#1022). Otherwise it creates a secret the config owns, with the
  declaration's routes for its type (`typeRoutes`, else `routes`), and moves
  the binding to it. A secret the binding moves off is not deleted, since the
  config did not own it, and the client says it is still there.
- Unbinds the config's other variables in the same `oneOfGroup`, so Claude
  Code never holds a key and a subscription at once. An owned secret that
  loses its last binding this way is deleted.
- Removes from `FileOverrides` a file at a declared credential path that
  references the variable, so a credential document moved in §6 does not
  shadow the new login in new boxes. §3 covers running ones.
- Writes the config through its revision-checked update, owned set included,
  and marks its boxes for delivery.

The owned set is `ConfiguredSecretIDs`, kept and read as "secrets this config
owns". The route adds to it. A secret leaves it when the config's binding
moves off it or is removed, and when it is deleted. Reset does not touch it
(§4). The refusal owner and ADR 26-11-04-772's route narrowing read it as they
do today, so a secret a sign-in made is narrowed on a bundle upgrade, and a
refusal of it shows on every box of the config and no other.

The server never runs the login, receives no authorization code and calls no
grant endpoint until it first renews. The ordinary secret API, which takes a
person's own token URL, is unchanged.

The CLI and the console share one Go implementation of the grant table and
its protocols, in the `cli` module. Disco implements the same table, or runs
the CLI's, and calls the same route. Which of those it does is Disco's
decision. The client refuses HTTP redirects on its token requests and sends
nothing but the protocol's fields. A bundle cannot send a person's browser or
tokens anywhere, because it names a grant and never a destination, which is
why ADR 26-11-19-641 §3's trust policy has nothing left to approve.

### 3. Each launcher writes its credential storage from the bound sentinel

ADR 26-12-03-730 §4 becomes the rule for every harness with a `login` or a
key: before each launch, the launcher writes the harness's credential storage
from the sentinel context (`harness-sentinels.json`).

The context carries, per bound variable, its sentinel, its earlier sentinels,
and ADR 26-12-03-730's metadata, which gains:

- `type`: `token` or `oauth`, so a launcher builds the right entry.
- `generation`: the secret's value generation, which moves when a sign-in
  replaces the value in place.
- `providerClaims`: the claims a harness needs to reach its backend, as the
  declaration names them, recorded on the secret's value at sign-in and
  carried forward on renewal. For Codex these are `chatgpt_account_id`,
  `chatgpt_user_id`, `chatgpt_plan_type` and the FedRAMP flag. The client
  reads them from the grant's response and the server checks them against the
  declaration. Neither verifies a signature, and nothing in Discobox makes a
  decision on them: they say which account the token is for, and the token is
  what the vendor checks. The map is named apart from ADR 26-11-19-219 §3's
  display `account` and holds no email or other display identifier, which
  that section keeps out of delivery. If Codex refuses to start without an
  email, the implementation comes back to this ADR.

The pool sends the new fields only to an agent that advertises them, as ADR
26-12-03-730 §2 gates `secretMetadata`, because an older agent refuses a
runtime config holding a field it does not know.

The agent publishes the context itself. It persists each variable's earlier
sentinels, bounded as the capture state bounds them today, across restarts.
`captureManager.publishSentinelContext` is deleted with the rest of capture.

| Harness | Writes |
| --- | --- |
| Claude Code | `.claude/.credentials.json` and `.claude.json`'s key, as today |
| Codex | `.codex/auth.json`, with an unsigned `id_token` built from `providerClaims` |
| Copilot | Nothing: `COPILOT_GITHUB_TOKEN` is delivered in the environment |
| omp | `omp auth import` of entries built from each bound provider variable, numbered ones included |
| opencode | `opencode auth import` of `cred_discobox_<provider>` entries |
| pi | `.pi/agent/auth.json` entries for each bound provider variable |

A delivered credential document at one of the harness's `credentialFiles`
wins over the launcher's own, as ADR 26-12-03-730 §4 already rules, while
every variable it references keeps the generation it was delivered with. That
is how a config migrated in §6 keeps working before anyone signs in again.
Once a sign-in moves one of those generations, the document is stale: in a
running box, which keeps the files it started with, the agent stops
installing and restoring it, and the launcher's rule in §5 replaces it. In a
new box it is gone, since the sign-in removed it (§2).

A moved document that covers several providers goes as a whole. A provider
whose secret was saved before `providerClaims` existed, and whose launcher
needs them, then needs a fresh sign-in. The client names these when the
sign-in removes the document.

### 4. A person sets files and environment variables on the config

Files stay in `FileOverrides` (ADR 26-11-04-028). The CLI creates and edits
them today. Editing them in the console is new work this decision asks for.

A file at one of the harness's `credentialFiles` may hold `$secret` objects
naming a variable the harness declares, numbered names included. The server
validates the reference on create and update: the object is exact, the name is
declared, and it appears only at a declared credential path. Anywhere else the
object is literal text, as ADR 26-10-30-457 has it. A reference gives the box
the sentinel only, the same sentinel every box already gets for that binding.

A reference to a declared variable that has no binding is not an error. A
current agent skips that file and logs it, and the harness starts signed out
for that credential, where today the install fails and every new terminal
with it. §7 says what an older agent is sent.

Environment variables get a person's layer, `HarnessConfig.EnvOverrides`, a
column of its own beside `Env` as `Egress` sits beside `ImageEgressHosts`:

- A bundle snapshot, a refresh and a re-pin never read or write it. A variant
  does not inherit it. A project copy copies it.
- `envOverrides` on create and update replaces the set. The CLI adds,
  replaces and removes one name at a time.
- It holds plain values. A name the harness declares in `secrets` is refused,
  as is a name starting `DISCOBOX_`. Values are stored and shown unsealed.
- The server merges it over `Env` by name into the `env` it already sends the
  pool, so the pool wire does not change. A box's own create environment and
  the pool's proxy variables still win over it, as they win over `Env` today.

Hiding a variable the bundle sets is deferred, as hiding a bundle file is
(ADR 26-11-04-028 §7), with the same condition: someone needs it.

Reset (`POST .../reset`) clears `EnvOverrides`, and every `FileOverrides`
file except one that holds a `$secret` reference. It leaves bindings and owned
secrets alone. A login is undone by signing in again or unbinding, so a reset
never signs a config out. A settings-only file at a credential path, such as a
person's `.claude.json` with no key in it, is cleared like any other.

This reverses ADR 26-11-04-711 §1, which kept a person's files on a plain
reset and cleared them only when asked. That rule needed two sets, a box's
saved files and a person's. §6 merges them into one, so a reset can no longer
tell which files a box saved, and keeping them all would leave reset with
nothing to do but the environment. `includeOverrides` goes, with the console's
choice between "keep your files" and "reset your files too".

### 5. A login made inside a box stays in that box

A person may still sign in through the vendor CLI inside a box. Nothing reads
it, saves it or replaces it. Every Discobox writer of a credential file
follows one rule. It writes the file when:

- the file is absent;
- every declared credential value in it is empty, absent or one of the box's
  earlier sentinels;
- every declared credential value is the variable's current sentinel and the
  variable's generation has moved since the file was written (§3); or
- the file is unchanged since that writer last wrote it.

A file holding any other value is an in-box login, and every writer leaves
it.

- The restore loop keeps ADR 0059's repair of a delivered document under this
  rule, which narrows 0059: a document with an in-box login in it is not
  restored.
- The launcher applies the same rule, so a file the launcher wrote and the
  harness emptied after a 401 is rewritten on the next launch. That is the
  repair ADR 0059 gives a delivered document, extended to launcher-written
  files.
- An import into omp or opencode adds or updates only Discobox's own entries
  and never logs out or deletes another. Whether opencode makes Discobox's
  entry active over an in-box login when the binding changes is each harness's
  `DESIGN.md` to state; it may not happen on a launch where nothing was
  rebound.
- `harness-capture.lock` stays, held by the three Discobox writers that
  remain: the installer, the restore loop and the launcher. The vendor CLI
  still does not take it, and the rule above, not the lock, is what keeps an
  in-box login.

ADR 0011 §2's control plane as the only refresher holds again for a login
made outside a box: no box ever holds its refresh token. ADR 26-10-26-573 §5's
accepted race ends with it. An in-box login is the vendor CLI's own grant and
renews itself.

### 6. Saved data moves into the person's files

The first release (§7) moves the data at startup, in place, and again on
every startup of the first and second releases:

- For each config whose `FileOverrides` is set, each `ConfiguredFiles` entry
  is added to `FileOverrides` unless that set already holds the path. Then
  `ConfiguredFiles` is cleared. Each config moves its own entries, and a
  variant does not inherit its parent's `FileOverrides`, so a parent's moved
  files never shadow a variant's.
- A config whose `FileOverrides` is still NULL has not been split
  (ADR 26-11-04-028 §6), and setting the set would end that split and lose the
  person's files still in `Files`. In the first release its `ConfiguredFiles`
  stay, reach the pool beneath the person's files as they do today, and
  `splitFileOverrides` adds them beneath the person's files when it runs.
- Each secret in `ConfiguredSecretIDs` stays bound and owned (§2).

The second release ends the split's wait. It refreshes each config still
unsplit, which splits it. A config whose refresh fails, for want of a bundle
or a reachable registry, is split without its bundle: every `Files` entry and
every `ConfiguredFiles` entry moves into `FileOverrides`, the configured ones
winning a shared path, and startup logs the config. Nothing is lost. Its
bundle's files are then held as overrides, so a later bundle change to them
does not reach it until a person removes them (`--remove-file`). A config
with no bundle has no later change to miss.

Repeating the move on startup takes in anything an older server wrote during
a rolling restart.

The move is tested on a database from the last release that shipped
save-back, with a saved login and settings on a built-in, a variant, a config
that was never split, and one that cannot be refreshed.

### 7. Capture is removed over three releases

ADR 26-12-08-417 §7 keeps a migration additive for one release, because an
older server runs against the newer schema during a rolling restart. A column
goes only once no server that can still be running beside a newer one reads or
writes it. `UpdateHarnessConfig` writes every column its model knows, so a
server writes a column for as long as its model has it.

**The first release stops capturing.** It deletes the capture routes, the
pool agent's relay, the clients' review and save band, and the capture code
in the server and agent. Its schema change is additive: `env_overrides`, and
the secret value's `providerClaims`. Its model keeps `save_back`,
`configured_files`, `configured_secret_ids`, the capture tables and
`harness_changes_explained`, with their defaults. A new snapshot leaves
`save_back` as it stood.

It keeps one piece of capture, for agents and pools from before it. An older
agent receives `credentialFiles` only inside `saveBack`, and with a
`saveBack` an older pool and agent each need a capture baseline (Context). So
for a box whose agent does not advertise `credentialFiles`, the server sends
the config's stored `saveBack` and the baseline it builds today
(`store.CaptureBaseline`), and the pool keeps a file holding `$secret` objects
back from that agent unless the stored `saveBack` declares its path and every
variable it references is bound. That agent's capture reports to a relay that
is gone, and nothing is saved, which is what an unsaved change does today.
Every first-release bundle keeps a `<harness>-capture` command whose `export`
returns a clean export with no changes, whose `guard` succeeds and whose
`handoff` is never called, so an older agent's capture never fails and its
restore loop keeps running. A new agent advertises `credentialFiles` and
receives the harness's declaration in a field of its own, and no baseline.

**The second release stops reading and writing** `save_back`,
`configured_files`, the capture tables and `harness_changes_explained`: it
drops them from its model and ends §6's split. It sends no `saveBack` and no
baseline, and its bundles drop the capture command. A box still on an agent
from before the first release then gets no `credentialFiles`, and its moved
credential documents stop resolving until it runs a current agent.

**The third release drops those columns and tables.**

The API changes are breaking in the first release, and the CLI ships with its
server as ADR 26-11-02-152 did:

- `HarnessConfig` loses `saveBack` (and `HarnessCaptureSignIn` with it) and
  `configuredFiles`. `secrets` gains §1's fields, and `envOverrides` is added.
  The update body loses `configuredFiles`. The reset request loses
  `includeOverrides`. The project loses `harnessChangesExplained`.
  `POST .../credentials` is added.
- The pool wire's `HarnessSecret` keeps its shape: the server strips §1's new
  fields before sending it. `envOverrides` travels inside `env` (§4).
- A client built before this one fails to decode a config with these fields
  changed. Disco changes with it.

The rolling upgrade is tested with an older pool and an older agent against
the first release, on a box with the bundle it was created with and on one
whose bundle was re-applied: an existing box keeps its delivered login, its
restore loop keeps running, and a new box on a migrated config starts signed
in.

## Alternatives rejected

- **Keep save-back and fix its bugs.** Each fix so far has been another rule
  about a file a vendor owns. A vendor release can add a field, a writer or a
  storage format without telling us, and every harness has to be fixed again.
  Writing configuration in is the half Discobox controls.
- **Declare the full flow in the bundle (ADR 26-11-19-641 §2).** A bundle
  that names URLs needs a client trust policy to decide which to follow
  (641 §3), and that policy can only approve grants the client knows. The
  client implements every protocol already. The bundle's URLs would be a
  second copy of the client's table, and a way for a bundle to point a
  browser somewhere.
- **Have the client create and bind an ordinary secret, with no new route.**
  It needs no server change, and the issue's first reading asked for it. But
  the client would choose the token URL and client ID the server renews
  against, which ADR 26-11-19-219 §2 refused, and nothing would mark the secret
  as the config's. Without that mark a refusal shows only on the box that hit
  it, and ADR 26-11-04-772's route narrowing never reaches the secret.
- **Keep ADR 26-11-19-219 §2's `logins` route.** It saves normalized files
  with the login, which is save-back's export moved into every client. The
  launcher writes the files instead (§3), so the route takes the tokens alone.
- **Run the login on the server.** It puts a browser callback and the
  authorization code on the control plane, and needs per-attempt login state
  there. The client already holds a person's session to call the route.
- **Have the server render a credential document for each binding.** ADR
  26-12-03-730 rejected it: the restore loop would own a file that is not part
  of the config, and the formats are each harness's. The launchers already
  know them.
- **Leave the moved credential documents out of `FileOverrides`.** A
  document carries what an older secret cannot, such as Codex's account
  claims and omp's several accounts per provider. Dropping them would sign
  boxes out on upgrade.
- **Keep `ConfiguredFiles` as a layer a person edits.** It is the same as
  `FileOverrides` with a different reset rule. Two layers a person writes
  would bring back ADR 26-11-04-711's question of which one a write goes to.
- **Create a new secret on every sign-in.** Each new secret is a new
  sentinel, so every running harness holding the old one is refused until it
  relaunches, which is the bug #1022 fixed for save-back. Updating the owned
  secret in place keeps the sentinel.
- **Have the server read the claims from the `id_token`.** The client can send
  any `id_token` as easily as any claims, and nobody verifies its signature,
  so it adds no trust. The declaration's claim names bound what is stored
  either way.
- **Drop the old columns in the first or second release.** An older server in
  a rolling restart writes every column its model knows, and an older agent
  needs `saveBack` and a baseline (ADR 26-12-08-417 §7).
- **Drop `configured_files` once no row holds one.** It leaves the schema
  depending on the data, and a config that cannot be refreshed would hold it
  forever. Splitting such a config without its bundle loses nothing.
- **Keep files at credential paths on reset, by path.** It would keep a
  person's settings-only file at such a path. Whether the file holds a
  `$secret` reference is what says it carries a login.
- **Let a person's environment hold secrets.** Bindings already deliver
  secrets with routes and sentinels. A second path for them would put a real
  value in a box's environment.

## Consequences

- A fresh project signs in to each of the six coding harnesses from the CLI,
  the console or Disco, and a new box on the config starts signed in.
- A login inside a box no longer reaches any other box, and no box offers a
  change. The console's save band, explainer dialog and `H` go.
- A real login is never typed into a working box unless a person chooses to,
  which reverses ADR 26-11-02-152's consequence that it always is.
- A reset clears a person's own files along with what boxes saved, except
  files that carry a login. A person who wants their files back after a reset
  writes them again.
- A config that cannot be refreshed by the second release holds its bundle's
  files as overrides from then on.
- The server API and the bundle format change in the first release. The pool
  wire and the box's runtime config change only behind capabilities. The
  first release still builds a capture baseline and ships a capture command
  that does nothing, for agents from before it. The CLI
  and Disco are released with the server.
- Each launcher gains the writing code that `capture.sh` and `*-normalize.cjs`
  held in reverse. It writes one shape from known inputs and reads nothing
  back.
- Delivery updates `harness/DESIGN.md`, `harness/REVIEW.md`, each harness's
  `DESIGN.md`, and `pkg/harnesscapture/DESIGN.md`, which goes with the package
  once `Route` and the credential-file types move.
- #1434 is about code this removes. #1475 §2 is replaced by this design; its
  §1 is independent.
