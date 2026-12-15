# 26-12-15-357 — A person signs in to a harness from a client, and that sign-in wins in every box on its config

- **Status**: Proposed (would supersede
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md)
  §2, and §3 and §4 as they apply to `signIn`, keeping §1;
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md)
  §2, keeping §1, and narrow its §3 for the claims a harness declares;
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §1's rule that a person signs in inside the box and saves the login from
  there, keeping the rest of §1 and §2 to §4; would amend
  [26-12-03-730](26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)
  §2's gate for the fields added here, and §4, which every launcher follows
  for a client sign-in; and
  [0059](0059-a-rejected-swapped-credential-is-retried-once.md)'s restore
  loop, which leaves out an entry this ADR gives to the launcher and merges
  instead of replacing a file; would narrow
  [0021](0021-upgrade-is-a-re-pin-and-preserves-power-state.md) §3 for a
  suspended box a sign-in upgrades (§7),
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md)
  §3 and
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md)'s
  overwrite rule, for a save that would replace a client sign-in (§5); keeps
  of 26-11-19-641 §3 only its rules for a client's own login requests, which
  §4 restates; would narrow
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §1 and [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md) §1 for a client sign-in's secret, whose routes a sign-in
  replaces and whose `allowRaw` it clears (§4),
  [26-09-25-122](26-09-25-122-a-token-may-expire-and-suggest-the-command-that-renews-it.md)
  for a key sign-in, which takes no lifetime (§4), and 26-10-27-880 §2's
  "narrowest binding wins",
  [26-11-04-389](26-11-04-389-a-lead-binds-secrets-within-its-delegation.md)
  and
  [26-11-19-927](26-11-19-927-a-person-may-rebind-a-boxs-variable-to-another-secret-and-the-sentinel-stays.md),
  at a variable with a client sign-in (§5), and
  [26-12-07-505](26-12-07-505-defer-stopped-sandbox-upgrades.md)'s deferral
  and its manual-project rule for a box a sign-in re-pins (§7); and reverses `harness/REVIEW.md`'s rule that a launcher
  rewrites only a credential file it can prove is its own, for a client
  sign-in's entry (§5))
- **Date**: 2026-12-15
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)
- **Relates to**:
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md),
  save-back, which otherwise keeps working beside this until #2500 removes it;
  [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md), whose
  server-side renewal this keeps;
  [26-11-04-028](26-11-04-028-a-persons-harness-files-are-their-own-layer-and-a-bundle-refresh-never-writes-it.md),
  whose layer the environment layer copies;
  [26-11-04-772](26-11-04-772-built-in-harness-credentials-have-explicit-provider-destinations.md),
  whose route narrowing reaches a client sign-in;
  [26-11-24-519](26-11-24-519-an-agent-bundle-declares-the-sandbox-json-versions-it-reads-and-the-pool-writes-one-it-reads.md),
  whose agent bundle label is the model for §8's gate; and
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md),
  whose member leases §8 reads.

## Context

Since ADR 26-11-02-152 removed configure, a login reaches every box on a
harness config only one way. A person signs in inside one box, and save-back
(ADR 26-10-26-573) offers the login as a candidate to save for the config.
#2408 wants a person to sign in from the CLI, the console or the desktop app
instead, and to set default files and environment variables on a harness
config. Removing save-back, migrating what it saved and deleting the capture
code are #2500, which starts once this ships. Until then save-back keeps
working beside the new sign-in.

Two earlier proposals for #2408 (#2495 and #2499) were closed after review.
#2408 lists four security invariants drawn from those reviews, and this ADR
holds each one:

1. A token goes only where the server says.
2. A sign-in made outside the box wins.
3. A person's own files are left alone.
4. Older pools and agents are gated.

§9 maps each invariant to the sections that hold it and the test that checks
it.

On `main` at `55591860c`:

- A bundle declares the variables a harness reads in `harness.secrets`
  (`model.HarnessConfigSecret`: `name`, `required`, `oneOfGroup`, `delivery`,
  `rejectionScope`, `routes`). Claude Code, Codex and Copilot declare theirs.
  omp, opencode and pi declare none, so a variable bound to them is exported
  into the box's environment, where no launcher reads it.
- `harness.saveBack.providers` declares each variable again for capture, with
  `types`, `typeRoutes`, `manualRoutes`, `multipleAccounts`, renewal
  endpoints in `oauth`, and for three providers a `signIn` that names login
  endpoints (`pkg/harnesscapture/capture.go`). No client reads `signIn`, and
  `server/providers/poolruntime/agent_client.go` strips it before a pool
  sees it.
- Renewal reads `TokenURL`, `ClientID` and `TokenRequestEncoding` from the
  sealed secret value (`server/internal/resources/secrets/oauth.go`).
  Capture copies the bundle's `oauth` into each secret it saves
  (`applyCapturedCredential`, `harnessconfigs/capture.go`), so a bundle
  chooses where a saved login renews. Every built-in declares the same client
  ID and token URL for a grant wherever the grant appears.
- `ConfiguredSecretIDs` lists the secrets save-back created for a config. A
  reset deletes them (`harnessconfigs/reset.go`). The refusal listing shows
  a refused login on every box of the config that owns it
  (`store.harnessSecretOwners`). A bundle upgrade narrows their routes
  (`syncConfiguredSecretRoutes`).
- A saved login reaches a box as a credential document: a file in
  `ConfiguredFiles` at a credential path with `{"$secret": NAME}` at each
  credential field. The installer resolves it at terminal create and revive
  (`pkg/harnesscapture/resolve.go`). The restore loop rewrites it every 30
  seconds once the file on disk lacks one of its sentinels
  (`sandbox-agent/terminal/secretfiles.go`). A reference to a variable with
  no sentinel fails the install.
- A box's harness files sit in `sandbox.json`, written when its container is
  built and kept when its pins move in place
  (`pool-agent/sandboxruntime/runtime.go`). Sentinels and ADR 26-12-03-730's
  secret metadata reach a running box live, in its runtime config.
- Claude Code's launcher already writes `.claude/.credentials.json` from the
  sentinel context for a bound `CLAUDE_CODE_OAUTH_TOKEN` with no document
  (ADR 26-12-03-730 §4). No other launcher writes a credential from the
  sentinel context. Capture publishes that context
  (`publishSentinelContext`, `sandbox-agent/terminal/capture.go`).
- The pool wire's `SecretMetadata` (`pool-agent/api/openapi/pool.yaml`) and
  the box's `SandboxSecretMetadata` (`api/openapi/sandbox.yaml`) refuse a
  field they don't know. The server sends `secretMetadata` only to a pool
  that reports it. The pool sends it only to a box whose status has reported
  it, which can be after the box's first launch. The pool reads a box's
  agent bundle label before the box starts, to choose the `sandbox.json`
  version (`assetcache.Cache.AgentReads`).
- `HarnessConfig.Env` is the bundle's, replaced on every snapshot.
  `FileOverrides` is a person's (ADR 26-11-04-028).

The OAuth logins the issue lists come from four grants:

| Login provider | Login protocol | Variables |
| --- | --- | --- |
| `anthropic` | Browser authorization with PKCE, code pasted back | Claude Code `CLAUDE_CODE_OAUTH_TOKEN`, omp `OMP_ANTHROPIC_CREDENTIAL`, pi `PI_ANTHROPIC_CREDENTIAL` |
| `openai` | Codex's device protocol | Codex `CODEX_OAUTH_TOKEN`, omp `OMP_OPENAI_CODEX_CREDENTIAL`, opencode `OPENCODE_OPENAI_CREDENTIAL` |
| `github` | GitHub's device flow, not renewed | Copilot `COPILOT_GITHUB_TOKEN` |
| `xai` | Not yet checked against a vendor CLI. Renewal at `https://auth.x.ai/oauth2/token`, form encoded, as omp, opencode and pi declare | omp `OMP_XAI_OAUTH_CREDENTIAL`, opencode `OPENCODE_XAI_CREDENTIAL`, pi `PI_XAI_CREDENTIAL` |

## Decision

