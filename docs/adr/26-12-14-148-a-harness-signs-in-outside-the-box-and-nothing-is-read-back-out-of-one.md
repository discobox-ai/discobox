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
  §1, §2 and §4, generalizing its launcher rule to every harness;
  and would supersede
  [26-11-09-062](26-11-09-062-a-harness-change-wakes-the-pool-like-a-port.md),
  whose status wait moved for a harness change, and
  [26-12-02-358](26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
  §1's `harnessChanges` and its harness-change band)
- **Date**: 2026-12-14
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)
- **Relates to**:
  [26-11-04-772](26-11-04-772-built-in-harness-credentials-have-explicit-provider-destinations.md),
  whose route narrowing keeps applying to the secrets a config owns (§2), and
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §7, which sets the three releases in §7.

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
| `xai` | Device code, per pi's notes. Its renewal endpoint is declared (`https://auth.x.ai/oauth2/token`, form-encoded, in omp's, opencode's and pi's `oauth`); its login endpoints are not | omp `OMP_XAI_OAUTH_CREDENTIAL`, opencode `OPENCODE_XAI_CREDENTIAL`, pi `PI_XAI_CREDENTIAL` |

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
- `login`: the grants that produce this credential, by name (`["anthropic"]`).
  New. Absent means the variable takes a key only.
- `providerClaims`: the names of the non-secret claims a login records for
  this variable (§3). New. Absent means none.
- `typeRoutes`, `manualRoutes` and `multipleAccounts`. `multipleAccounts`
  keeps its rule: `NAME_<n>` is declared with `NAME`.

A provider's `id`, `host`, `oauth` and `signIn` are not carried. The first
two existed for capture to name what it read. `oauth` and `signIn` let a
bundle name the endpoint a refresh token is sent to, which §2 takes away from
the bundle.

A variable that takes `oauth` names at least one `login` grant, and
registration refuses one that names a grant the server does not know. A
built-in bundle's `oauth` is replaced by the grant it matches; the first
release's bundles carry no `oauth`. A
variable with no `login` takes `token` only. An `oauth` secret a person makes
through the ordinary secret API and binds by hand is unchanged: its token URL
is the person's, as today.

omp, opencode and pi declare their provider variables here with `delivery:
file` and `required: false`. The server sends the pool one `HarnessSecret`
entry per bound numbered name (`OMP_ANTHROPIC_CREDENTIAL_2`), each with the
base entry's delivery, so the agent's exact-name match keeps numbered names
out of the environment too, with no change to the pool wire. Their
signed-out status does not change.

A harness also declares `credentialFiles`, moved out of `saveBack`: each a
home-relative path, the JSON paths of the credential values in it, at least
one, the JSON paths of the metadata that only describes a credential (such as
omp's `credentials.*.provider` or Codex's `tokens.id_token`), and the
variables whose credentials land in it. A declared value equal to Discobox's
refresh-token placeholder (`discobox-refresh-happens-in-the-control-plane`)
counts as empty everywhere this ADR reads credential values. Copilot's
`.copilot/config.json` names `authTokens`. omp's, opencode's and pi's one
credential file names every provider variable. Registration refuses a
credential file that names no value or no variable. These are the only files whose
`$secret` objects resolve (ADR 26-10-30-457 is unchanged), and §5's rule reads
the credential values from them.

Registration validates the shape. A `login` names grants by a bounded
identifier, never a URL. A grant a client does not know is not an error for
that client: it offers the key prompt only, or nothing for an `oauth`-only
variable.

### 2. A client runs the login; the server stores what it returns

A grant's protocol, endpoints, client ID, scopes and token request encoding
live in one Go table keyed by the grant's name, in the root module's `pkg`,
and in no bundle. The four grants in Context are the table. The server reads
its renewal half: token URL, client ID and encoding. The CLI and the console
read all of it. Supporting another grant is a change to Discobox, not to a
bundle. The renewal half of each grant is seeded from the `oauth` the
built-in bundles declare today, which name the same client ID, token URL and
encoding for every variable sharing a grant. A grant may have its renewal
half before its login half: `xai` does, so a saved xAI login keeps renewing,
and no client offers an xAI sign-in until its login endpoints are checked
against the vendor CLI. Every grant's login endpoints are checked that way
when it is implemented.

