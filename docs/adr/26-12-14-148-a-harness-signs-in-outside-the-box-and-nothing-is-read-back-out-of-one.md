# 26-12-14-148 — A harness signs in outside the box, and nothing is read back out of one

- **Status**: Proposed (would supersede
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md),
  [26-10-30-775](26-10-30-775-a-user-can-force-save-a-reviewed-harness-candidate.md),
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md)
  and
  [26-11-04-711](26-11-04-711-a-reset-keeps-a-persons-harness-files-and-a-save-never-writes-them.md);
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md)
  §2 and §3, keeping §1's presentation;
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §1's "the person signs in there" and its kept configured overlay, §3's
  reset and §4;
  [26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md)
  §2's middle layer, `ConfiguredFiles`; and would amend
  [26-12-03-730](26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)
  §1 and §4, generalizing its launcher rule to every harness)
- **Date**: 2026-12-14
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)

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
- `sandbox-agent/terminal/capture.go` persists about 25 fields across six
  states held in plain strings, and `harness/capture/runtime.cjs` is 1,158
  lines that branch on the harness ID 68 times.

What a box needs from the control plane is narrower than what save-back
builds. Every credential a harness uses is already a project secret bound to
the config and delivered as a sentinel. ADR 0011 already renews an `oauth`
secret on the server. ADR 26-12-03-730 already lets Claude Code's launcher
write its login file from a bare binding. What is missing is a way to create
that secret without a box, and a place for a person's environment variables.

Where things are declared today:

- `harness.secrets` in each bundle's `image.json` names the variables a
  harness reads, with their routes and delivery (`model.HarnessConfigSecret`,
  `server/internal/model/model.go:469`). Claude Code, Codex and Copilot
  declare theirs there. omp, opencode and pi declare none there.
- `harness.saveBack.providers` names the same variables again, with renewal
  parameters (`oauth`), `typeRoutes`, `manualRoutes`, and for three of them a
  `signIn` (`pkg/harnesscapture/capture.go:39`). For omp, opencode and pi it
  is the only declaration.
- `saveBack.credentialFiles` names the paths whose `{"$secret": NAME}`
  objects the agent resolves to sentinels
  (`sandbox-agent/terminal/service.go:1123`) and the restore loop repairs
  (`sandbox-agent/terminal/secretfiles.go:116`). Every other file is literal
  (ADR 26-10-30-457).
- `signIn` is published on every config in `saveBack`
  (`api/openapi/server.yaml`, `HarnessCaptureSignIn`) and stripped before a
  pool sees it (`server/providers/poolruntime/agent_client.go:125`). No
  client reads it. No client runs a harness login: `cli/internal` has no
  sign-in command, and Disco lists those providers as "Signs in inside a box".
- `HarnessConfig.Env` is the bundle's, replaced on every snapshot. No layer
  holds a person's variables.

The grants that matter are few, and harnesses share them:

| Grant | Protocol | Used by |
| --- | --- | --- |
| `anthropic` | Browser authorization with PKCE, code pasted back | Claude Code `CLAUDE_CODE_OAUTH_TOKEN`, omp `OMP_ANTHROPIC_CREDENTIAL`, pi `PI_ANTHROPIC_CREDENTIAL` |
| `openai` | Codex's device protocol | Codex `CODEX_OAUTH_TOKEN`, omp `OMP_OPENAI_CODEX_CREDENTIAL`, opencode `OPENCODE_OPENAI_CREDENTIAL` |
| `github` | GitHub's device flow, not renewed | Copilot `COPILOT_GITHUB_TOKEN` |
| `xai` | Device code | omp `OMP_XAI_OAUTH_CREDENTIAL`, opencode `OPENCODE_XAI_CREDENTIAL`, pi `PI_XAI_CREDENTIAL` |

The variables sharing a grant already declare the same client ID and token URL
in their `oauth` blocks.

## Decision

**A person signs in to a harness from a client, outside any box. The client
runs the login, stores the result as a project secret and binds it to the
harness config. Each launcher writes its harness's credential storage from
the bound sentinel. A person sets default files and environment variables on
the config. Nothing reads configuration out of a box, and save-back is
deleted.**