**A person signs in from a client, which runs the login and sends the tokens
to one server route. The server stores them in a secret bound to the harness
config and marks it as a client sign-in. Where its refresh token goes comes
only from the server's registry of login providers. A box learns which
variables carry a client sign-in from its live secret metadata. Its agent
then leaves that variable out of every delivered credential document, and
the harness's credential writer writes that variable's entry before every
launch and whenever the sign-in changes. No stored file is
edited. A person also sets environment variables on the config, in a layer
of its own.**

### 1. The server keeps a registry of login providers

The root module's `pkg` holds one Go table of login providers, keyed by name.
The four providers in Context are its first entries. Each entry has three
parts:

- Renewal: token URL, client ID and token request encoding. `github` has
  none, so its tokens are never renewed. An entry also lists the token URLs
  it was known by before, starting with the ones today's built-in bundles
  declare, so a saved login still matches the entry after its URL changes.
- Login: the protocol (`pkce-paste`, `device-code` or `codex-device-code`,
  as ADR 26-11-19-641 §2 defines them), its endpoints, the client ID, the
  scopes and the redirect URI.
- Access routes: the hosts and paths an access token from this provider may
  be sent to, such as `api.anthropic.com`, `claude.ai` and
  `mcp-proxy.anthropic.com` for `anthropic`. A bundle's routes for a
  variable's `oauth` type must fall within its provider's access routes, and
  registration refuses a declaration that reaches past them. A third-party
  bundle that names `anthropic` therefore can't send a subscription's access
  token to a host of its own.

An entry can have its renewal half before its login half. `xai` starts that
way, so a saved xAI login keeps renewing, and its login half is deferred.
Every entry's endpoints are checked against the vendor CLI when the entry is
written.

Supporting a new login provider is a Discobox change, never a bundle change.
The server publishes each entry's login half read-only at
`GET /login-providers`, so a client outside this repository, such as the
desktop app, runs the same protocol with the same client ID. The CLI and the
console read the table directly.

### 2. A refresh token goes only to the registry's endpoints

A secret gains two columns:

- `login_provider`: the registry entry it renews through.
- `harness_made`: true when a sign-in route (§4) or a save-back capture
  created it.

When the server renews an OAuth secret, it picks the endpoints by these
rules, in order:

1. A secret with a `login_provider` renews to that entry's endpoints, read
   from the table at each renewal.
2. A harness-made secret with no `login_provider` renews to the registry
   entry whose client ID equals the one its sealed value holds and whose
   current or former token URLs include the sealed token URL. The server
   records that entry in `login_provider`, and in the same write applies
   §1's bound: routes that reach past the entry's access routes are
   narrowed to them, and the server logs it. So a login an older server
   captures during a rolling restart, with a bundle's own routes, is
   bounded at its first renewal by a current server. With no such entry
   it is not renewed. Its access token works until it expires. The secret
   then reads as needing a new sign-in, and its holders see the refusal as
   any refused renewal shows today (ADR 0132).
3. Any other secret renews to the endpoints in its sealed value, as today.
   A person typed those through the secret API. No bundle chose them.

A secret counts as harness-made when `harness_made` is set, or when any
config in its project lists it in `ConfiguredSecretIDs`. The second test
covers a secret that an older server's capture creates during a rolling
restart, which no older server marks. The first release's startup sets
`harness_made` on every secret any config lists, and records `login_provider`
for each one that rule 2 matches, with rule 2's route bound, so a later
change to an entry's URLs can't leave a saved login unmatched. The sweep
runs at every start; it is idempotent. It writes each secret holding the
`secret-renewal/<secret>` lease, and then only `harness_made`,
`login_provider`, the routes and `RouteConstraints`, without moving the
secret's revision or writing its value, so it can neither put back a
refresh token a renewal spent nor make a renewal drop its new pair. Rule 2's
own write is part of the renewal, under the same lease. A login captured before the release
for a third-party host then stops reaching that host. Invariant 1 puts the
registry's routes over a working third-party login. A sign-in (§4) sets `harness_made` before the
secret leaves `ConfiguredSecretIDs`, so a secret stays harness-made after
that.

Capture stops copying a bundle's `oauth` into a secret. A captured OAuth
login takes the registry entry that rule 2 matches against the save-back
provider's declared `oauth`. That covers numbered variables such as
`OMP_ANTHROPIC_CREDENTIAL_2`, and configs whose declarations (§3) are not yet
snapshotted. The secret records that entry in `login_provider`, and its sealed
value takes the entry's endpoints. The bundle's values only pick an entry and
are never a destination. §1's bound applies to the captured secret too:
capture refuses to save an OAuth login whose save-back provider's routes
reach past the matched entry's access routes, and reports the refusal as any
refused save shows today. A captured OAuth login whose provider matches no
entry is saved as a `token` holding its access token, with no refresh token,
as omp's capture already saves a login the control plane can't renew. No
code path takes a token URL, a client ID or an encoding from a bundle, and the
route in §4 takes none from its request.

A sign-in also writes the registry's endpoints into the sealed value, so an
older server that renews the secret sends its refresh token to the same
place. An older server renews the secrets it saved from the endpoints in
their sealed values, as it always has, until it stops. For a built-in those
are the registry's own. The first release's server can't change what an older
server does.

One case stays outside these rules. A secret that save-back created for a
custom config deleted before this release is in no config's
`ConfiguredSecretIDs` and was never marked. If it is still bound somewhere and
its bundle declared endpoints that match no registry entry, it keeps renewing
to those endpoints. The startup sweep logs every OAuth secret whose sealed
endpoints match no registry entry and that is not harness-made, so an
operator can find it. #2500's migration takes up such secrets.

### 3. A harness declares its credentials in `harness.secrets`

Each `harness.secrets` entry gains these fields:

- `label`: what a client shows, such as "Anthropic API key" or "Claude
  subscription". Bounded plain text.
- `types`: `token`, `oauth`, or both.
- `login`: the name of a registry entry, such as `anthropic`. Registration
  refuses a name the server's registry lacks. A variable with `login` takes a
  sign-in. A variable whose `types` holds `token` takes a key.
- `typeRoutes`: routes for one type, where they differ from `routes`. For
  example, `OPENCODE_OPENAI_CREDENTIAL` takes `api.openai.com` for a key and
  `chatgpt.com` for a ChatGPT login.
- `claims`: the names of the non-secret values a sign-in records and the
  launcher needs. Codex declares `chatgpt_account_id`, `chatgpt_user_id`,
  `chatgpt_plan_type`, `chatgpt_account_is_fedramp` and `email`, which its
  saved documents carry today. Absent means none.

Nothing in a declaration names an endpoint. The `signIn` that ADR 26-11-19-641
§2 put on save-back providers is ignored, and #2500 deletes it with
`saveBack`.

omp, opencode and pi declare their provider variables here, each with
`delivery: file` and `required: false`. omp's declare `types: token` and no
`login` while its OAuth sign-in is deferred, since its writer writes keys
only. A `delivery: file` variable's `types` and `login` are what the
harness's credential writer (§5) writes for it. Registration refuses
`types` or `login` on a `delivery: file` variable of a bundle that doesn't
declare a writer. A variable delivered in the environment, as Copilot's
are, needs no writer. A bound provider variable then stops
reaching the box's environment, where nothing reads it.