Before a client starts a login, it shows the hosts the access token will be
sent to: the variable's declared routes for the type. A bundle still chooses
those, as it does for a key bound to it today, and the person sees them
first.

A client offers, for a harness config, every variable in its `secrets`: a
sign-in for each `login` grant it knows, and a key prompt for each variable
that takes `token`. A harness with both kinds offers both.

The client sends the result to one route on the config,
`POST .../harness-configs/{id}/credentials`. The request carries the config
revision the client read, the variable's name, the type, the grant's name,
the tokens, the access token's expiry, the `scopes` and `subscriptionType` the
grant returned (ADR 26-12-03-730), the `providerClaims` the variable declares,
and the display `account` and `plan` of ADR 26-11-19-219 §3. For a `multipleAccounts`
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
- Checks that the config declares the variable and the type, that the
  variable's `login` names the grant, that each claim is declared, and that
  no value is a sentinel Discobox issued. An `oauth` value takes its token
  URL, client ID and encoding from the server's grant table, never from the
  request or the bundle, which is stricter than 219 §2's "the registered
  provider's". A `manualRoutes`
  variable is refused here and stays on the ordinary secret and binding API.
- Updates in place a secret the config owns and binds at that variable when
  its type is the new value's, with the new value, claims, display fields, and
  the declaration's routes for that type. Its ID, binding and sentinel stay,
  and its holders are marked for the new value generation, as save-back does
  today (#1022). A sign-in that changes the type, such as ChatGPT over an
  opencode key whose routes differ, is a new credential: the owned secret is
  deleted once the binding moves off it, and the route creates a new one.
  Otherwise it creates a secret the config owns, with the
  declaration's routes for its type (`typeRoutes`, else `routes`), and moves
  the binding to it. A secret the binding moves off is not deleted, since the
  config did not own it, and the client says it is still there.
- Unbinds the config's other variables in the same `oneOfGroup`, so Claude
  Code never holds a key and a subscription at once. An owned secret that
  loses its last binding this way is deleted.
- Clears the credentials out of every document that holds a `$secret`
  reference at a credential file that names the variable, in `FileOverrides`
  and, on a config not yet split, in `ConfiguredFiles`. It deletes the
  file's declared credential values and credential metadata. A document left
  with nothing else in it, such as omp's moved credential export, is removed.
  A document with anything else in it, such as a `.claude.json` that also
  holds a person's MCP servers and trusted folders, keeps the rest and loses
  only its credentials. A document holding no `$secret` reference is a
  person's settings and is not touched. A moved document then never shadows
  the new login in a new box, even one for omp that named only other
  providers. §3 covers running boxes.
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

The CLI and the console share one Go implementation of the grants'
protocols, in the `cli` module, over the table in `pkg`. Disco implements the
same protocols over the same grant names, or runs the CLI's, and calls the
same route. Which of those it does is Disco's decision. The server renews
with its own table whatever Disco does. The client refuses HTTP redirects on its token requests and sends
nothing but the protocol's fields. A bundle cannot send a person's browser or
tokens anywhere a grant does not already go: it names a grant, and the
login's endpoints and the refresh token's destination both come from
Discobox's table. That holds for secrets saved before this decision too: §6
rewrites their renewal fields from the table. That is why ADR 26-11-19-641 §3's trust policy has nothing
left to approve. The access token goes where the declared routes allow, which
the person saw before signing in.

### 3. Each launcher writes its credential storage from the bound sentinel

ADR 26-12-03-730 §4 becomes the rule for every harness with a `login` or a
key: before each launch, the launcher writes the harness's credential storage
from the sentinel context (`harness-sentinels.json`).

The context carries, per bound variable, its sentinel, its earlier sentinels,
and ADR 26-12-03-730's metadata, which gains:

- `type`: `token` or `oauth`, so a launcher builds the right entry.
- `scopes` and `subscriptionType`, as 730 already carries them, now recorded
  by every sign-in.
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

Two hops refuse a field they do not know, and each is gated:

- **Server to pool.** The pool wire's `SecretMetadata` is closed. A pool that
  takes `type`, `generation` and `providerClaims` says so in its status, with
  a capability of its own beside `secretMetadata`. The server strips the
  three fields for a pool that has not said it, as it sends `secretMetadata`
  only to a pool that has (`agent_client.go`). An older pool then gets what
  it gets today.
- **Pool to agent.** The pool sends them only to an agent that advertises
  them, as ADR 26-12-03-730 §2 gates `secretMetadata`.

A new box's first launch must not run without them, since a launcher needs
`type` to write anything and Codex's needs `providerClaims`. The pool polls a
box it created as soon as the box's agent answers, instead of at its next
15-second tick, and sends the next runtime config once it sees the agent's
capabilities. The launcher waits for the sentinel context to carry `type` for
every bound variable, for at most 30 seconds. Past that it writes what it can
and leaves its file in the state §5's rule rewrites on the next launch, so the
following launch is signed in.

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

A file at a credential path that holds no `$secret` reference is a person's
settings and never takes precedence over a launcher's write: the launcher
writes its credential into it as Claude Code's `init` writes the key into
`.claude.json` today. A delivered credential document, one that holds a
`$secret` reference, at one of the harness's `credentialFiles`
wins over the launcher's own, as ADR 26-12-03-730 §4 already rules, while
every variable the file names keeps the binding and generation it had when
the box received the document. That is how a config migrated in §6 keeps
working before anyone signs in again. The agent records those generations
when it installs the document. Once one moves, or a variable the file names
is bound that was not, the document is stale for the whole file: in a
running box, which keeps the files it started with, the agent stops
installing and restoring it, and the launcher's rule in §5 replaces it with
storage built from every bound variable. In a new box it is gone, since the
sign-in removed it (§2). Precedence is decided per file, and a file covers
every variable it names, so a login for a provider the old document never
named still reaches the box.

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

The first release (§7) moves the data on every startup, in place:

- For each config whose `FileOverrides` is set, each `ConfiguredFiles` entry
  is added to `FileOverrides` unless that set already holds the path. Then
  `ConfiguredFiles` is cleared. Each config moves its own entries, and a
  variant does not inherit its parent's `FileOverrides`, so a parent's moved
  files never shadow a variant's.
- A config whose `FileOverrides` is still NULL has not been split
  (ADR 26-11-04-028 §6), and setting the set would end that split and lose the
  person's files still in `Files`. Its `ConfiguredFiles` stay and reach the
  pool beneath the person's files as they do today. A leased background task,
  never startup, splits it against the manifest of the bundle digest the
  config already records, and then moves its `ConfiguredFiles`. It reads that
  manifest only to learn which paths are the bundle's. It writes no snapshot,
  moves no digest, and so upgrades no harness and no box. It retries a config
  whose manifest it cannot read.
- Each secret in `ConfiguredSecretIDs` stays bound and owned (§2).

Every write of a move goes through the revision-checked update and bumps the
config's revision, so a server that read the row before the move cannot write
`configured_files` back after it. Repeating the move on startup takes in
anything an older server wrote during a rolling restart.

The first release also rewrites, once, the renewal fields of each owned
`oauth` secret: where the variable it is bound at names a grant, its token
URL, client ID and encoding become the grant's. An owned `oauth` secret at a
variable that names no grant Discobox has, only possible for a third-party
bundle, keeps its endpoints and is logged at startup. It is the one place a
bundle's endpoint still receives a refresh token, and it ends when the
person signs in again.

The second release has `configured_files` in no model (§7). Its startup runs
one migration that reads the column directly, and only when the column
exists, so a second-release server restarting after the third release has
dropped it skips the step. The migration moves any `ConfiguredFiles` left on
a split config, as above. A config still unsplit, whose recorded manifest the
first release could never read or which has no bundle, is split without its
bundle: every `Files` entry and every `ConfiguredFiles` entry moves into
`FileOverrides`, the configured ones winning a shared path, and startup logs
the config. The migration reads no registry, and bumps each revision it
writes, as the first release's move does. Nothing is lost. That config's
bundle files are then held as overrides, so a later bundle change to them does
not reach it until a person removes them (`--remove-file`).

The move is tested on a database from the last release that shipped
save-back, with a saved login and settings on a built-in, a variant, a config
that was never split, and one whose manifest cannot be read.

### 7. Capture is removed over three releases

ADR 26-12-08-417 §7 keeps a migration additive for one release, because an
older server runs against the newer schema during a rolling restart. A column
goes only once no server that can still be running beside a newer one reads or
writes it. `UpdateHarnessConfig` writes every column its model knows, so a
server writes a column for as long as its model has it.

**The first release stops capturing.** It deletes the capture routes, the
pool agent's relay, the clients' review and save band, and the capture code
in the server and the current agent. Its schema change is additive:
`env_overrides`, and the secret value's `providerClaims`. Its model keeps
`save_back`, `configured_files`, `configured_secret_ids`, the capture tables
and `harness_changes_explained`, with their defaults. A new snapshot leaves
`save_back` as it stood.

It keeps one piece of capture, for agents and pools from before it. An older
agent receives `credentialFiles` only inside `saveBack`, and with a
`saveBack` an older pool and agent each need a capture baseline (Context).
Who decides what, and from what:

- **The server gates on the pool.** A pool that can carry the new
  declaration says so in its status, as a pool does for `secretMetadata`
  today (`credentialFiles`). The server sends every pool the stored
  `saveBack` and the baseline it builds today (`store.CaptureBaseline`). It
  sends the harness's `credentialFiles` declaration, in a new field on
  `ResolvedHarnessConfig`, only to a pool that said it can take it. To a pool
  that did not, the server itself withholds each file holding `$secret`
  objects unless the stored `saveBack` declares its path and every variable
  the file references is bound, because an older pool cannot withhold it.
- **The pool gates on the agent.** An agent says it takes the declaration in
  the status the pool polls, as it does for `secretMetadata` (ADR
  26-12-03-730 §2). Until the pool has seen that, which includes a fresh
  box's first runtime config, it sends the agent the stored `saveBack` and
  the baseline, and withholds the same files. A current agent reads
  `credentialFiles` from `saveBack` when that is all it has, and never runs
  its commands. Once the agent has said it takes the declaration, the pool
  sends the declaration and no `saveBack` or baseline.

An older agent's capture reports to a relay that is gone, and nothing is
saved, which is what an unsaved change does today. Its protection of an
in-box login is what its export reports (`capture.go:353-368`). A box created
before the upgrade keeps its bundle's real export command. A box whose bundle
was re-applied since, which a harness change does, runs a first-release
bundle, so every first-release bundle keeps a `<harness>-capture` command for
an older agent:

- `export` returns a valid export with no files and no credentials, so the
  older agent opens no candidate and protects nothing through one. It lists,
  in `protectedPaths` alone, each declared credential file holding a
  credential value other than an empty one, the current sentinel or a known
  earlier one, all of which the agent passes it. The older agent then leaves
  that file, and the in-box login in it, alone. Asked only for a baseline, it
  returns the same empty export.
- `guard` succeeds, so the restore loop keeps running for every other file.
- `handoff` is never called, since nothing is saved.

**The second release stops reading and writing** `save_back`,
`configured_files`, the capture tables and `harness_changes_explained`: it
drops them from its model. Its only read of `configured_files` is §6's
startup migration. It sends no `saveBack` and no baseline, and its bundles
drop the capture command. A box still on an agent from before the first
release then gets no `credentialFiles`, and its moved credential documents
stop resolving until it runs a current agent.

**The third release drops those columns and tables.**

The API changes are breaking in the first release, and the CLI ships with its
server as ADR 26-11-02-152 did:

- `HarnessConfig` loses `saveBack` (and `HarnessCaptureSignIn` with it) and
  `configuredFiles`. `secrets` gains §1's fields, and `envOverrides` is added.
  The update body loses `configuredFiles`. The reset request loses
  `includeOverrides`. The project loses `harnessChangesExplained`.
  `SandboxEvent` loses `harnessChanges`, and the agent summary loses
  `harnessConfigCandidate`. `POST .../credentials` is added.
- The pool wire's `HarnessSecret` keeps its shape: the server strips §1's new
  fields before sending it. `envOverrides` travels inside `env` (§4).
  `ResolvedHarnessConfig` gains the `credentialFiles` declaration, and
  `SecretMetadata` gains `type`, `generation` and `providerClaims`. Each is
  sent only to a pool that said it takes it (§3).
- The status wait stops moving its version for a harness change (ADR
  26-11-09-062): nothing in a current agent publishes one.
- A client built before this one fails to decode a config with these fields
  changed. Disco changes with it.

The rolling upgrade is tested with an older pool and an older agent against
the first release, on a box with the bundle it was created with and on one
whose bundle was re-applied. In each, an existing box keeps its delivered
login, its restore loop keeps running, a login a person made inside it
survives the restore loop, and a new box on a migrated config starts signed
in on its first launch. An older pool that already takes `secretMetadata`
keeps creating and updating boxes. A sign-in on a config whose `.claude.json`
holds a person's settings beside a key keeps those settings.

## Alternatives rejected

- **Keep save-back and fix its bugs.** Each fix so far has been another rule
  about a file a vendor owns. A vendor release can add a field, a writer or a
  storage format without telling us, and every harness has to be fixed again.
  Writing configuration in is the half Discobox controls.
- **Declare the full flow in the bundle (ADR 26-11-19-641 §2).** A bundle
  that names URLs needs a client trust policy to decide which to follow
  (641 §3), and that policy can only approve grants the client knows. The
  client implements every protocol already. The bundle's URLs would be a
  second copy of Discobox's table, and a way for a bundle to point a
  browser, or the server's renewal of a refresh token, somewhere.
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
- **Keep `oauth` in the bundle, checked against the grant it names.** It
  works, but it keeps two copies of each grant's renewal endpoint and a rule
  that they agree. The server's table is the one copy, and the bundle has
  nothing left to get wrong.
- **Remove the whole document at a credential file on sign-in.** It closes
  the shadowing, but `.claude.json` and Copilot's `config.json` are mostly a
  person's settings, such as MCP servers and trusted folders, and a sign-in
  would delete them. Clearing only the declared credentials does the same for
  shadowing and keeps the settings.
- **Refresh an unsplit config to split it.** Refreshing re-resolves the
  bundle's tag, moves the digest, and upgrades a custom harness and its boxes
  nobody asked to change. Reading the recorded digest's manifest learns the
  bundle's paths without any of that.
- **Stop sending `saveBack` to an older agent, or recreate its box.** The
  first loses the older agent's credential documents, the second loses a
  running box's work. The stub command keeps both for one release.
- **Have the server read the claims from the `id_token`.** The client can send
  any `id_token` as easily as any claims, and nobody verifies its signature,
  so it adds no trust. The declaration's claim names bound what is stored
  either way.
- **Drop the old columns in the first or second release.** An older server in
  a rolling restart writes every column its model knows, and an older agent
  needs `saveBack` and a baseline (ADR 26-12-08-417 §7).
- **Drop `configured_files` once no row holds one.** It leaves the schema
  depending on the data, and a config whose manifest cannot be read would
  hold it forever. Splitting such a config without its bundle loses nothing.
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
- A config whose recorded manifest cannot be read by the second release
  holds its bundle's files as overrides from then on.
- The server API and the bundle format change in the first release. The pool
  wire and the box's runtime config change only behind capabilities. The
  first release still builds a capture baseline and ships a capture command
  that saves nothing and protects in-box logins, for agents from before it.
- Adding a login grant is a Discobox release, since the server renews with
  it. A third-party bundle can name only grants Discobox has. The CLI
  and Disco are released with the server.
- Each launcher gains the writing code that `capture.sh` and `*-normalize.cjs`
  held in reverse. It writes one shape from known inputs and reads nothing
  back.
- Delivery updates `harness/DESIGN.md`, `harness/REVIEW.md`, each harness's
  `DESIGN.md`, and `pkg/harnesscapture/DESIGN.md`, which goes with the package
  once `Route` and the credential-file types move.
- #1434 is about code this removes. #1475 §2 is replaced by this design; its
  §1 is independent.
