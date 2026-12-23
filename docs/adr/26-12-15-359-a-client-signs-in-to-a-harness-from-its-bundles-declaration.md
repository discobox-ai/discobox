# 26-12-15-359 — A client signs in to a harness from its bundle's declaration

- **Status**: Accepted. Narrows
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  (a person signs in inside a box and saves the login);
  [26-11-19-641](26-11-19-641-harness-bundles-declare-display-metadata-and-public-sign-in.md)
  §2 (where `signIn` is declared, and `oauth` holding the renewal settings)
  and §3 (Discobox's CLI keeps no approval list);
  [26-11-19-219](26-11-19-219-a-person-can-keep-a-login-in-discobox.md) §2
  (`logins` saves any registered login);
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §2 and
  [26-11-19-927](26-11-19-927-a-person-may-rebind-a-boxs-variable-to-another-secret-and-the-sentinel-stays.md)
  (the narrowest binding wins), with
  [26-10-27-172](26-10-27-172-a-harness-config-attached-to-a-discobox-binds-it-for-use.md)
  §1,
  [26-11-03-329](26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md),
  and
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  (additions and raw bindings);
  [26-12-03-730](26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)
  §2 (which agents get the metadata) and §4 (`init` keeps a newer local
  login);
  [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)
  (a credential document installs whole); and
  [26-10-26-573](26-10-26-573-a-harness-exports-local-configuration-back-to-its-config.md)
  §3 and §4 (a newer local login is protected), with
  [26-11-04-538](26-11-04-538-saving-a-harness-candidate-overwrites-without-a-revision-conflict.md)
  (a save may replace any login).

  §3's rules on when a running box's files change and how long a login made in a box lasts superseded by
  [26-12-23-117](26-12-23-117-discobox-puts-its-delivered-logins-back-over-a-login-made-in-a-box.md).
- **Date**: 2026-12-15

  Accepted by merging #2522, 2026-12-16
- **Issue**: [#2408](https://github.com/discobox-ai/discobox/issues/2408)

## Context

A person signs in to a harness only inside a box. Save-back then reads the
login out of the box and shares it with every box on the harness config. #2408
moves sign-in to the client. #2500 removes save-back afterwards, so this ADR
has to work beside it and cannot depend on it.

Today:

- `signIn` sits on `harness.saveBack.providers[]`
  (`pkg/harnesscapture/signin.go`), and no client runs it. #2500 deletes
  `saveBack`.
- omp, opencode, and pi declare no `secrets`. Their variables, routes, and
  renewal settings exist only in `saveBack.providers[]`.
- A box receives a sentinel for each bound variable. That is enough to sign in
  Copilot, which reads a variable. Claude Code's launcher writes its credential
  file from the sentinel (ADR 26-12-03-730). Codex, omp, opencode, and pi get a
  credential file only from a document that save-back stored.
- The agent publishes the sentinel context that launchers read
  (`harness-sentinels.json`) only for a harness that declares `saveBack`
  (`sandbox-agent/terminal/service.go`).
- A credential document that references a variable with no sentinel fails the
  terminal's install (`pkg/harnesscapture/resolve.go`).
- The narrowest binding wins (`server/internal/store/effective_bindings.go`),
  and a sandbox keeps its sentinel when the bound secret changes, unless the
  sentinel's format changes (`server/internal/resources/sandboxes/secrets.go`).
- `HarnessConfig.FileOverrides` is a person's file layer (ADR 26-11-04-028),
  and `harness update --file` and `harness edit` write it. `HarnessConfig.Env`
  is the bundle's, and every re-snapshot replaces it.

The owner's rules for this design, from #2408: Discobox has no
provider-specific sign-in code; the declaration lives in the bundle's
`image.json`; and ADR 26-11-19-641's `signIn` stays, outside `saveBack`.

## Decision

### 1. A bundle declares its providers in `harness.providers`

Each entry has an `id`, an `envName`, `types` (`token`, `oauth`, or both),
`routes` (with optional `typeRoutes`) or `manualRoutes`, an optional
`multipleAccounts`, and an optional `signIn`. `signIn` replaces the provider's
`oauth` object as the source of the renewal settings. A `manualRoutes` entry, such as
Azure's, has no fixed destination: a person binds it with `secret bind`, and it
takes no sign-in. Any other entry whose types include `token` takes an API key. An entry with `signIn` offers an OAuth
login. `signIn` keeps 641's fields, flow kinds, and validation, and gains two
fields:

- `encoding`: `json` or `form`, for the code exchange of `pkce-paste` and for
  every renewal. `codex-device-code` fixes its own exchange encoding.
- `claims`: named values the harness's CLI needs beside the token, such as
  Codex's account ID. Each names its source and a JSON path: the token
  response, a JWT inside it, or a `GET` of a declared HTTPS URL with the access
  token.

`scopes` and `subscriptionType` are recorded as they are today, with
`subscriptionType` taken from a declared claim.

The flow kinds are `pkce-paste`, `device-code`, and `codex-device-code`. Each
names a protocol, and every URL, client ID, and scope comes from the
declaration. Claude Code and the `anthropic` entries of omp and pi use
`pkce-paste`. Codex, omp's `openai-codex`, and opencode's `openai` use
`codex-device-code`. Copilot and the three xAI entries use `device-code`.
xAI's discovery document lists that grant. Whether it accepts it from the
declared client ID is checked during implementation.

Every built-in coding harness declares its current save-back providers here,
and `signIn` is removed from `saveBack.providers`. Until #2500 deletes
`saveBack`, registration refuses a bundle whose two lists disagree on an
entry's variable, routes, client ID, token URL, or encoding: a wrong encoding
can spend a rotating refresh token. Each entry needs `routes` or
`manualRoutes`. A third-party bundle without `harness.providers` still
registers, has no client sign-in, and has any `saveBack` `signIn` ignored.

`harness.secrets` stays the list of what a harness asks to have bound, and is
the only source of `oneOfGroup` and `delivery`. A variable in both lists must
have the same routes in each.

`harness.providers` is snapshotted like the other bundle fields, published
read-only on `HarnessConfig`, and never sent to a pool.

### 2. The client runs the login and the server stores it

The CLI runs the flows in Go. `admin harness login` and `logout` use them, and
so does the console, which is part of the CLI. Disco Desktop implements them
from the same declaration.

Before it opens a page or sends a request, the CLI shows the account and the
destination hosts, the claim URLs' included, and asks the person to confirm. A
verification URL that the provider returns on a host not yet shown is
confirmed before it opens. The server never fetches a claim. The CLI follows
no redirects and refuses private, loopback, and link-local addresses (641 §3).
It keeps no list of approved grants, which would be provider-specific code.

`POST .../harness-configs/{id}/sign-ins` is refused until every live server
member records that it honors sign-ins. An older member's save-back would
replace one, or rewrite its token URL, for good. The route takes the config
revision the client read, a provider ID, and either a key or the tokens, their
expiry, scopes, and claims. It takes no URL, client ID, encoding, or route. It
has the caller requirement, revision precondition, sentinel refusal, and
logging rules of ADR 26-11-19-219 §2. The server takes the token URL, client
ID, encoding, and routes from the config's snapshot of the declaration and
stores them in the secret. A later bundle refresh cannot change where that
refresh token is sent. A login with no refresh token, such as Copilot's, is
stored as a token secret and is not renewed.

The result is a project secret marked as a **sign-in** for that config and
provider, bound to the config for use at the entry's variable. It is never in
`ConfiguredSecretIDs`. In the same transaction the server:

- replaces the config's binding at that variable;
- signs out any other sign-in in the variable's `oneOfGroup`; and
- marks the config's boxes for delivery.

Claims are stored on the secret in their own column, so a renewal by an older
server does not drop them. `DELETE .../sign-ins/{provider}` removes the
sign-in's secret and binding, and removes from the config's saved documents
(`ConfiguredFiles`) the credential entries that reference the variable, so a new
box does not install a reference to nothing. It does not restore the config
binding the sign-in replaced, or a sibling sign-in it signed out.

Only these two routes change a sign-in. The secret and binding APIs refuse to
edit its value, routes, or `allowRaw`, to delete it, or to remove or replace
its config binding, and name sign-out instead. Elsewhere:

- A reset of the config, and its deletion, sign out.
- A project copy leaves sign-ins out: two copies of one rotating refresh token
  would break each other.
- A re-snapshot never changes a sign-in's token URL or client ID, and narrows
  its routes as it does a saved login's (ADR 26-11-04-772 §5), never widening
  them. A sign-in whose provider or variable the new bundle drops stays bound
  as it was until signed out.

### 3. A sign-in wins

A sign-in **displaces** the other variables of its `oneOfGroup` and the
numbered forms (`NAME_2`) of its variable and theirs.

**Which sign-in applies.** For each group, the server takes the configs in ADR
26-10-27-172 §1's order, the box's own first and then the attached ones, and
finds the first that binds any variable of the group. If that binding is a
sign-in, it applies. At most one sign-in per group applies to a box, and only
an applying sign-in displaces anything. A sign-in therefore never overrides
what the box's own config binds.

**Bindings.** An applying sign-in beats every binding at its variable outside
the configs: the box's own, a delegated one, an addition, a raw one, and the
project's. Those stay stored, show as overridden, and apply again after
sign-out. No write at those levels is refused.

**Save-back.** The server refuses to save a credential for a signed-in or
displaced variable.

**In the box.** The delivery metadata of ADR 26-12-03-730 gains, for a
signed-in variable, the provider, the secret's type, its claims, and the
displaced names. The metadata and the sentinel context are published whether
or not the harness declares `saveBack`. Then:

- The agent does not export a displaced variable.
- The installer and the restore loop leave out of every credential document
  each whole credential entry that references a signed-in or displaced
  variable, or a variable with no sentinel. An entry is one login: Codex's
  `tokens`, one provider's object in pi's `auth.json`, or a lone field such as
  `primaryApiKey`. Leaving out one field of it would leave a broken or mixed
  login. They write the rest into the existing file and keep its other fields.
- The bundle's launcher writes the sign-in into the CLI's credential file
  before every launch, replacing whatever the CLI wrote for that provider. A
  CLI that reads the variable itself needs no file. The launcher also removes
  the credentials that the CLI would use in preference, such as Claude Code's
  `primaryApiKey` beside an OAuth sign-in. It changes nothing else in a file
  the CLI owns. After a sign-out it removes the entry it wrote.

Which entries a CLI prefers, and how omp selects the signed-in account, are
recorded in each harness's `DESIGN.md` and checked against the shipped CLI.
Turning a sentinel into a CLI's file format is the launcher's job, as it
already is for Claude Code. None of it is login code.

A login made inside a box for a provider with no sign-in works as it does
today. With a sign-in, it lasts until the next launch.

A running box resolves its sentinel to the new secret at once. Its files
change at the next harness launch. Where the sentinel's format differs, the
box gets a new sentinel and a running CLI keeps the dead one until relaunch.

### 4. A person's environment is its own layer

`HarnessConfig.EnvOverrides` holds plain name and value pairs. It follows
`FileOverrides`: a person writes it under the config revision, a re-snapshot
never touches it, a reset keeps it unless the person asks to clear their own
files, and a child config inherits it the same way. The server merges it over
the bundle's `env` by name and sends the result in the existing field. A
sandbox's own environment still wins.

A write is refused for a name the box runs on (`sandboxconfig.RuntimeEnvVar`)
and for a declared credential variable or its numbered forms.

The CLI gets `harness update --env` and `--remove-env`. The console edits the
environment and both creates and edits `FileOverrides` files. A person's files
keep today's rendering, and gain no new way to reference a secret. A reference
they already can make, at a credential path, falls under §3's rules: it is left
out when its variable has no sentinel. Sign-out never edits a person's file, so
an older agent fails that install, as it does today when a secret is unbound.

### 5. Older pools and agents get nothing new

The only new fields that leave the server are in the delivery metadata. The
server sends them only to a pool that reports it accepts them, and the pool
only to an agent it knows accepts them. An unknown agent counts as older. A
box's first harness launch has to see them, so the pool must learn this before
the agent's first status. How it learns is open.

A box on an older agent or harness bundle still gets the server's binding
precedence, so a sentinel it holds resolves to the sign-in. It does not get
the file rules of §3, so a login written in the box can still win there, and
Codex, omp, opencode, and pi start signed out unless a saved document holds the
variable. Such a document can pair the sign-in's token with the saved account's
ID. No box is restarted or upgraded for a sign-in.

### 6. The security invariants

#2408's first invariant takes the token URL and client ID from a provider
registry in the server. The owner's rules replace the registry with the
bundle's declaration, so the invariant becomes: **a token goes only where the
config's declaration said when the person signed in.** No request, stored
document, or later refresh changes the token URL or client ID, and nothing
widens the routes.

The consequence is that whoever controls a config's bundle chooses where a
sign-in on it sends the code and the refresh token: whoever registers the
config or replaces its bundle, today any project member, and whoever can push
the tag it tracks. The host confirmation in §2 is what the person signing in can check.
The owner accepts this because adding a harness is expected to stop being a
user-level action.

The third invariant has one exception, which the second requires: the launcher
removes an in-box credential that the CLI would use instead of the sign-in, and
after a sign-out the entry it wrote itself.

| Invariant | Held by | Test |
| --- | --- | --- |
| A token goes only where the declaration said | §2 | A request naming a URL, a generic secret edit, and an older live member are refused, and a refresh after a changed bundle still calls the stored URL |
| A sign-in wins | §3, for boxes that can honor it (§5) | With a box binding, a delegated binding, a saved document, a sibling key, and an in-box login present, the box uses the sign-in |
| A person's files are left alone | §3 | A CLI file with other fields keeps them across launch, restore, and sign-out |
| Older pools and agents are gated | §5 | An older pool and agent receive no new field and keep working |

## Alternatives rejected

- **A provider registry in the server.** It keeps a refresh token away from a
  bundle's chosen host. It is also provider-specific data in Discobox, and
  adding a provider would need a release. The owner ruled it out.
- **Keep the declaration on `saveBack.providers`.** #2500 deletes it.
- **Put `signIn` on `harness.secrets[]`.** omp, opencode, and pi declare no
  secrets, and each entry there is a variable the harness asks to have bound,
  with a closed shape on the pool wire. Twenty-seven providers per harness do
  not belong in it.
- **Save a sign-in as save-back documents, through ADR 26-11-19-219's
  `logins` route.** It needs no launcher work. The documents are the state
  #2500 removes, and every client would have to know each CLI's file format.
- **Refuse other bindings at a signed-in variable.** Every path that writes a
  binding, approves a request, moves a box, or attaches a config would need
  the check. Deciding at resolution is one place, and after sign-out the box's
  own bindings apply again. Only the sign-in itself is protected from writes.
- **Upgrade older boxes at sign-in.** It would hold the second invariant in
  every box at once, by restarting other people's running boxes and ending
  suspended sessions.

## Deferred

- **A loopback PKCE flow kind.** Add it when a provider's login cannot run as
  one of the three kinds, xAI included.
- **Limiting who can register a harness.** Revisit when Discobox separates
  administrators from users.

## Consequences

- The launchers of the harnesses whose CLI reads a credential file gain a
  writer for it, and the built-in manifests gain `harness.providers`. `harness/DESIGN.md` and each harness's
  `DESIGN.md` change with the code.
- No one can sign in from a client until a rolling server upgrade finishes.
  Running an older server against a database that holds sign-ins is not
  supported.
- A sign-in ends a provider's numbered accounts in the boxes it applies to,
  omp's included.
- A sign-in replaces the config's saved login at its variable, and signing out
  does not bring it back.