### 1. A harness declares its credentials once, in `harness.secrets`

`harness.secrets` becomes the one declaration of a credential variable.
`saveBack.providers` is folded into it, and `saveBack` is removed from the
bundle format. Each entry keeps its current fields (`name`, `required`,
`oneOfGroup`, `delivery`, `rejectionScope`, `routes`) and gains:

- `label`: what a person picks, such as "Anthropic API key" or "Claude
  subscription". Bounded plain text.
- `types`: `token`, `oauth` or both, as the provider declared.
- `login`: the grants that produce this credential, by name (`["anthropic"]`).
  Absent means the variable takes a key only.
- `typeRoutes` and `manualRoutes`, moved unchanged from the provider.

A provider's `id`, `host`, `multipleAccounts`, `oauth` and `signIn` are not
carried. They existed for capture to validate and name what it read, and for a
client to start a login from bundle data. The renewal parameters a server
needs are on the secret's value (§2), where ADR 0011 already reads them.

omp, opencode and pi declare their provider variables here with `delivery:
file`, `required: false`, so declaring them changes no box's environment or
signed-out status.

A harness also declares `credentialFiles`, moved out of `saveBack`: each a
home-relative path and the JSON paths of the credential values in it. These
are the only files whose `$secret` objects resolve (ADR 26-10-30-457 is
unchanged) and the only files the restore loop repairs (§5).

Registration validates the shape: a `login` names grants by a bounded
identifier, not URLs. An unknown name is not an error. A client that does not
know it offers the key prompt only, or nothing for an `oauth`-only variable.

### 2. A client runs the login from its own grant table

A grant's protocol, endpoints, client ID, scopes and token request encoding
live in the client, keyed by the grant's name, and in no bundle. The four
grants in Context are the table. Supporting another grant is a client change.

A client offers, for a harness config, every variable in its `secrets`: a
sign-in for each `login` grant it knows, and a key prompt for each variable
that takes `token`. A harness with both kinds offers both. The same grant on
two harnesses runs the same code.

A completed login creates one project secret, through the existing secret API:

- Type `oauth` with the access token, refresh token, the grant's token URL,
  client ID and encoding, and the access token's expiry. A grant that is not
  renewed, `github`, makes a `token`.
- `scopes` and `subscriptionType` as the grant returned them (ADR
  26-12-03-730), and `account`: the non-secret identity claims a harness
  needs to address its backend, such as Codex's `chatgpt_account_id`,
  `chatgpt_plan_type` and email. `account` is a bounded string map on
  `model.SecretValue` and `model.SecretOAuth`, never a credential, carried
  forward on renewal like the scopes.
- Routes copied from the variable's declaration: `typeRoutes` for the
  secret's type when present, else `routes`, as save-back did.

The client then binds the secret to the harness config at the variable's
name. A variable already bound moves to the new secret. The previous secret
stays a project secret, and the client says so and offers to delete it when
nothing else binds it. A sign-in on a variant binds to the variant, which
keeps its own account (ADR 26-11-04-426). A key goes the same way as a
`token` secret.

The server takes no part in the login and gains no login endpoint. It
validates the secret as it validates any other.

The CLI and the console share one Go implementation of the grant table and
its three protocols, in the `cli` module. Disco implements the same table, or
runs the CLI's, and produces the same secret. Which of those it does is
Disco's decision.

The client's own table is the trust boundary ADR 26-11-19-641 §3 had to build
a policy for: a bundle cannot send a person's browser or tokens anywhere,
because it names a grant and never a destination. The client still refuses
HTTP redirects on its token requests and sends nothing but the protocol's
fields.

### 3. Each launcher writes its credential storage from the bound sentinel

ADR 26-12-03-730 §4 becomes the rule for every harness with a `login` or a
key: before each launch, the launcher writes the harness's credential storage
from the sentinel context (`harness-sentinels.json`), which carries each bound
variable's sentinel, type, scopes, plan and `account`.

