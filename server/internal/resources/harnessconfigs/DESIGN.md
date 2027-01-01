# Harness Configs Design

`internal/resources/harnessconfigs` owns project-scoped harness config behavior.

A harness config is the **only** harness concept — there is no separate
definition. Every harness in the registry is seeded as a built-in config
(`SeedBuiltIns`); other roots are user-registered bundles, and variants follow a root.

`shell` is one of those registry harnesses, not a different kind of thing
(ADR 0043): `harness/shell`, a bundle like its siblings, inspected and seeded
by the same code path with no branch of its own. What is
true of it, and true *by rule* rather than by slug:

- Its slug is reserved so nothing else can claim it (ADR 0032 §3). It is not a
  fallback: create resolves an explicit harness or the project default and
  refuses when it has neither (ADR 0048). `shell` is reached by being named or
  by being the default, like any other harness. The one path that ends at it is
  the upgrade of a legacy sandbox that carries no harness config, which adopts
  it (`resources/sandboxes.fallbackHarnessConfig`).
- It carries **no run or relaunch command**, which is a declaration and not a
  gap: the sandbox resolves the run user's login shell, the only place that
  knows whether that is bash, zsh, or fish. `sandbox-agent`'s terminal layer
  treats a declared harness with no command as that shell, keeping the declared
  harness identity.
- Like every registered harness it can run as soon as it is seeded: there is
  no enable flag, and a harness that needs a credential starts signed out and
  is signed in inside the box or from a client (ADR 26-11-02-152 §1,
  ADR 26-12-15-359). Deleting it is refused by
  the built-in rule.

## Registration and bundle metadata

- A harness is registered as its **bundle** (ADR 26-10-16-423 §2), the
  `FROM scratch` image of its features whose labels are its manifest, which
  every box on the harness applies: no harness is an image (§10), so every box
  runs its provider's image — on the Docker driver, the sandbox base image —
  and its agent applies its platform and harness bundles at every start (§7).
  A config records it with its digest (`Bundle`/`BundleDigest`), and nothing
  else for a standalone config (ADR 26-11-01-122). A variant names a parent
  instead (see Bundle variants below). The create body has no runnable image
  field.
- The bundle's manifest **labels** are authoritative. `resolveHarness`
  inspects the bundle **once** (local Docker daemon first, registry fallback;
  a development bundle from its OCI image layout, which no daemon holds) and
  composes its labels on the platform bundle's through
  `harness.ComposeBundleLabels` — the platform's `10-platform` layer, then
  every `io.discobox.image.v1.<NN>-<name>` layer the bundle carries, then its
  own `io.discobox.image.v1` — before validating the merged result and
  snapshotting the run/relaunch argv, credential declaration, files, secret
  declarations, env, volumes, additional groups, declared egress hosts, presentation, usage routes, and
  declared hook events with their canonical names, looked up by the
  declared hook provider (`HookEvents`; nil is undeclared, empty publishes
  none, ADR 26-12-01-879 §2) onto the config
  (`snapshotImageMetadata`). Seeding re-snapshots a built-in whose hook list
  differs from its bundle's, as it does one whose secret declarations do, so
  a moved canonical table reaches it. Nothing re-reads the labels
  afterward, so listing configs reads only the stored snapshot. A bundle that still declares the retired configure command or
  ports is refused when its manifest is decoded (`harness`), naming
  ADR 26-11-02-152.
- The **platform bundle** is the one the server's release pins
  (`harnessdefs.References.PlatformBundle`, which server configuration
  resolves: the release manifest's `Bundles.Platform`, `platformBundle` in
  `server.yaml`, or the compiled-in `harness.PlatformBundleRef`; none
  configured is an error), inspected once per registration or seeding pass
  (`platformBundle`). Every built-in composes on it, so one failed fetch would
  skip them all: a fetch whose layer read is cut part-way (a reset stream or
  connection, a read timeout) is retried with a bounded backoff
  (`platformBundle.fetch`, about fifteen seconds; `transientFetchError`). A
  failed request or a retryable status is go-containerregistry's transport's
  to retry, and anything else — a refusal, a missing tag, a host that does
  not resolve — answers at once. A harness bundle carrying a `10-platform`
  or `10-sandbox-base` layer of its own was built `FROM` the platform, and is
  refused: a harness extends a harness, never the platform. A harness names
  the `platformAPIVersion` it needs, which must be the one the platform's
  layer provides.