The server stores these fields in a table of their own,
`harness_credential_declarations`, keyed by bundle manifest digest, holding
each digest's declarations by variable name and its `harness.credentialEnv`
list (§6). Every snapshot a current server
takes (registration, seeding, a refresh, a variant's inheritance) writes the
row for its digest. A row is kept while any config or box pins its digest.
A config's declarations are the row for its current digest, and a box's are
the row for the digest it is pinned to, so a refresh that moves the config
leaves every box's own declarations in place. The API shows a config's
declarations inside each `secrets` entry.

An older server rewrites the `secrets` column from its own struct and drops
fields it doesn't know. It never writes a table its model lacks, so it can't
erase these. A digest that an older server snapshotted during a rolling
restart has no row. The first current server that needs the row reads the
digest's manifest labels from the bundle's registry and writes it. Until then
clients offer no sign-in for a config at that digest, and a box pinned to it
counts as unable (§7).

### 4. A client runs the login, and one route stores it

A client offers, for each variable a harness config declares, a sign-in where
it has `login` and the client knows that protocol, and a key prompt where its
`types` holds `token`. A harness with both kinds offers both. Before a sign-in
starts, the client shows the hosts the access token will be sent to: the
variable's declared routes for the type.

The client sends the result to
`POST /projects/{projectId}/harness-configs/{harnessConfigId}/credentials`.
The request carries:

- the config revision the client read;
- the variable's name and the type;
- for an OAuth login, the login provider's name, the access token, the
  refresh token and the access token's expiry, and the `scopes` and
  `subscriptionType` the provider returned;
- for a key, the key;
- the values of the claims the variable declares, decoded by the client from
  the provider's response;
- ADR 26-11-19-219 §3's display `account` and `plan`;
- once the person has confirmed §7's list, the IDs of the boxes on it.

It carries no token URL, client ID, encoding or routes. The API schema refuses
unknown fields.

Who may call it follows ADR 26-11-19-219 §2's rule: a directly authenticated
user with authority to edit the config. A sandbox, a pool and an
issuer-asserted user are refused, so no box can write a login that every box
on its config receives.

Before it opens a transaction, the server resolves what §7's check needs
from outside the database: the declarations of every harness bundle digest
the config's boxes are pinned to or booted (§3), the label of every agent
bundle they booted (§7), and each box's re-pin target: the current release,
its resolution for the box as `UpgradeSandbox` resolves it, and that
release's agent label. The transaction then reads only rows. If it meets a
box or digest the pre-read didn't resolve, it rolls back and the server
repeats the pre-read, at most three times, then answers a retryable
conflict. A registry read never runs while the transaction holds the config,
which blocks every box insert on the config, or holds a secret, which blocks
its renewal.

Then the server, in one transaction:

- Refuses the request while §8's version gate is closed.
- Takes the config `FOR UPDATE`, then the rows of the boxes it will write (a
  re-pin, a minted sentinel) in ID order, then the secrets it touches in ID
  order. Binding create already locks a box before a secret
  (`lockBindingTarget`, `store/secret_bindings.go`). It refuses the request with a
  conflict when the config's revision has moved. It writes a re-pin under
  the sandbox row lock without the in-process `powerLock`, as
  `recordAutomaticRepin` does, so a power operation that holds `powerLock`
  and waits on the row can't deadlock against it.
- Checks that the config declares the variable, the type, the login provider
  for that variable, and each claim name. Each claim is a string of at most
  1 KiB or a boolean, and a request carries at most 16. It refuses an access
  token, a refresh token, a key or a claim equal to any sentinel issued in
  the project, as ADR 26-11-19-219 §2 does.
- Checks §7. It builds the list of boxes to upgrade. If the list is not empty and differs from the
  IDs the request carries, it answers with the list and writes nothing. A box
  that arrives on the config after the person saw the list is never restarted
  without being shown.
- Updates in place a harness-made secret bound at the variable: an earlier
  client sign-in, or a login save-back saved for this config, that no other
  binding holds. Type and account may differ. One that another binding also
  holds is treated as a secret a person bound by hand, below, and leaves
  `ConfiguredSecretIDs`, so a sign-in never changes what another config or
  box receives. The secret keeps its ID and binding. It takes the new
  value, `login_provider` and `signed_in_harness_config_id`, and leaves
  `ConfiguredSecretIDs`. Its routes are replaced outright by the
  declaration's for the type, and its `RouteConstraints` are cleared. An
  OAuth sign-in's routes stay within its provider's access routes. A key
  sign-in has no provider, and its routes are bounded by the declaration's
  `token` routes. Save-back's route write
  (`RestrictRoutes`) can't be used, since it narrows the existing routes:
  opencode's OpenAI variable routes a key to `api.openai.com` and a ChatGPT
  login to `chatgpt.com`, and the intersection reaches neither. The update
  clears `allowRaw`. The only binding it can meet is the config's own at
  the variable, and it rewrites that binding instead of deleting it, to the
  shape `bindHarnessSecret` writes (`harnessconfigs/secrets.go`): use only,
  with no `Raw`, routes of its own, expiry or delegation. So the sign-in
  keeps its binding, and the binding never lapses. The write bumps the secret's revision, so a
  renewal that read the old value can't store over it. Its holders are
  marked for the new value generation (#1022).
- Mints each holder's sentinel again when the new value's sentinel format
  differs from the one the holder's sentinel was minted from, as a key's
  differs from an OAuth token's (`bindingplan.KeepsSentinel`). Today a box's
  sentinel is minted again only when its secret ID changes
  (`sandboxes/secrets.go`), so an in-place change from a key to OAuth would
  leave every existing box sending a key-shaped sentinel for an OAuth login,
  and a relaunch wouldn't change it. The sentinel is kept only when the new
  value's format template is identical to the one it was minted from, and
  the proxy then swaps the new value under it at the next request. Inferred
  templates record a token's prefix and segment lengths
  (`pkg/secretformat/infer.go`), so a JWT, as Codex's and OpenAI's logins
  are, almost always mints a new sentinel.
- Treats two holder rows `KeepsSentinel` would otherwise keep as changed. A
  row with an empty format, minted before formats were recorded, is minted
  again when the sign-in changes the secret's type, both here and when the
  branch below re-points the row to a new secret, where the materializer
  today keeps a row with an empty format (`sandboxes/secrets.go`). And the
  in-place update
  clears the secret's `FormatSet`, so its format is read from the new value,
  not kept from a person's override that described the old one.
- Otherwise, with nothing bound at the variable or a secret a person bound by
  hand, it creates a secret with `harness_made`, `login_provider` for an OAuth
  login, and `signed_in_harness_config_id` set to the config. Its routes are
  the declaration's for the type. The server then moves the variable's use
  binding to it, in the same shape. A secret a person bound by hand is unbound here and kept.
- Leaves the config's bindings at the variable's `oneOfGroup` siblings and
  numbered forms, such as `OMP_ANTHROPIC_CREDENTIAL_2`, stored. The resolver
  skips them while the sign-in lasts (§5), and they apply again after a
  sign-out, so a sign-in deletes no saved login at a sibling or numbered
  form. A saved login at the variable itself is replaced in place, above.
- Writes the config through its revision-checked update, marks its boxes
  for secret delivery, and marks the config dirty (`MarkDirtyTx`), all in
  the transaction.

The route writes no file. A client that can't tell whether its request
landed reads the config again. It signs in again rather than resending a
refresh token the server may already have spent. The route's request body is
never logged, traced or written to audit. Audit records the actor, the config,
the variable, the type and the provider's name.

`DELETE .../harness-configs/{harnessConfigId}/credentials/{name}` signs a
variable out. It unbinds the variable and deletes the client sign-in secret
if no other binding holds it.

The secret records the variable beside the config, in
`signed_in_env_name`. Only this route and a project copy (§8), which points
it at the copied config, set the two. Only the config's binding at that
variable counts as the sign-in, and a binding update refuses a change of
its `envVar` or `use`. Another binding of the same secret on the config,
at another variable, is an ordinary binding. Whenever the secret
stops being the config's binding at that variable, the server clears it in
the same transaction: a sign-out that keeps a secret another binding holds,
a re-sign-in that leaves the old secret held elsewhere, a person unbinding
the variable through the binding API, and the config's deletion. A secret
bound back onto the config later is then a secret a person bound by hand.

A sign-in's claims are stored in the sealed value, beside the `scopes` and
`subscriptionType` it already records (ADR 26-12-03-730), so a project copy
keeps them with the value. Besides this route, only renewal writes a
sign-in's value, and it carries the claims forward. The secret API refuses
every other value write to a client sign-in's secret, `RefreshSecret`
(`POST .../secrets/{id}/refresh`) on a key included, so no value is stored
under another account's claims. A person rotates a signed-in key by signing
in again. A key sign-in drops `TTL`, `RefreshCommand` and `ValueExpiresAt`
(ADR 26-09-25-122), whether it creates the secret or updates one in place,
and a secret update refuses them on it, so a key sign-in never opens a
refresh request that only `RefreshSecret` could answer. A binding update
refuses `Raw`, routes, an expiry or delegation on a sign-in's config
binding.

A client sign-in secret is held to its provider. A secret update refuses
routes that reach past the provider's access routes (§1), or for a key
sign-in past the declaration's `token` routes, and refuses
`allowRaw` on it, since a raw handover gives the access token to the box
itself. It appears in the refusal listing for every box of its
config, as a secret in `ConfiguredSecretIDs` does. `harnessSecretOwners`
reads `signed_in_harness_config_id` too. A bundle upgrade narrows its routes,
as ADR 26-11-04-772 narrows a saved secret's, but with the §3 declaration's
routes for the secret's type (`typeRoutes`), not the plain `routes` that
`syncConfiguredSecretRoutes` applies today, so a refresh never narrows an
opencode ChatGPT sign-in by the key's `api.openai.com`. A reset leaves it alone. A
reset takes back what boxes saved, and a client sign-in is not that. Deleting
the config deletes each of its client sign-in secrets that no other binding
holds.

The server never runs the login. It receives no authorization code and calls
no provider endpoint until it first renews. The CLI and the console share one
Go implementation of the three protocols, in the `cli` module, over the table
in `pkg`. A client refuses HTTP redirects on its login requests, sends only
the protocol's fields, refuses private, loopback and link-local addresses,
and keeps tokens out of its logs, as ADR 26-11-19-641 §3 required of a
client.

A `multipleAccounts` variable is signed in at its base name only. A second
account from a client is deferred.

### 5. A client sign-in wins in every box on its config

ADR 26-12-03-730's secret metadata gains three fields for each bound
variable:

- `origin`: `client` for a secret whose `signed_in_harness_config_id` is the
  box's own config. Absent otherwise.
- `type`: `token` or `oauth`.
- `claims`: the recorded claim values.

They reach a box behind §8's gates. A box whose agent and harness bundle
can't use them is upgraded (§7). §5 describes a box that can.

A box runs one harness (`sandbox-agent/terminal/service.go`), and a config
attached to it (`discobox terminal --harness`, ADR 26-10-27-172) only lends
it bindings. An attached config's sign-in wins nothing there. It is a
binding like any other attached one, delivered only at a variable nothing
narrower binds, without `origin`. So attaching a config never changes the
account the box's own harness uses.

**A sign-in's binding is the one delivered at its variable.** Today the
narrowest use binding wins: a box's own binding, or one a lead delegates to
it, beats its config's (`server/internal/store/effective_bindings.go`, ADR
26-10-27-880 §2). One check changes that where the bindings are resolved.

`ListBindingsOnTargets` reads, with each config-level binding, its secret's
`signed_in_harness_config_id` and `signed_in_env_name`, so the resolver
knows a sign-in is one when they equal the config the binding is on and
its variable, and that config is the box's own. A config resolved without a box counts as its own. The box's own
config target carries the box's harness pin, and a config resolved alone
carries its current digest. A sign-in covers its variable and that variable's `oneOfGroup`
siblings and numbered forms, read from that digest's §3 row. The resolver reads the row only when a config-level
binding is a sign-in, and never reads a registry: with no row, the sign-in
covers its variable alone. At a covered variable the resolver delivers the
sign-in's binding, or nothing at a sibling, and skips every other use
binding there, an attached config's included. An
addition (`adds`) still stacks on the delivered binding.

`EffectiveBindings` then holds two answers. `Use` is what is delivered, and
materialization, the proxy's grants and a box's credential list read it.
A new `Narrowest` is what narrowest-wins alone picks, and the write paths
that look up a box's own binding at a variable read it: a rebind
(`secrets/rebind.go`), an addition (`addBinding`) and a request approval.
So a box's own binding create, a rebind (ADR 26-11-19-927), a lead binding
a child's variable (ADR 26-11-04-389), an approval, a create that carries
bindings, a move, a pending move's apply and an import each still store
their binding as today. Each skipped binding is in `Unapplied`, with a
reason naming the sign-in's config and a structured `overriddenBy` holding
that config's ID, so a box's credential list shows it as overridden and a
person can find and remove it. A client that previews a rebind reads a
box's own binding with `overriddenBy` as the binding it replaces, so the
console's approval at a covered variable sends `replaces` for it. A binding
write at a covered variable answers with `overriddenBy` on the binding it
returns. A sign-out lets it apply again.

The resolver runs at every delivery, so a binding committed on one server
while a sign-in commits on another can't win. A sign-in and a sign-out each
mark the config dirty in their transaction, and the config's reconciler
reads its boxes after the commit and marks them for secret delivery, so a
box moved onto the config while either committed is resolved again, even
if the server stops right after the commit. No path takes a new lock.

**The agent leaves a client sign-in out of every delivered credential
document.** When the installer or the restore loop renders a credential
document, from `ConfiguredFiles`, `FileOverrides` or `Files`, it leaves out
each entry that references a variable whose `origin` is `client`. An entry is
the member of a collection that holds the reference, where the harness's
`credentialSettings` declares the collection with a wildcard (omp's
`credentials.*`, pi's `*`). Otherwise an entry is every field
`credentialSettings` declares for that file. A file left with no credential
reference and no field outside `credentialSettings` is not written, and
whatever the box holds at that path stays. A reference to a variable with no
sentinel is left out the same way, instead of failing the install. That
covers a saved document's entries at a sign-in's `oneOfGroup` siblings and
numbered forms, where the resolver delivers nothing (above).

Only the rendering changes. The stored document is untouched. Today the
restore loop replaces the whole file with its render
(`writeHarnessFile` in `secretfiles.go`), which would erase the entry the
launcher merged in. So when the agent has left an entry out of a document, the
restore loop merges the entries it rendered into the file on disk, by the same
entry rule, and keeps every other entry and field there. A document with
nothing left out is restored as today.

**The harness's credential writer writes a client sign-in's entry, before
every launch and whenever the sign-in changes.** A harness bundle with a
`delivery: file` variable that takes a sign-in ships a credential writer at
a fixed path in its own feature, `credential-writer`, which the box holds at
`/opt/discobox/current/features/<harness id>/credential-writer`, and
declares `harness.credentialWriter: true` in its manifest, which §3's row
records. The agent knows the harness ID and finds the writer at that path in
the bundle it booted, so nothing new crosses the server, pool and agent. The
launcher runs it before the first launch and every relaunch. The agent also
runs it in a running box when anything in a signed-in variable's context
changes in the runtime config: its `origin`, `type`, sentinel or `claims`,
or ADR 26-12-03-730's `scopes` and `subscriptionType`. It also runs when a
variable with a client sign-in is unbound, and at no other time. The writer writes the entry whatever it holds:
an in-box login, a saved document's earlier render, or a file a CLI wrote on
its first start. For an unbound variable it removes the entry it wrote, which
it knows by a sentinel in the box's sentinel history (below). It runs at each
launch too, so a sign-out made while the box was stopped leaves no dead
sentinel either.

The writer also makes the sign-in the credential the CLI uses. It removes, from
the entries of the variable's `oneOfGroup` siblings and numbered forms, any
that holds a sentinel from the box's history. Where such an entry holds a login
made in the box and the CLI would use it over the sign-in, the writer removes
it too, since invariant 2 puts the sign-in over what a CLI wrote in the box.
Claude Code's `primaryApiKey` beside a `.credentials.json` sign-in is one such
entry. Each harness's `DESIGN.md` records which of its entries the CLI
prefers, checked against the CLI.

The writer changes a file only by its write rule:

- It reads the file and records its digest.
- It changes only its own entry and the sibling entries above, and keeps every
  other field and entry it read.
- It writes the result to a temporary file beside the original.
- Just before it renames the temporary file over the original, it reads the
  original again. If its digest moved, a CLI wrote it meanwhile, and the
  writer starts again from the first step, three times at most, then gives up
  until its next run.

A field a CLI writes between the second read and the rename can still be
lost. That window is one rename. A CLI that later writes back an in-memory
copy without the writer's entry undoes it until the writer's next run, which
the next launch makes at the latest.

So a running box switches without waiting for a relaunch:

- A sign-in whose new value has the exact format template the box's
  sentinel was minted from keeps that sentinel, whether it updated its secret in place or
  made a new one (`sandboxes/secrets.go` keeps a sentinel across a secret
  change of the same format). The proxy swaps the new value at the next
  request. The secret's new `origin`, `type`, claims or plan reach the box in
  its context, and the writer rewrites the entry.
- A sign-in whose value has another format gives the box a new sentinel (§4),
  and the writer rewrites the entry with it at once.
- A CLI that reads its credential from the environment, as Copilot does,
  takes a new sentinel only at its next launch. A sign-in whose format
  differs, over a `ghp_` or `github_pat_` token for example, since each
  prefix infers its own template, leaves a running session sending a
  sentinel the proxy no longer resolves. Its requests fail until the person
  relaunches it, and the next launch uses the sign-in. Nothing relaunches a
  terminal for them. A sign-in of the same format keeps the sentinel, and
  the session keeps working.

What a running CLI does with a rewritten file is the vendor's. One that keeps
the old file's values in memory uses the new ones at its next read of the
file or its next launch. Each harness's `DESIGN.md` records what its CLI does,
checked against the CLI.

A login a person makes inside the box for a signed-in variable works in that
box until the writer next runs, and is never saved. A login inside the box
for a variable with no client sign-in is left alone, as today.

| Harness | Writes for a client sign-in |
| --- | --- |
| Claude Code | `.claude/.credentials.json` for an OAuth login, as ADR 26-12-03-730 §4 writes it. `primaryApiKey` in `.claude.json` for a key, merged into the file and keeping every other field |
| Codex | `.codex/auth.json`: the key, or the OAuth tokens with an unsigned `id_token` built from `claims`, as the normalizer builds it today |
| Copilot | Nothing. `COPILOT_GITHUB_TOKEN` is in the environment, which Copilot reads over a stored login |
| omp | `omp auth import` of the provider's key (OAuth is deferred, below) |
| opencode | The provider's `cred_discobox_<provider>` entry through `opencode-credentials`, made active for its provider |
| pi | The provider's entry in `.pi/agent/auth.json`, merged into the file and keeping every other entry |

omp's entry is a key only. omp keeps several OAuth accounts of one provider,
and whether its import can make the sign-in's account the one omp uses
without logging another account out is not yet checked against omp. A key
import replaces the provider's key (`harness/omp/DESIGN.md`), so a client
key sign-in for omp holds §5. omp's OAuth sign-in from a client is deferred.

Every Discobox write of a credential file in the box takes one lock,
`~/.config/discobox/harness-capture.lock`, the path every launcher already
takes. The installer and the restore loop's merge take it in the agent. The
writer takes it itself, as today's launcher commands do
(`harness/claude-code/capture.sh` runs `flock -x` on it). The agent never
holds the lock while it runs the writer, since a `flock(2)` the agent held
would block the writer. All of them take it whether or not capture runs, so it
outlives capture when #2500 deletes it. The agent waits for it for up to 30
seconds instead of failing at once, as it does today (`terminal/capture.go`).
A terminal create that still can't take it fails as an install failure does
today, and the restore loop tries again on its next tick.

The agent owns the sentinel context, `harness-sentinels.json`, and the
sentinel history, apart from capture. Today the capture manager publishes the
context and keeps the history (`terminal/capture.go`), and only when the
harness declares `saveBack` (`terminal/service.go`). The agent now publishes
the context for every harness, with each bound variable's sentinel, its
metadata, and the sentinels each variable held before in this box, bounded as
`KnownSentinels` is (32 per variable, 128 variables). It keeps the history in
its own state across restarts. Capture reads the history from there. The
writer writes a client sign-in's entry only from a context that carries
`origin`, so a harness bundle never acts on a context an older agent
published.

**Save-back can't replace a client sign-in.** A capture preview leaves out a
credential change for a variable bound to a client sign-in, for a variable in
the same `oneOfGroup` as one, and for a numbered form of one. A save that
carries such a change is refused with a conflict that says the login was made
from a client. Capture enforces no `oneOfGroup` today
(`applyCapturedCredential`), so without the group rule a saved
`OPENAI_API_KEY` would replace a Codex sign-in through its document. A
captured document that references such a variable may still be saved, and
the agent leaves that entry out (above). No save, migration or
in-box login can move the binding off a client sign-in. Only the route in §4,
or a person unbinding the variable, can.

### 6. A person sets files and environment variables on the config

Files stay in `FileOverrides` (ADR 26-11-04-028), with their rules. The CLI
creates and edits them today (`discobox admin harness edit`). The console
gains an editor for them, per harness, for paths such as
`.claude/settings.json` and `.codex/config.toml`. This ADR doesn't change
whether a person's file may hold a `{"$secret": …}` reference. One that names
a variable with a client sign-in is left out, as §5 leaves out a saved
document's entry.

Environment variables get a person's layer, `HarnessConfig.EnvOverrides`, in
a column of its own beside `Env`, as `Egress` sits beside `ImageEgressHosts`:

- A bundle snapshot, a refresh and a re-pin never read or write it. A variant
  keeps its own set, as it keeps its own `FileOverrides`, and a project copy
  copies it.
- `envOverrides` on create and update replaces the set. The CLI and the
  console add, replace and remove one name at a time.
- It holds plain values, stored and shown unsealed. The server refuses, when
  the set is written, a name
  the harness declares in `secrets`, its numbered form for a
  `multipleAccounts` variable, any name starting `DISCOBOX_`, and any name the
  bundle declares in a new `harness.credentialEnv` list: the variables its CLI
  reads a credential from, such as `ANTHROPIC_AUTH_TOKEN`, `OPENAI_API_KEY` or
  `XAI_API_KEY`. Each built-in declares the names its CLI documents. A refused
  name can't hold a credential in plain text, and can't shadow a client
  sign-in in a CLI that prefers the variable. Secrets keep their binding
  path. A bundle refresh can declare a name later, so the merge below drops
  any name the §3 row of the box's pinned digest refuses, and the config
  shows it as needing attention.
- The server merges it over `Env` by name into the `env` it already sends the
  pool, so the pool wire doesn't change. A box's own create environment and
  the pool's proxy variables still win over it, as they win over `Env`.
- A reset treats it as it treats `FileOverrides`. A plain reset keeps it, and
  `includeOverrides` clears it (ADR 26-11-04-711 §1).

Hiding a variable the bundle sets is deferred, as ADR 26-11-04-028 §7 defers
hiding a bundle file.

### 7. A box that can't honor a sign-in is upgraded, and kept from running unnoticed

A box can honor a client sign-in when every part it runs is from this release
or later:

- its pool reports §8's capability;
- the agent the box booted declares §8's label;
- the harness bundle digest it booted has declarations (§3) that give the
  variable a `login`, or `types` holding `token` for a key, and, for a
  `delivery: file` variable, record a credential writer.

A bundle refresh moves the config's digest and leaves the box's pin, and the
box keeps the declarations of the bundle it booted. So a refresh makes no box unable,
and nothing restarts for one. A box's pins still move only as ADR
26-12-07-505 and ADR 0021 move them.

The booted agent counts, not the pinned one. On a Docker pool, a move of only
the pins keeps a suspended box's container, and the box resumes on the agent
it suspended with, taking the new pin at its next cold start
(`pool-agent/sandboxruntime/runtime.go`). A running box also runs its old
agent between the new pin's record and its restart. A Docker box whose spec
drifted gets a new container, and a machine pool re-renders `sandbox.json`
and restarts the box at every placement (`machine.go`), so in those cases the
booted agent is the pin. The same holds for the harness bundle: a suspended
Docker box resumes with the harness bundle it was created with, which may
have no credential writer. The pool records, at each start of a box, the
agent and harness bundle digests that start booted. A resume keeps the
record. The pool reports it as `booted` on its sandbox state observations,
read where `startedFrom` is read, so a start, a restart and a resume each
report it. The server stores it in a sandbox column, `booted_bundles`, which
each observation that carries one replaces. `PoolSandboxState` is closed: an
older server decodes the report strictly, answers 400 to the field and
applies nothing. The pool then sends the batch again without it, with the
same boot ID and sequence, as its pool status update does for
`sentinelStrictMethods` (`pool-agent/http.go`). The server accepts a booted harness digest only when
§3 holds its declarations row or it is one of the box's harness pins, and
§3 keeps a row while a box's `booted_bundles` names its digest. It judges the
harness by that digest's declarations, and a box with no accepted harness
record counts as unable. A stopped box boots its pins at its next start, so
the server judges a stopped box by its pins, and a running or suspended box
by its booted record. The server reads the label only from an agent bundle digest it has
pinned itself. It keeps those digests in a table, `pinned_agent_bundles`,
with the reference the digest was pinned from and the label once read. The
store upserts the row in every write of a sandbox's `agent_bundle_digest`, in
that write's transaction, so no pin site is missed: create, upgrade, repair,
automatic repair, a deferred upgrade, import, `pinAgentlessSandboxes` and
`PinUndeliveredSandboxes`. The first release seeds the table from the
distinct `agent_bundle` and `agent_bundle_digest` of every box. The label is
read by reference and digest outside any transaction and stored, by the first
of a sign-in's pre-read (§4), a create's refusal check before its
transaction, and the sandbox reconciler, which reads it for a row without
one before it judges the standing attention below. A row whose label is not
yet read shows no attention. A record in that set counts as that agent,
whose label the server reads. A suspended box that a release re-pinned
therefore keeps the sign-in after it resumes, if the agent it booted declares
the label. A record outside the set counts as an older agent, so a pool can't
make the server read a bundle the server never chose. A box with no record,
as every box from a pool before this release has, also counts as an older
agent, so it is sent none of the new fields.

**At sign-in.** A box on the config that can't honor the sign-in, on a pool
that has the capability, is upgraded by the sign-in, as `discobox upgrade`
re-pins it (ADR 0021). This narrows ADR 26-12-07-505, which defers a
stopped box's upgrade to its next start and keeps a manual project's pins
until an explicit upgrade. The person's confirmation is that explicit
upgrade. A refresh makes no box unable, so a sign-in meets such boxes only
when they exist: the first sign-in after the release, or a later one that
finds a box moved onto the config or one on a rolled-back pool. A running box restarts into its new pins. A stopped box
boots on them next. A suspended Docker box whose move kept its container is
stopped, discarding its suspended memory, so it boots on them next. That
narrows ADR 0021 §3, which keeps a box's power state through an upgrade. The
route lists these boxes, saying which restart and which lose a suspended
session, before it writes anything (§4). The
client shows the list, including boxes other people use, and asks the person
to confirm. §8 refuses the
sign-in instead when a box is on a pool without the capability.

**After sign-in.** The check is a standing rule, since a box can arrive
later on parts that can't honor it: a pool rolled back, or a server whose configured agent bundle predates the label.
While the config has a client sign-in:

- The server refuses to place a new box of the config on a pool without the
  capability, and refuses to create one with an agent bundle without the
  label, naming which.
- An import already pins the box anew (`sandboxes/transfer.go`), to the
  server's current bundles, so an imported box can honor the sign-in once it
  boots. A box that arrives some other way with pins that can't honor it is
  not re-pinned unasked. It takes the next item's attention.
- A box whose pool loses the capability, or that booted an older agent anyway,
  shows the refusal listing's attention for its config, saying it needs an
  upgrade to use the sign-in. The server sends it none of §5's fields, so
  invariant 4 holds. Invariant 2 holds in it again once it is upgraded or its
  pool is.

These boxes need the upgrade because an older agent renders a saved document
around the new sentinel with the old login's claims, and it keeps
protecting an in-box login over the sign-in. An older harness bundle has no
launcher that writes a client sign-in. Either would break §5.

### 8. Every hop that carries something new is gated

**Server to server.** The first release's schema change is additive:
`env_overrides` on the config, the `harness_credential_declarations` and
`pinned_agent_bundles` tables,
and `login_provider`, `harness_made`, `signed_in_harness_config_id` and
`signed_in_env_name` on the
secret. No older server models these, so none of its writes erases them. An older server renews from the sealed value, which a sign-in fills
with the registry's endpoints (§2).

An older server would treat a client sign-in as a hand-bound secret. Its
capture would then move the binding off it. So each server records the
capabilities it has in its `member/<id>` lease row (ADR 26-12-08-417 §3), in
a new column an older server leaves empty, and a server of this release
records `clientSignIn`. The sign-in route answers 503, saying servers are
upgrading, while any live member lacks `clientSignIn`. A capability, not a
release number, because main and dev builds don't order against releases, as
ADR 26-11-24-519 §1 found. No client sign-in exists until every live server
declares it. A project copy by an older server, made before the gate opens,
can't involve one.

A project copy by a current server copies `login_provider`, `harness_made`
and `signed_in_harness_config_id` with each secret (`copySecret` in
`projects/copy.go` builds the row field by field). It points
`signed_in_harness_config_id` at the copy of the config, so the copy's boxes
treat the sign-in as one, and its renewal stays on the registry.
`copySecret` also drops `RouteConstraints` today, which #2504 fixes for every
copied secret, sign-ins included.

Rolling a deployment back past this release loses §5's rules. An older server
treats each client sign-in as a hand-bound secret that a save can replace.

**Server to pool.** The pool wire's `SecretMetadata` is closed. A pool that
takes `origin`, `type` and `claims` reports a capability of its own beside
`secretMetadata`. The server strips the three fields for a pool that hasn't
reported it. When a pool first reports it, the server marks the pool's boxes
for secret delivery. The sign-in route also answers 503, naming the pool,
while a pool without the capability holds a box of the config whose desired
state is present. A person can wait for the pool to upgrade, or move or
delete the box. `HarnessSecret` and `ResolvedHarnessConfig` don't change, and
the `env` the server sends holds the merged environment (§6).

**Pool to agent.** The box's runtime config is closed too. An agent bundle
that takes the three fields declares it in a label. The pool reads the label
before the box starts, as it reads the `sandbox.json` versions an agent
reads, and sends the fields only to such an agent. It reads the label from
the agent the box booted (§7), never from a pin the box hasn't booted yet.
The box's first runtime-config document carries them, and its primary waits
for that document (`sourcesready`), so the first launch has them. For such an
agent the label gates all of `SecretMetadata`, ADR 26-12-03-730's `scopes`
and `subscriptionType` included, so a Claude Code sign-in's first launch
writes its real scopes, not the default `user:inference`. This replaces ADR
26-12-03-730 §2's status gate for that agent, whose status can arrive after
the first launch. An agent without the label keeps the status gate. The
label's name is left to the implementation.

**A pool with agents of several releases.** Each box gets the fields its own
agent declares. A box on an older agent gets today's metadata and keeps
working, until a sign-in upgrades it (§7) or a person does.

### 9. Invariants and their tests

| Invariant | Held by | Tested by |
| --- | --- | --- |
| A token goes only where the server says | §1, §2, §3, §4, §8 | A bundle whose variable names `anthropic` and whose save-back provider declares Anthropic's client ID with its own token URL: a sign-in at that variable renews to the registry's token URL, and a capture there matches no entry and is saved without a refresh token. A capture whose provider declares the registry's values renews through the registry. A saved login sealed with a former token URL renews to the current one. An owned secret with unmatched sealed endpoints is not renewed. Registration refuses a bundle whose `oauth` routes reach past its provider's access routes. The route refuses a request that carries a token URL or client ID, or a token equal to an issued sentinel. A capture whose save-back provider declares Anthropic's client ID and token URL with routes to its own host is refused. The credentials route refuses a sandbox, a pool and an issuer-asserted user. An older server renews a client sign-in at the registry's endpoints from its sealed value. A request's tokens appear in no log, trace or audit record. A claim over 1 KiB, or a 17th claim, is refused. The first release's startup narrows a pre-release captured login, matched to `anthropic`, whose routes reach a third-party host, and logs it. A key sign-in's routes stay within the declaration's `token` routes. A login an older server captures after the sweep, with a third-party host in its routes, is narrowed at its first renewal by a current server. A second start leaves the sweep's result unchanged. A sweep racing an older server's renewal of the same secret keeps the renewal's new token pair. |
| A sign-in made outside the box wins | §2, §4, §5, §7, §8 | A config with a saved Codex login for another account, then a sign-in: the secret is updated in place, a new box writes the sign-in's `auth.json` with its claims, and a running box's writer rewrites it without a relaunch, which the restore loop then leaves. A sign-in over a hand-bound token of the same format keeps the box's sentinel, and the writer rewrites the entry live. A re-sign-in that changes only the plan reruns the writer. A sign-in that changes a saved pi key to OAuth mints each existing box a new sentinel, and the writer writes it live. A box binding created while a sign-in commits on another server is not delivered at the variable. A sign-out removes the writer's entry. An in-box `/login` for a signed-in variable is replaced the next time the writer runs. A box-level binding at the variable, and one at its `oneOfGroup` sibling and numbered form, stays stored, is listed as not applied naming the sign-in's config, and is delivered again after a sign-out. A Claude Code sign-in's first launch writes its recorded scopes. A capture save for the variable, for its `oneOfGroup` sibling and for its numbered form is refused. A pi `auth.json` whose saved entry loses its sentinel is restored without erasing the sign-in's entry. A sign-in is refused while a member without `clientSignIn` is live. A running, a stopped and a suspended box on an older agent are listed, upgraded on confirmation, and then use the sign-in. A box created on the config after the list was shown makes the route answer with the new list. A suspended box that a release re-pinned after a sign-in resumes on a labelled agent and keeps the sign-in. A copied project's boxes treat the sign-in as one. A bundle refresh of a signed-in config restarts no box, and a running box still pinned to the earlier digest keeps the sign-in. A sign-in at a shared secret makes a new secret, and the other config's binding and value are unchanged. Claude Code with a delivered `primaryApiKey` beside an OAuth sign-in uses the sign-in once the writer runs. A sign-in on a config attached to a box is delivered there only where nothing narrower binds the variable, without `origin`, and an attached config's binding at a variable the box's own config's sign-in covers is not delivered. A sign-in over a saved `ghp_` Copilot token relaunches nothing, and Copilot's next launch sends the new sentinel. A Codex re-sign-in whose JWT template differs mints a new sentinel and the writer writes it live. A key-to-OAuth sign-in over a secret with `FormatSet` mints a new sentinel, and so does one over a holder row with an empty format, both when the secret is updated in place and when the row is re-pointed to a new secret. A suspended box whose harness pin moved to a bundle with a writer resumes on its old harness and counts as unable. Every write of `agent_bundle_digest`, a deferred upgrade and `PinUndeliveredSandboxes` included, writes its `pinned_agent_bundles` row in the same transaction. A stopped box upgraded and then started reports its new booted record and can honor the sign-in. A stopped box with current pins and an old booted record is not listed. A booted harness digest that is neither a pin nor has a declarations row counts as no record. A sign-in re-pinning a box while a power operation holds its `powerLock` completes. A box that arrives between the pre-read and the locks makes the sign-in repeat the pre-read. A sign-in holding its locks while a box binding create runs on another server completes without a deadlock. A box-level create, a rebind with and without `replaces`, an addition of the box's own secret, a lead's binding, a request approval, a create with bindings, a move, a pending move's apply and an import at the variable each store their binding, and the box is delivered the sign-in. A move onto the config committed while a sign-in or a sign-out commits on another server is resolved again after it. A console approval at a covered variable that holds a box-level binding of another secret sends `replaces` and succeeds. A sign-in whose digest has no declarations row covers its variable alone, and the resolver reads no registry. A sign-out while a box is stopped leaves no dead sentinel after its next launch. Placing a box of the config on a pool without the capability, or with an agent bundle without the label, is refused. An opencode config with a saved OpenAI key, then a ChatGPT sign-in: the secret's routes are replaced with `chatgpt.com` and its requests pass. A sign-in over a saved login with `allowRaw` clears it and keeps the config binding. A sign-out keeping a secret another binding holds clears `signed_in_harness_config_id`, and binding that secret back onto the config gives no `origin: client`. A value write through the secret API to a client sign-in's secret is refused. A copied project's Codex sign-in keeps its claims. A sign-in keeps the saved omp OAuth accounts at `OMP_ANTHROPIC_CREDENTIAL_2`, skips them while it lasts, and delivers them again after a sign-out. An environment override that a later bundle declares in `credentialEnv` is dropped at merge and flagged. A server stopping right after a sign-in commits still has the config's boxes marked. A reset leaves a sign-in alone. A sign-out and a config delete remove the secret only when no other binding holds it. An opencode ChatGPT sign-in keeps working after a refresh to a bundle without `saveBack`. A sign-in over a saved login whose config binding is raw and carries its own routes keeps the binding, with `Raw` and those routes cleared. A re-sign-in that leaves the old secret held elsewhere, an unbind through the binding API and a config delete each clear `signed_in_harness_config_id`. `RefreshSecret` on a key sign-in is refused. Renewal of a Codex sign-in keeps its claims. An environment override named in the box's pinned digest's `credentialEnv` is dropped after an older server rewrote the config's snapshot columns. A sign-in over a config binding with an expiry leaves it with none, and a binding update that sets an expiry, `Raw`, routes or delegation on it, or changes its `envVar` or `use`, is refused. A second binding of the sign-in's secret at another variable on the config gets no `origin: client` and skips nothing. A secret update that sets `TTL` or `RefreshCommand` on a key sign-in is refused. A key sign-in over a saved key with a TTL drops the TTL and opens no refresh request. omp offers no OAuth sign-in. A Copilot sign-in, delivered in the environment, needs no writer. Registration refuses `login` on a `delivery: file` variable of a bundle without a writer. A running box finds its writer at the fixed path and rewrites the entry live. |
| A person's own files are left alone | §4, §5, §6 | A sign-in on a config whose `FileOverrides` and `ConfiguredFiles` hold a `.claude.json` with MCP servers, and a box whose Copilot `config.json` holds settings: the stored files are byte for byte unchanged, and the box's files keep every field except the entry a client sign-in writes. A CLI that writes the same file while the writer runs keeps its write: the writer sees the digest move and starts again. A secret update that widens a sign-in's routes past its provider's, or sets `allowRaw`, is refused. The environment layer refuses a `credentialEnv` name, a `DISCOBOX_` name and a numbered form of a `multipleAccounts` variable. |
| Older pools and agents are gated | §3, §7, §8 | An older pool that takes `secretMetadata` keeps creating and updating boxes and is sent none of the new fields. A box on an older agent accepts its runtime config. A suspended box re-pinned to a current agent that resumes on an old agent without the label is sent none of the new fields. A state report that an older server refuses for `booted` is sent again without it and applied. A box with no booted-agent record, and one whose record names a digest the server never pinned, is sent none of the new fields. A terminal create waits for the lock while the writer holds it, and the writer is never run while the agent holds it. A pool with old and new agents gives each its own fields. An older server's config and secret writes leave the new columns in place. |

The done-when cases of #2408 are tested too. On a fresh project, a sign-in to
each of the six coding harnesses from the CLI starts a new box's CLI signed
in. omp signs in with a key until its OAuth sign-in is no longer deferred,
and xAI waits for its login half. A file and an environment variable
set on a config reach a new box and survive a bundle refresh.

### 10. API changes

- `harness.secrets` entries gain `label`, `types`, `login`, `typeRoutes` and
  `claims`. The same fields appear, read-only, on `HarnessConfig.secrets`.
- The bundle format gains `harness.credentialEnv`.
- `HarnessConfig` gains `envOverrides`. The create and update bodies take it.
- `POST` and `DELETE .../harness-configs/{harnessConfigId}/credentials` are
  added, as is `GET /login-providers`.
- A secret shows `loginProvider` and whether a client signed it in, read-only.
- The pool wire's `SecretMetadata` and the box's `SandboxSecretMetadata` gain
  `origin`, `type` and `claims`, each behind §8's gates. The pool reports the
  agent and harness bundles each box booted as `booted` on its sandbox state
  observations (§7).
- The bundle format gains `harness.credentialWriter`, a boolean, and a
  `credential-writer` at a fixed path in the harness's feature. A registry entry's
  access routes bound a bundle's `oauth` routes.
- A box's credential list shows the sign-in at a variable it covers, and
  lists each binding it overrides as not applied, naming the sign-in's
  config. A binding write at such a variable answers with that reason.
  `BoundSecret` and a binding write's answer
  gain `overriddenBy`. A secret
  update refuses wider routes and `allowRaw` on a client sign-in's secret.

`saveBack`, `signIn`, `configuredFiles` and the capture routes stay until
#2500.

## Alternatives rejected

- **Have the client create and bind an ordinary secret, with no new route.**
  The client would choose the token URL the server renews against, which ADR
  26-11-19-219 §2 refused. Nothing would mark the secret as a client sign-in,
  so §5 would have nothing to act on. A `oneOfGroup` switch would take several
  calls that can fail halfway.
- **Keep ADR 26-11-19-219 §2's `logins` route.** It saves normalized
  credential documents with the login. That moves save-back's export into
  every client, and a document is what can shadow a later sign-in.
- **Declare the login flow in the bundle (ADR 26-11-19-641 §2).** A bundle
  would then supply a token URL and a client ID, against invariant 1. ADR
  26-11-19-641 §3's client trust policy could only approve flows the client
  already knows, which is the registry.
- **Keep `oauth` endpoints in the bundle and check them against the
  registry.** That keeps two copies of each endpoint and a rule that they
  agree. With the registry alone, a bundle has no endpoint to get wrong.
- **Run the login on the server.** It would put a browser callback, an
  authorization code and per-attempt state on the control plane. #2408 keeps
  the server out of the login.
- **Have the sign-in remove the variable's entries from stored documents.**
  The edit reaches new boxes only, since a running box keeps its
  `sandbox.json`. #2495's review also found that clearing credentials out of a
  stored file deletes a person's `.claude.json` or Copilot `config.json`
  settings. Leaving the entry out when the agent renders it reaches running
  boxes and edits no file.
- **Have the server render a credential document for each binding.** ADR
  26-12-03-730 rejected it. The formats are each harness's, and the launchers
  already write them.
- **Let an in-box login of a signed-in variable last past a relaunch.**
  Invariant 2 says a sign-in overrides what a CLI wrote in the box. A login
  that outlived the launcher's next write would shadow it.
- **Leave boxes on an older agent as they are.** Their restore loop renders a
  saved document around the sign-in's sentinel with the old login's claims,
  and their capture protects an in-box login over the sign-in. Invariant 2
  would fail in every box made before the release.
- **Gate the new metadata on the agent's status.** The pool learns a box's
  status at its next poll, up to 15 seconds after the box starts, and the
  first launch needs `origin` and `claims`. The agent bundle's label is known
  before the box starts.
- **Store the declarations inside the `secrets` column.** An older server
  rewrites that column from its own struct and drops what it doesn't know.
- **Keep one set of declarations per config and require a box pinned to the
  config's digest.** Every refresh, and every release's seeding, would make
  every box on a signed-in config unable. The server would then restart them
  all, against ADR 26-12-07-505, or send them none of §5's fields and let the
  saved document win.
- **Run the writer on every runtime-config change, under the agent's own
  lock.** A live write races the running CLI for the same file, so it runs
  only when the sign-in changed. The writer takes the lock itself because the
  launchers already do, and a lock the agent held would block it.
- **Put a client sign-in in `ConfiguredSecretIDs`.** A reset would delete it,
  and an older server's capture would update it in place with a login saved
  from a box.
- **Allow sign-ins during a rolling restart.** An older server's capture would
  move the binding off a sign-in, and it doesn't know §5's rules.
- **Strip the refresh token from saved secrets whose endpoints match no
  registry entry.** Not renewing them holds invariant 1 on every current
  server, and a refresh token is the one part of a saved login that can't be
  made again without a new sign-in.
- **Let the environment layer hold secrets.** Bindings deliver secrets with
  routes and sentinels. A second path would put a real value in a box's
  environment.

- **Create a new secret for a sign-in to another account or type, and
  delete the old one.** Every running box would hold a sentinel that no
  longer resolves until it relaunched. Updating the harness-made secret in
  place keeps the sentinel when the new value's format template is
  identical and mints it again otherwise, and the credential writer fixes the entry in the file live.
- **Keep the old secret until every box holding it relaunches.** The running
  boxes would keep using the old login, against invariant 2, and the server
  would need to track each box's relaunch.
- **Let a box-level binding keep winning at a signed-in variable.** A box
  could then shadow the sign-in, against invariant 2.
- **Refuse a box-level binding at every path that writes one.** Create,
  rebind, a lead's binding, an approval, a create with bindings, a move, a
  pending move's apply, an attach and an import would each need the check,
  a lock on the destination config and a test, and a path added later could
  miss it. One check where bindings are resolved for delivery covers them
  all and takes no lock.
- **Let an attached config's sign-in win in the box.** A box runs one
  harness, so attaching a signed-in config would switch the account that
  harness uses, for as long as the config stays attached, and any project
  member may attach one. It would need attach authority or the box
  creator's consent, a refusal for a box whose harness doesn't declare the
  variable, handling for an attach racing a sign-in, and a detach.
- **Relaunch Copilot's terminals when a sign-in changes its format.** It
  would restart sessions in boxes other people are using, and needs a new
  server-to-agent instruction with its own gate and a mark reconciled until
  the agent confirms. A failed request until the next launch shows the
  cause.
- **Flag older boxes instead of upgrading them at sign-in.** Each would keep
  rendering the saved document, or protecting an in-box login, over the
  sign-in until its owner upgraded it, against invariant 2.

## Consequences

- A person signs in to each coding harness from the CLI, the console or the
  desktop app, and a new box on the config starts signed in. The desktop app
  no longer depends on save-back for a login to reach other boxes.
- A login made inside a box stays in that box and is never saved over a
  client sign-in. For a signed-in variable it lasts until the credential
  writer next runs.
- Adding a login provider is a Discobox release. A third-party bundle can name
  only providers the registry has. A third-party bundle's saved login whose
  endpoints match no provider stops renewing, and the person signs in again.
- Each harness but Copilot gains a credential writer for a client sign-in,
  from the sentinel context, which the agent also runs live. Claude Code's
  `init` already writes one case of it.
- The first sign-in on a config made before the release upgrades its older
  boxes after the person confirms, which restarts the running ones and ends
  suspended Docker sessions.
- A sign-in at a variable that holds a saved login replaces that login, and
  a sign-out doesn't bring it back. An omp OAuth login replaced by a key
  sign-in can then be made again only in a box, since omp's OAuth sign-in
  from a client is deferred.
- A third-party login captured before the release whose routes reach past
  its matched registry entry's access routes is narrowed to them.
- A box-level, delegated or attached config's binding at a variable the
  box's own config's sign-in covers, its `oneOfGroup` siblings and numbered forms
  included, stays stored and has no effect until a sign-out.
- A running Copilot session over a sign-in that changed its token's format
  fails until it is relaunched.
- Every Discobox credential write in a box waits on one lock, which capture
  no longer owns.
- A sign-in waits for every server and every pool holding the config's boxes
  to reach this release.
- Save-back keeps working for every variable without a client sign-in.
  Its own writes, such as Copilot's handoff, stay until #2500 removes them.
  This ADR adds no write to a vendor's file beyond a client sign-in's entry.
- Delivery updates `harness/REVIEW.md`'s rule for launcher-written files,
  `harness/DESIGN.md`, each harness's `DESIGN.md`, and the
  design docs of `server/internal/resources/harnessconfigs`,
  `server/internal/resources/secrets`, `sandbox-agent` and `pool-agent`.

## Deferred

- A second account of a `multipleAccounts` provider from a client. Revisit
  when someone asks to sign in to two accounts of one provider in omp.
- xAI's sign-in from a client. Its renewal half is in the registry, but its
  login endpoints are not checked against a vendor CLI. Revisit once they
  are. Until then xAI logins are made in the box or entered as a key.
- omp's OAuth sign-in from a client. omp keeps several OAuth accounts of one
  provider, and making the sign-in's account the one omp uses without
  logging another out is unchecked. Revisit once that is checked against
  omp's import and account selection. Until then omp takes a key from a
  client, and its OAuth logins are made in the box.
- Letting an attached config's sign-in win in the box, with what it needs:
  a stricter authority or the box creator's consent to attach a signed-in
  config, a refusal for a box that can't honor it, the attach racing a
  sign-in, and detaching a config from a box. Revisit when someone needs a
  sign-in on one config to reach boxes of another.
- Hiding an environment variable the bundle sets. Revisit when someone needs
  it, as ADR 26-11-04-028 §7 says for files.