| Harness | Writes |
| --- | --- |
| Claude Code | `.claude/.credentials.json` and `.claude.json`'s key, as today |
| Codex | `.codex/auth.json`, with an unsigned `id_token` built from `account` |
| Copilot | Nothing: `COPILOT_GITHUB_TOKEN` is delivered in the environment |
| omp | `omp auth import` of entries built from each bound provider variable |
| opencode | `opencode auth import` of `cred_discobox_<provider>` entries |
| pi | `.pi/agent/auth.json` entries for each bound provider variable |

A delivered credential document at one of the harness's `credentialFiles`
wins over the launcher's own, as ADR 26-12-03-730 §4 already rules. That is
how a config migrated in §6 keeps working before anyone signs in again.

The agent publishes the sentinel context itself. Today the capture manager
does (`captureManager.publishSentinelContext`), and that code is deleted.

### 4. A person sets files and environment variables on the config

Files stay in `FileOverrides` (ADR 26-11-04-028). The CLI and the console
create and edit them per harness, as they do now.

A file at one of the harness's `credentialFiles` may hold `$secret` objects
naming a variable the harness declares. The server validates that on create
and update: the object is exact, the name is declared, and it appears only at
a declared credential path. Anywhere else the object is literal text, as
ADR 26-10-30-457 has it. The reference gives the box the sentinel only, the
same sentinel every box already gets for that binding, so allowing it exposes
nothing new.

Environment variables get a new person's layer,
`HarnessConfig.EnvOverrides`, a column of its own beside `Env` as `Egress` sits
beside `ImageEgressHosts`:

- A bundle snapshot, a refresh and a re-pin never read or write it. A variant
  does not inherit it. A project copy copies it.
- `envOverrides` on create and update replaces the set. The CLI adds,
  replaces and removes one name at a time.
- It holds plain values. A name the harness declares in `secrets` is refused,
  as is a name starting `DISCOBOX_`. Values are stored and shown unsealed.
- It travels to the pool as `envOverrides` on `ResolvedHarnessConfig` and is
  written into the runtime layer's `Env`, beneath the sandbox's own create
  environment. `sandboxconfig.mergeEnv` already lets the runtime layer win by
  name over the bundle's `Env`. The pool's proxy variables are merged last and
  still win.

Hiding a variable the bundle sets is deferred, as hiding a bundle file is
(ADR 26-11-04-028 §7), with the same condition: someone needs it.

Reset (`POST .../reset`) clears `FileOverrides` and `EnvOverrides` and leaves
bindings alone. `includeOverrides` goes: with no saved layer, there is
nothing else for a plain reset to remove.

### 5. A login made inside a box stays in that box

A person may still sign in through the vendor CLI inside a box. Nothing reads
it, saves it or replaces it:

- The restore loop stays, for ADR 0059's case: a harness that cleared its
  login after a 401. It rewrites a declared credential file only when the
  file is missing, or every declared credential value in it is empty, absent
  or a sentinel the box was delivered before. A file holding any other value
  is an in-box login, and the loop leaves it.
- A launcher writes its storage only where ADR 26-12-03-730 §4 lets `init`
  write: a file that is absent, holds a known old sentinel, or is unchanged
  since the launcher last wrote it. An import into omp or opencode adds or
  updates only Discobox's own entries and never logs out or deletes another.
  Whether opencode makes Discobox's entry active over an in-box login when the
  binding changes is each harness's `DESIGN.md` to state; it may not happen on
  a launch where nothing was rebound.
- `harness-capture.lock` stays, held by the three Discobox writers that
  remain: the installer, the restore loop and the launcher. The vendor CLI
  still does not take it, and the rules above, not the lock, are what keep an
  in-box login.

ADR 0011 §2's control plane as the only refresher holds again for a login
made outside a box: no box ever holds its refresh token. ADR 26-10-26-573 §5's
accepted race ends with it. An in-box login is the vendor CLI's own grant and
renews itself.

### 6. Saved data moves once, and keeps reaching boxes

A migration on startup, in place:

- For each config whose `FileOverrides` is set, each `ConfiguredFiles` entry
  is added to `FileOverrides` unless that set already holds the path. Then
  `ConfiguredFiles` is cleared. Each config moves its own entries. A
  variant's moved files are its own, and a parent's never shadow them, since
  a variant does not inherit `FileOverrides`.
- A config whose `FileOverrides` is still NULL has not been split
  (ADR 26-11-04-028 §6), and setting the set would end that split and lose the
  person's files still in `Files`. Its `ConfiguredFiles` stay where they are,
  and `splitFileOverrides` adds them beneath the person's files when it runs.
  Until then the server merges them into the files it sends the pool, so the
  pool wire carries `fileOverrides` alone.
- Each secret in `ConfiguredSecretIDs` keeps its binding and becomes an
  ordinary project secret. The column is dropped, so a reset no longer
  deletes these secrets.
- `saveBack`, the capture tables (`server/internal/store/harness_capture.go`)
  and the project's `harnessChangesExplained` are dropped.

The `configured_files` column is dropped by the first release whose startup
finds no row holding one.

The migration is tested on a database from the last release that shipped
save-back, with a saved login and settings on a built-in, a variant, and a
config that was never split.

### 7. The capture code and its API are deleted

The issue lists the code. The API changes are breaking, and the CLI ships
with its server as ADR 26-11-02-152 did:

- `HarnessConfig` loses `saveBack` (and `HarnessCaptureSignIn` with it) and
  `configuredFiles`. `secrets` gains §1's fields and `envOverrides` is added.
  The update body loses `configuredFiles`.
- The harness-changes endpoints, the pool agent's relay and the pool wire's
  `saveBack` and `configuredFiles` go.
- A client built before this one fails to decode a config with these fields
  changed. Disco changes in step and is checked first.

A running box from before the upgrade keeps an older agent until it is
recreated. How it keeps resolving its credential documents once the pool
stops sending `saveBack`, which today carries `credentialFiles` to the agent,
is open: the implementation settles it and tests it on a box created before
the upgrade. That box must not lose its delivered login.

## Alternatives rejected

- **Keep save-back and fix its bugs.** Each fix so far has been another rule
  about a file a vendor owns. A vendor release can add a field, a writer or a
  storage format without telling us, and every harness has to be fixed again.
  Writing configuration in is the half Discobox controls.
- **Declare the full flow in the bundle (ADR 26-11-19-641 §2).** A bundle
  that names URLs needs a client trust policy to decide which to follow
  (641 §3), and that policy can only approve grants the client knows. The
  client implements every protocol kind already. So the bundle's URLs add a
  second copy of the client's table and a check that the copies agree, and
  let a bundle point a browser somewhere. A name is enough.
- **Run the login on the server.** It puts a refresh token's first use and a
  browser callback on the control plane, and needs a login endpoint and its
  state. The client already holds a person's session to create the secret.
  The issue asked that the server stay out.
- **Have the server render a credential document for each binding.** ADR
  26-12-03-730 rejected it: the restore loop would own a file that is not part
  of the config, and the formats are each harness's. The launchers already
  know them.
- **Leave the moved credential documents out of `FileOverrides`.** A
  document carries what a bare binding cannot yet, such as Codex's account
  claims and omp's several accounts per provider, for secrets saved before
  `account` existed. Dropping them would sign boxes out on upgrade.
- **Keep `ConfiguredFiles` as a layer a person edits.** It is the same as
  `FileOverrides` with a different reset rule. Two layers a person writes
  would bring back ADR 26-11-04-711's question of which one a write goes to.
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
- The pool wire, the server API and the bundle format change together. The
  CLI and Disco are released with the server.
- Each launcher gains the writing code `capture.sh` and `*-normalize.cjs`
  held in reverse. It is smaller: it writes one shape from known inputs and
  reads nothing back.
- Delivery updates `harness/DESIGN.md`, `harness/REVIEW.md`, each harness's
  `DESIGN.md`, and `pkg/harnesscapture/DESIGN.md`, which goes with the package
  once `Route` and the credential-file types move.
- #1434 is about code this removes. #1475 §2 is replaced by this design; its
  §1 is independent.