- **A bundle carrying a whiteout is refused**, read from its layers
  (`refuseWhiteouts`): from the registry, the layers of its manifest (the
  platform bundle's for this machine's platform, of its index, or else its
  first Linux platform's: never another OS's entry, such as darwin's, whose
  manifest is a macOS sandbox's, `publishedImage`); from the local
  daemon, what it saves, for its own platform where the daemon can be asked;
  from a development bundle's layout, the layers its manifest lists.
  A bundle's tree is its layers side by side, so a deletion has nothing to
  mean. The verdict is its digest's, so each digest's layers are read once
  across restarts (`verifiedBundles`, persisted as `VerifiedBundle`): the platform bundle's are the agent's
  binaries, and seeding runs on every project and every start. A registry
  index is verified by its selected image digest, so another architecture
  never inherits that verdict. Labels are still admitted on every inspection.
  Only successful checks are stored; database errors are surfaced. The layers
  are read only once the labels admit the bundle (`InspectBundle`'s
  `admit`): a harness bundle once its manifest composes, the platform once it
  carries its layer — and, first, either one only if it carries no
  `ReclaimLabel`, which every image built `FROM` `discobox-sandbox-base`
  inherits and no `FROM scratch` bundle has. So an image of several GB named
  as either bundle — the pool agent's, a snapshot, a release from before
  bundles' runnable harness image — is refused for its labels and never
  saved.
- **The composed manifest has a digest of its own**, `ManifestDigest`: of
  what the config snapshots from the composition, so it moves when the
  harness bundle's labels or the platform's layer do and with nothing else —
  not with the agent, which a box's pool places from its agent pin at its
  next start. It is what a sandbox's container is built with — its env,
  files and volumes reach a container only when it is created — so a sandbox
  pins it beside the bundle and its rebuild keys on it (`sandboxes/DESIGN.md`):
  a platform-layer edit moves no bundle digest, and without it would reach no
  existing sandbox. Seeding compares it, and `applyResolvedPins` fans it out.
- The harness's egress level is two fields: `ImageEgressHosts`, the hosts the
  bundle declares, replaced by every re-snapshot, and `Egress`, what a person
  set, which a re-snapshot never touches (ADR 26-10-01-032 §3) and only
  `store.SetHarnessConfigEgress` writes. A change to either marks the proxy policy
  push of the config's discoboxes in the transaction that saves it
  (`updateHarnessConfig`), through `SandboxRuntime.MarkProxyPolicyChangedTx`.
- The recorded digest is the one its registry serves the bundle under, fetched
  with one `remote.Get` — an index digest for the multi-platform platform
  bundle; from the local daemon, the `RepoDigests` entry, or the image ID for
  a never-pushed local build; for a development bundle, the manifest its
  layout's index lists (`devimage.Bundle`).
- A harness names no **platform** and no **image kind** (ADR 26-10-16-423 §2,
  ADR 26-11-01-122): its steps select the platform they run on, and the kind
  of box is its pool's — a Docker pool's container or a VM pool's machine —
  so a config records neither and rules no pool out. The merged manifest is
  judged as a Linux box's (`harness.ImageMetadata.ValidateFor`): a label
  naming a platform, an image kind, an account or a shell is refused, and
  the features it declares are validated and not snapshotted.
- In dev, `devImageInspector` answers first, from the development bundles
  (`SetDevelopmentBundles`, `server/internal/devbundles`): a layout the image
  watcher exported, or in build-mode one the server saved once a pool's daemon
  built it. A build-mode bundle no pool has built yet is only its build
  description, so its label is rebuilt from the dev manifest's build args — a
  harness bundle's (`bundle` target) own label from `HARNESS_METADATA`, the
  platform's (`platform` target) `10-platform` layer from
  `IMAGE_LAYER_METADATA` — and the reference itself stands in for its digest.
  No box can be pinned to that: create refuses it (`resources/sandboxes`), and
  the save re-seeds the built-ins onto the built bundle's digest.
- **A harness registered before bundles** keeps the manifest its image's
  labels gave it, and neither a bundle nor an image: the image it ran as was
  cleared (`internal/database`), since no harness is an image. It runs nowhere
  — create refuses it, saying so — until `UpdateHarnessConfig`
  with a `bundle` registers one, read before anything is saved. A refresh has
  nothing to read it again from and is refused, saying so. A built-in is
  given its bundle by its next seed.
- The rest of the manifest is **optional**. A bundle that declares only its
  `platformAPIVersion` registers under the caller's `--name`/`--slug`,
  inherits its env and volumes from the platform layer, and takes the
  harness-run convention for its commands.
- `runCommand` is **optional**, and omitting it means "type
  `discobox-harness-run`" (ADR 0086 §3); an omitted `relaunchCommand` means
  `discobox-harness-run --resume`. `conventionCommands` resolves both
  here, at registration, because this is where the reserved `shell` slug is
  known, and `shell` is the one harness that must get no command at all. A
  *blank* command is still rejected: declaring nothing and declaring an empty
  string are different.
- Built-in configs **track** their bundle: `SeedBuiltIns` clobbers `Bundle`,
  clears any image left from before bundles, and re-snapshots the labels
  whenever the resolved reference, its digest or the composed manifest's
  changes, or what is stored differs from what the bundle declares in a
  field an older server dropped (secret declarations, presentation,
  providers: `sameSecretDeclarations`, `sameClientDeclarations`), which is how a dev rebuild (`DISCOBOX_HARNESS_<SLUG>_BUNDLE` →
  `.env` → server restart, or a build-mode save) reaches a running server.
  `NewService` receives the resolved `harnessdefs.References` from server
  configuration; an explicitly selected release manifest replaces the
  environment overrides. Seeding never touches the saved overlay. A seed whose slug
  belongs to a user-created config fails visibly before inspection or
  mutation. A new seed whose name another config holds under a different
  slug fails at the insert, with an error naming the built-in and the name.
- Seeding is **not** how a test gets a harness config. It reads metadata off a
  bundle's label, so it needs a daemon, layout or registry holding bundles a
  checkout may never have built. Tests that need a
  selectable harness write the config to the store directly, which is what
  ADR 0066 §7 named as the end state; CI builds no stand-in images.
- With an explicit release manifest, failed inspection of a bundle fails
  seeding; startup must not silently keep harnesses from a
  different release.
- Otherwise, seeding is best-effort per harness: an uninspectable bundle is logged
  and skipped so it cannot block startup. If every configured bundle fails
  inspection, the pass also logs an error naming the project and directing
  developers to the image watcher and bundle availability. Existing configs
  remain intact. **Having no harness left to run is a startup failure**.
  `EnsureHarnessAvailable` reports a project with no harness config at all —
  any config counts, not only a built-in — and the server process refuses to
  serve when the default project has none, because sandbox create resolves a
  harness or refuses (ADR 0048) and the causes are all outside the product: a
  bundle published without its manifest labels, a daemon that is not running, a
  registry out of reach. Before it refuses, it seeds once more, so a platform
  fetch that failed through its retries and works now seeds the built-ins
  instead of failing the start. The reasons it gives are the built-ins that
  pass skipped and why, so they are what is still wrong; a fetch failure among
  them says the next start fetches again.

## A resolved digest reaches the sandboxes running it

`applyResolvedPins` is the one place a newly resolved bundle reaches the
sandboxes on that config (ADR 0082, ADR 26-10-16-423 §7). The rule is stated
on the fields rather than on a list of callers: **wherever `BundleDigest` or
`ManifestDigest` is written to a value different from the one it
replaced**, `SandboxRuntime.UpgradeHarnessConfigSandboxes` marks the config's eligible
healthy stopped sandboxes stale and retries eligible failed sandboxes. The
project's automatic-upgrade policy governs both.

Both writers funnel through it, and they are the same event to a sandbox:
`SeedBuiltIns` carries a dev rebuild of a stable tag, and
`RefreshHarnessConfigImage` (`POST .../refresh-image`) is the only trigger a
user-registered bundle has at all. `CreateHarnessConfig` also writes a digest
and is deliberately exempt — the config is new, so nothing references it. A
future writer inherits the behavior by calling this helper rather than by
being remembered.

An unchanged digest does nothing, because the fan-out costs a query per config
and seeding runs on every project ensure. Failure is logged, not returned: the
digest is already persisted, so what is lost is the upgrade rather than the
refresh, and the sandboxes it missed keep reporting an available upgrade until
this config's bundle next resolves.

## Every harness runs; credentials arrive by sign-in or binding

There is no enable flag (ADR 26-11-02-152 §1). Create, a harness change, a
transfer, and project copy select any registered harness. None of them blocks
a harness because nothing binds a credential it declares. The box starts its
harness signed out instead. A person can sign in inside the box, and that
login is never saved. A login the box is delivered is put back over it (ADR
26-12-23-117). A person can instead sign in from a client, which puts
the credential on the config for every box. See
[Sign-ins from a client](#sign-ins-from-a-client). A person can also bind a
secret of their own to the config at a declared variable.

Nothing reads a credential or a file out of a box (ADR 26-12-18-506 §1). A
login that an older release saved from a box stays bound to the config as an
ordinary secret. See [What save-back saved](#what-save-back-saved).

## OAuth (rotating) secrets

A sign-in can be of type `oauth`, as the claude-code subscription login is. A
login that an older release saved can be of type `oauth` too. An `oauth`
secret's value carries the current access token in
`SecretValue.Token` — so the proxy swap is byte-identical to a `bearer` — plus
the refresh material (`refreshToken`, `tokenUrl`, `clientId`,
`accessTokenExpiresAt`) that **never leaves the control plane**: the resolve
handler emits `Token` alone.

It may also carry `scopes` and `subscriptionType`. These are **not** credentials
— they describe what the token is allowed to do — and they are recorded because
a client may gate features on the scopes it finds recorded next to the token:
Claude Code refuses Remote Control unless the credential it reads carries
`user:profile`, so a sandbox handed a bare token is limited to inference no
matter what the token is actually good for.

They are **captured at login, never assumed.** Which scopes a login yields
depends on the account and the flow, and claiming one the token does not have
trades a clear client-side refusal for an opaque upstream 401. The login is the
only moment the scopes are visible, because the authorization server returns
them with the token and nowhere else. The client's sign-in therefore sends the
scopes with the tokens. A rotation carries them forward
untouched: a refresh mints a new token for the *same* authorization, not a new one.

Refresh happens lazily inside `ResolveSandboxSecret` (`resources/secrets`), the
one place that decrypts and hands out a value:

- When the access token is within `oauthRefreshSkew` of expiry, the server
  POSTs `grant_type=refresh_token` to `tokenUrl` — as JSON, or form-encoded when
  the secret records `tokenRequestEncoding: form` — and re-encrypts the rotated
  pair before returning. The refresh token rotates on every use, so the server
  is the **single writer**: a per-secret `singleflight` collapses concurrent
  resolves onto one upstream refresh, and the persisted write is guarded by the
  row's `revision` (`UpdateSecretValueIfUnchanged`) so a refresh in another
  process cannot be clobbered.
- The rotated token's expiry comes from the response's `expires_in`, and from
  the access token's own `exp` claim when the endpoint omits it (JWT access
  tokens state it; OpenAI's are, Anthropic's are not). Recording "unknown"
  instead is not a neutral fallback: an unknown expiry means "refresh now" on
  every later resolve, and each refresh spends a refresh token that rotates on
  use. A token that states no expiry still records none — guessing one would
  defer the refresh past the point the token dies.
- The resolution's `ExpiresAt` is capped at `min(binding expiry, token expiry)`,
  so the proxy's per-`(client, sentinel, host)` cache lapses at token expiry and
  re-resolves — which is what triggers the next refresh. The **binding stays
  persistent**. Consent is the sign-in, not the 8-hour token
  lifetime, so tokens rotate silently without re-approval.
- A failed refresh is not fatal while a token is still on hand: it is served and
  a use-time `401` from upstream is left as the authority on liveness — unless
  the token is already past its expiry and the refresh got no verdict, which
  answers the resolve transiently instead (see `secrets/DESIGN.md` "OAuth").

This is why the OAuth path uses `/login` rather than `claude setup-token`: only
`/login` yields a rotating refresh token; `setup-token` mints a single
long-lived token with nothing to refresh.

## Presentation and providers

A config carries what a client needs to show its harness and start its
login, so a picker draws from the config list alone, keyed by nothing but
what the list says (ADR 26-11-19-641). `Presentation` (description, vendor,
icon, accent color, homepage) is `harness.Presentation`, embedded in the
model as columns of its own and inline in the API's config. `Providers` is
the bundle's `harness.providers` (ADR 26-12-15-359 §1), each with its
`signIn`, in a column of its own and read-only in the API. A sandbox and its
pool are never given it: `ResolvedHarnessConfig` has no field for it. Both are
the bundle's: every snapshot writer replaces them, clearing what the new
bundle omits, and a child follows its parent's through `InheritBundle`
while keeping its own name. Format is checked when the manifest is
validated (`harness.ImageMetadata.ValidateFor`), so invalid metadata
refuses the registration or refresh and leaves the old snapshot. Whether a
client may contact a declared endpoint is the client's policy, never the
server's; nothing here calls one.

## Sign-ins from a client

A client runs a provider's login from its `signIn` declaration and sends the
result to `POST .../harness-configs/{id}/sign-ins` (`SignInHarnessConfig`, ADR
26-12-15-359 §2). The server stores it as a sign-in. A sign-in is a project
secret marked with the config and provider (`Secret.SignInHarnessConfigID`,
`SignInProvider`). It is bound to the config for use at the provider's
variable.

```mermaid
flowchart LR
    client["client runs the login"] -->|"revision, provider, key or tokens"| route["POST sign-ins"]
    route --> check["person signed in directly; every server at ServerLevelSignInsWin"]
    check --> tx["one transaction, config locked"]
    tx --> secret["secret: token URL, client, encoding, routes from the config's snapshot of the declaration"]
    tx --> binding["config binding at the variable, replacing the one there"]
    tx --> group["other sign-ins of its oneOfGroup signed out"]
    tx --> revision["revision claimed"]
```

- **The declaration sets the destination.** The request names a provider and
  carries a key, or the tokens, expiry, scopes and declared claims. A claim
  is at most `harness.MaxClaimBytes` and never holds the key or a token
  (`harness.ClaimCarriesCredential`): claims reach the box in plain text.
  Nothing in
  the request says where the refresh token goes. The server seals the token
  URL, client ID and encoding from the config's snapshot of the provider with
  the value, and gives the secret the provider's routes for its type. A login
  with a refresh token is stored as `oauth`. A login without one, such as
  Copilot's, is stored as a `token` that is never renewed. Claims go in their
  own column, `Secret.Claims`, so a renewal by an older server keeps them.
- **Only a direct person signs in.** The caller is the operator or a person a
  people issuer named, with `project_admin`. A discobox and a
  workload are refused. The route is also refused while any live
  server is below `model.ServerLevelSignInsWin`. An older server's
  save-back or secret edit could replace a sign-in for good, and one from
  before a sign-in won at its variable would resolve a box's bindings
  another way, so two servers would deliver it different sentinels.
- **One commit per revision.** `signIn` locks the config, compares its
  revision with the one the client read, and claims it. A replayed request
  therefore conflicts instead of storing a refresh token that may have
  rotated since.
- **Signing in again** to the same provider writes over the sign-in in place.
  The secret, its binding and every holder's sentinel stay the same, the
  routes become the declaration's current ones, and the holders are marked.
  The sign-in is then bound at the provider's variable alone. A binding that a
  bundle's rename left at an old variable is removed. A sign-in's binding
  never expires.
- **Which variables count.** `signInVariables` lists every variable the
  sign-in's config bindings deliver it at. It lists the provider's variable
  only when no binding delivers the sign-in. Sign-out and a group sign-out
  check each listed variable. After a bundle renames the provider's
  variable, the new variable stays free until the next sign-in moves the
  binding there.
- **Signing out** goes through `signOutTx`. The callers are `DELETE
  .../sign-ins/{provider}`, a sign-in of the same group, and reset.
  `signOutTx` deletes the secret with its bindings and sentinels and marks its
  holders. `signOutTx` edits none of the config's files (ADR 26-12-18-506
  §3). It does not restore the binding that the sign-in replaced. It also
  does not restore another sign-in of the same group that the sign-in signed
  out.
- **Delivery.** Every discobox on the config gets the sign-in at its
  variable, over its own binding and the project's there. The secret
  metadata names the sign-in, its provider, its type, its claims and the
  variables it displaces, and the box's launcher writes the login into the
  CLI's own credential store. See
  [resolution](../secrets/DESIGN.md) and the
  [harness launchers](../../../../harness/DESIGN.md#a-sign-in-in-the-launcher).
- **Locking.** A sign-in and a sign-out each start with
  `store.LockHarnessConfigs`, so they run one at a time. It locks the config,
  the sandboxes that show a refusal of its secrets, and those secrets. The
  partial unique index `idx_secret_sign_in` allows one sign-in per config and
  provider.

Only these two routes change a sign-in. `resources/secrets` refuses, through
`refuseSignIn` and `refuseSignInBinding`, to change a sign-in's value, routes,
raw opt-in, binding limit, lifetime, refresh command or value expiry, to
delete it, and to make, change or remove a binding of it on its config.
`HarnessConfig.SignInCovers` says which variables a sign-in covers: its own,
the other variables of its `oneOfGroup`, and their numbered forms. A sign-in
replaces the config's bindings at those variables. Reset and config deletion
sign out every sign-in. A project copy leaves sign-ins and their
bindings behind. A re-snapshot only narrows a sign-in's routes, as
[Routes on a config's secrets](#routes-on-a-configs-secrets) says.

## Whether a harness is signed in

`services.JudgeHarnessSignIn` is the one function that decides whether a
harness has the login it needs (ADR 26-12-22-640 §2). It takes the config's
snapshot and the variables a discobox on it is delivered. Its callers differ
only in where those variables come from.

```mermaid
flowchart LR
    route["GET harness-sign-in-states"] -->|"config and project bindings, and the names the client says its create sets"| judge["JudgeHarnessSignIn"]
    create["create, import"] -->|"the new box's own bindings and environment"| judge
    judge --> state["signed in, signed out or not needed, and the unmet variables"]
    state --> offer["a client offers a sign-in"]
    state --> warning["one warning on the answer"]
```

- **The clients never repeat the rule.** They show the state, and offer a
  sign-in only for a provider whose variable is in an unmet need.
- **The state says a credential is there, not that its provider accepts it.**
  A refused credential is reported by [its own path](../secrets/DESIGN.md).
- **A raw binding counts only where the box may hold a raw value**
  (`services.DeliveredVariables`). A box made by a person who is not a project
  admin is never handed one, so for that person it delivers no login.
- **The listing makes the same reads for any number of harnesses.** The
  console's harnesses screen asks for it every 5 seconds. The bindings, their
  parents, and the sign-in secrets are each read once
  (`store.ResolveHarnessConfigBindings`), and only for the harnesses that need
  a login that the client's variables do not meet. The reads use the store's
  current-read handle (`OnCurrentRead`), which shows a sign-in as soon as it is
  committed and does not wait for SQLite's one write connection.
- **Whoever lists harness configs may read the states**, a workload included.
  A discobox may not: its creates are never asked about, and the answer to
  each carries the warning. `maySignIn` in each state is what the sign-in route
  itself would allow the caller.
- **The state carries the create's warning, word for word.** A client drops
  exactly that warning from the answer when the person has just chosen to
  launch anyway.
- **Variable names travel, values never do.** The client sends the names
  `--env`, `--secret` and `--bind` set.

## Two file sets, each with one owner

A config's files are two separate sets, so each writer can replace its own
set without rebuilding the other (ADR 26-11-04-028):

| Set | Owner | Written by | Never written by |
| --- | --- | --- | --- |
| `Files` | the bundle | `snapshotImageMetadata` (create, seed, refresh) | any request |
| `FileOverrides` | a person | `fileOverrides` on create/update, `harness edit`, the job that moves what save-back saved; cleared only by `reset --include-overrides` | seed, refresh, a plain reset |

At each path, a sandbox gets the override if there is one, and the bundle's
file otherwise. The CLI
sends a person's whole set back with only the named paths changed (`--file`,
`--remove-file`, `--clear-file`), under the revision it read.

`FileOverrides` is NULL only on a config from before the set existed, whose
person-added files may still sit in `Files`. `splitFileOverrides` moves every
`Files` path the freshly read bundle doesn't declare into it, once, at the
first re-snapshot: `SeedBuiltIns` re-snapshots a built-in whose set is NULL
even when its digests haven't moved, and a refresh splits a config registered
by hand. The split leaves out a `Files` path that a saved file (`SavedFiles`)
also holds. Boxes received the saved file at that path, so the job that moves
what save-back saved gives the path to the saved file
([ADR 26-12-18-506](../../../../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md) §3).
Until the first re-snapshot splits a config, a write of its `FileOverrides` is
blocked with a 409 that names the refresh, because the write would end the
split. Every config created since holds a non-nil set,
so code that writes one must never write nil.

## A person's environment

The environment is two fields, split the same way (ADR 26-12-15-359 §4):

| Field | Owner | Written by | Never written by |
| --- | --- | --- | --- |
| `Env` | the bundle | `snapshotImageMetadata` | any request |
| `EnvOverrides` | a person | `envOverrides` on update (`harness update --env`, `--remove-env`, `--clear-env`); cleared only by `reset --include-overrides` | seed, refresh, a plain reset |

`EnvOverrides` holds plain values. `envOverridesFromAPI` refuses a name the
box runs on (`sandboxconfig.RuntimeEnvVar`) and a variable the bundle
declares for a credential, a declared secret, or a provider's variable, with
its numbered forms (`NAME_2`). A credential is bound as a secret and reaches a
box as a sentinel. An entry the stored set holds
unchanged is not judged again, since a client sends the whole set back to
change one name and a refresh may have declared a credential at a stored name
since. Nil and empty both mean none; unlike
`FileOverrides` there is no unsplit state. A variant does not inherit its
parent's (`InheritBundle` copies `Env` only), and a project copy carries it.

`HarnessConfig.EffectiveEnv` merges the two by name, the person's winning,
and holds a stored override to the write's rules again: one at a runtime
variable or at what the bundle now declares a credential
(`HarnessConfig.CredentialVariable`) is left out, since a refresh or a release
can make a stored name one of those. The reconciler sends the result in `ResolvedHarnessConfig.Env`, the field
the pool already reads, so no pool or agent changes. A sandbox's own
environment still wins over both. Like the files, it reaches a box when its
container is created.

## Delivering a config's files to a sandbox

This package only stores the split; a later sandbox create resolves it into
one effective set by path, mirroring ADR 0012's `Files` overlay rule (image and
runtime entries merge by path, a matching path replaces):

- `reconciler.createOptionsFromSandbox` copies the sets from the stored
  `HarnessConfig` into the matching fields of `sandbox.ResolvedHarnessConfig`,
  along with the config's credential declaration (`CredentialDeclaration`).
  Until the job that moves what save-back saved has moved a config's saved
  files, those files are copied too, as `ConfiguredFiles` (ADR 26-12-18-506
  §3).
- `poolruntime.agent_client` forwards them across the boundary between the
  server and the pool agent as fields of `pool-agent/api/openapi/pool.yaml`'s
  `ResolvedHarnessConfig` schema, since that boundary is an independently
  generated OpenAPI contract, not a shared Go type.
- `pool-agent/sandboxruntime.buildSandboxDocument` assigns the bundle baseline to
  `sandboxconfig.Document.Image.Files`, and the saved files followed by the
  overrides to `Document.Runtime.Files`, so `sandboxconfig.Effective`'s
  existing `mergeFiles(image, runtime, project)` does the actual overlay-by-path
  — a later runtime entry wins at a path — the same function that already
  merges a project's `.discobox/settings.json` `filesAdd` in
  (`pkg/sandboxconfig/effective.go`). No merge logic lives in this package.

## Routes on a config's secrets

A bundle may declare routes on a secret (ADR 26-10-02-924 §2; see
[`harness/DESIGN.md`](../../../../harness/DESIGN.md)). The server snapshots
them with the secret declarations and writes them onto the config's sign-ins
only (ADR 26-12-18-506 §4). Every other secret bound to the config keeps the
routes it has, including a login that an older release saved. A re-snapshot
narrows a sign-in's routes to its provider's routes for its type and never
widens them. The sign-in keeps its token URL and client ID. A sign-in keeps
its routes until it is signed out if the bundle dropped its provider or its
variable, or if its provider is marked `manualRoutes`.

`syncSignInRoutes` appends independent restrictions
(`Secret.RouteConstraints`, ADR 26-11-04-772) to each sign-in when the bundle
is re-read (`RefreshHarnessConfigImage`, `SeedBuiltIns`). Previous route
lists stay enforced. `syncSignInRoutes` runs in one transaction with the
config's snapshot. It marks the sandboxes that hold a changed secret for
sentinel delivery (`MarkSecretHoldersDirtyTx`), so the routes, the snapshot,
and their delivery commit together. See
[`sandboxes/DESIGN.md`](../sandboxes/DESIGN.md).

A new constraint can strand a binding (#1105). A stranded binding names a
body place that the constraint allows nowhere, so the proxy would block every
use of the binding while it was still reported as granted. `removeStrandedBindingsTx` keeps the binding's routes that still
work, and removes the binding when no open route is left. It records each
change with its cause and marks the holders. See
[the inventory](../../../../harness/credential-destinations.md).

## Reset

Reset (`ResetHarnessConfig`, `POST .../reset`; ADR 26-11-02-152 §3) signs out
the config's sign-ins. Every other secret bound to the config stays bound,
including a login that an older release saved (ADR 26-12-18-506 §4). Reset
also keeps a person's `FileOverrides` and `EnvOverrides`. The exception is a
caller that asks for the overrides to be cleared (`includeOverrides`,
`admin harness reset --include-overrides`; ADR 26-11-04-711 §1, ADR
26-12-15-359 §4). Clearing the overrides leaves the bundle's files and
environment alone. Reset claims the row's revision first, so a write in
flight against the old row conflicts. Reset does not change whether the
harness can run, so reset is allowed on the project default and on a harness
with nothing to reset. When a delete of a built-in is blocked, the error
points at `reset --include-overrides` only if the config holds overrides.

`UpdateHarnessConfig` can replace a person's set (`fileOverrides`), never the
bundle's. The CLI's file editing (`harness edit`, and `f` on the console's
harnesses screen) uses it to apply hand edits. An edited bundle file becomes
an override, which a plain reset keeps.

Deleting a default harness is fine: `store.DeleteHarnessConfig` clears the
pointer in the same transaction, and a project with no default refuses a create
that names no harness (ADR 0048) rather than resolving to one nobody chose.
Delete is refused (409) while any sandbox still references the config.

A harness config name is unique within its project
(`idx_harness_config_project_name`). The index is the only check. It refuses a
create, a variant create, or a rename to a taken name, the store answers
`store.ErrHarnessConfigNameTaken` on SQLite, Postgres, and Turso, and the
service turns that into a 409 naming the name. Two concurrent creates of one
name get the same answer. A slug has no unique index: a create reads it first
and answers a taken one with a 409.

## Boundaries

- Project bindings remain control-plane state. Image metadata declares only
  secret requirements, never secret values.
- Service methods validate project scope and config input before writing through
  `internal/store`.
- Keep transport DTO conversion in `internal/handlers`; this package may use
  generated DTO aliases from `internal/services`.
- Harness settings files are literal. Declared credential JSON documents use
  exact `{"$secret":"ENV_NAME"}` references at schema-registered secret leaves;
  only the sandbox resolves these to current sentinels. There is no executable
  file templating or public-config rendering context.
- Launchers own directory trust and onboarding using the actual working
  directory. Shared preferences never carry those local paths.
- `SandboxRuntime` is the only interface this package uses to act on
  sandboxes. When a config changes, its methods mark the holders of bindings
  and secrets, converge egress policy, and upgrade bundle pins. None of its
  methods reaches into a box.

## What save-back saved

Save-back saved a harness's changed files and logins from a box onto its
config. Save-back is gone (ADR 26-12-18-506), and what it saved stays with
its config. A server job in `move.go`, called the move in this section, turns
the saved data into the config's own data, once per config:

```mermaid
flowchart LR
    start["server start"] --> pass["one pass over every config"]
    pass --> older{"a live server below ServerLevelNoSaveBack?"}
    older -->|yes| wait["wait a minute"] --> pass
    older -->|no| last["one more pass, then stop"]
```

- **What it takes.** `HarnessConfig.TakeSavedData` moves each saved file
  (`SavedFiles`, the `configured_files` column) into `FileOverrides`, unless
  an override already holds its path. It empties `SavedSecretIDs` (the
  `configured_secret_ids` column). The secrets on that list stay bound to the
  config as ordinary secrets. It copies save-back's credential fields
  (`SavedSaveBack`) into `Credentials` when the config has no credential
  declaration of its own. The move leaves the `save_back` column as it is.
- **One write.** `store.UpdateHarnessConfigSavedData` writes the config under
  its revision and clears the read-only saved columns in the same
  transaction. On a conflict, the move leaves the config for the next pass.
  The saved columns are read-only in the model, so nothing else writes them.
- **Unsplit configs.** The move first splits a config whose `FileOverrides`
  is NULL (`splitForMove`). The split uses the file list of the config's
  pinned bundle, read leniently (`harness.DeclaredFilePaths`). A config from
  before bundles has no file list, so every one of its files goes to the
  overrides. In both cases, the saved file wins at a path that both sets
  hold, as it did at delivery. If the server cannot read the bundle, the move
  leaves the config for the next pass.
- **While older servers run.** An older server can still save into the saved
  columns. The move therefore repeats every minute while any live server is
  below `model.ServerLevelNoSaveBack`, and runs once more after the last one
  leaves. That last pass also deletes the queued work of the `harnessConfig`
  reconcile type (`reconcile.ForgetTypeTx`). Older servers used that type to
  deliver save-back's acknowledgments, and no server claims it any longer.
  Until the move has taken a config's files, a box created on the config
  still gets them, as `ConfiguredFiles` in the create request to the pool.
- **Project copy** takes the source's saved data the same way before it
  copies the config, so the copy holds overrides and ordinary bindings.

The server snapshots the config's credential declaration (`Credentials`) from
its bundle with the rest of the manifest. When neither a snapshot nor the move
has filled the `Credentials` column, the column is NULL, and
`CredentialDeclaration` falls back to save-back's saved credential fields.

## Bundle variants

A non-built-in config may extend one standalone config in its project through
`ExtendsID` (ADR 26-11-04-426). Its materialized bundle snapshot follows the
parent; `HarnessConfig.InheritBundle` copies the complete bundle metadata,
including resolved shell commands, without copying account files, overrides,
bindings, secret ownership or personal egress. Read paths use the snapshot.

`publishSnapshot` publishes root and changed children, credential route
synchronization and proxy dirty marks atomically. `HarnessConfigsTransaction`
holds the project row lock, shared with relationship creation/conversion and
deletion. Revisions reject stale edits; unchanged child snapshots are not
written. The existing `applyResolvedPins` fan-out runs per changed config after
commit under the project's existing upgrade policy. Running boxes keep their
pins. A child cannot refresh independently; refresh its parent instead.

Conversion and reparenting preserve identity and personal state. Legacy files
are split against the old bundle before conversion, refusing if it cannot be
read. A bundle update explicitly detaches a child. Parents with children cannot
be deleted or converted into children. Relationships never cross projects.

## Images a person names

An image a person names is read from its registry anonymously, through
`sandbox.EndpointPolicy`, never from the server's Docker daemon or with its
registry logins ([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §5). The config records
`PersonSet`, so a later re-inspection, which has no caller, reads it the same
way. The server's own seeds and platform image run as `model.AsServerWork`.
