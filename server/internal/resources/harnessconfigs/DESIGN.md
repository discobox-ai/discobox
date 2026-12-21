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
  snapshotting the run/relaunch argv, save-back definition, files, secret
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

## Every harness runs; credentials arrive by save-back

There is no enable flag (ADR 26-11-02-152 §1). Create, a harness change, a
transfer and project copy select any registered harness, and none refuses a
harness for a declared credential nothing binds: the box starts its harness
signed out, the person signs in there, and saving the box's harness change
(see [Saving local harness configuration](#saving-local-harness-configuration))
is what puts a credential on the config for every other box. A person can
also sign in from a client without a box. See
[Sign-ins from a client](#sign-ins-from-a-client).

A saved credential gets one use binding on the harness config per variable
(`bindHarnessSecret`): no routes of its own, so it inherits the secret's, and
the secret's binding limit as its lifetime. A first saved login has no limit,
so its binding never expires, and a person's limit on it holds at every later
save. A save writes the config's own secret bound for the variable, else the
newest login saved for it, if nothing at all is bound to that one, as after a
limited binding lapsed, else a new secret, which takes the shortest limit of the logins
saved for the variable (`loginTarget`, by `Secret.SavedEnvName`, which project
copy carries). A pending preview says that lifetime per credential
(`bindingTtlSeconds`, 0 being forever), and clients say it before the save. A newly saved secret uses registered provider/type routes. Built-in
providers without a shared destination require explicit person-owned policy
(ADR 26-11-04-772). Legacy third-party metadata keeps its declared host/`*`
fallback (ADR 26-10-27-939 §2). It is
and named after the variable — with the config's slug before it when the
project already has a secret of that name, since a secret's name is unique in
its project (`freeSecretName`). Every binding written marks the sandboxes
running the config, which materialize it.

## OAuth (rotating) secrets

A saved credential may be of type `oauth` (the claude-code subscription login
is). Its value carries the current access token in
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
trades a clear client-side refusal for an opaque upstream 401. `/login` is the
only moment they are visible — the authorization server returns them alongside
the token and they appear nowhere else — so the harness's export copies them
out of the credentials file the login wrote. A rotation carries them forward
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
  persistent**: consent is "the login was saved", not the 8-hour token
  TTL, so tokens rotate silently without re-approval.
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
variable, and it is never in `ConfiguredSecretIDs`.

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
  people issuer named, with `project_admin`. A discobox, a workload and an
  asserted person are refused. The route is also refused while any live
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
  bundle's rename left at an old variable is removed, with the saved entries
  that reference it. A sign-in's binding never expires.
- **Which variables count.** `signInVariables` lists every variable the
  sign-in's config bindings deliver it at. It lists the provider's variable
  only when no binding delivers the sign-in. Save-back, sign-out and a group
  sign-out check each listed variable. After a bundle renames the provider's
  variable, the new variable stays free until the next sign-in moves the
  binding there.
- **Signing out** goes through `signOutTx`. The callers are `DELETE
  .../sign-ins/{provider}`, a sign-in of the same group, and reset.
  `signOutTx` deletes the secret with its bindings and sentinels and marks its
  holders. It removes from `ConfiguredFiles` each credential entry that
  references one of the sign-in's variables
  (`HarnessConfig.WithoutCredentialEntries`), so a new box never installs an
  entry for a variable nothing binds. The binding the sign-in replaced, and a
  sign-in it signed out, are not restored.
- **Delivery.** Every discobox on the config gets the sign-in at its
  variable, over its own binding and the project's there. The secret
  metadata names the sign-in, its provider, its type, its claims and the
  variables it displaces, and the box's launcher writes the login into the
  CLI's own credential store. See
  [resolution](../secrets/DESIGN.md) and the
  [harness launchers](../../../../harness/DESIGN.md#a-sign-in-in-the-launcher).
- **Locking.** A sign-in, a sign-out and a save-back each lock the config's
  row first with `store.LockHarnessConfig`, so they run one at a time. The
  partial unique index `idx_secret_sign_in` allows one sign-in per config and
  provider.

Only these two routes change a sign-in. `resources/secrets` refuses, through
`refuseSignIn` and `refuseSignInBinding`, to change a sign-in's value, routes,
raw opt-in, binding limit, lifetime, refresh command or value expiry, to
delete it, and to make, change or remove a binding of it on its config.
Save-back refuses to save a credential for a variable a sign-in covers.
`HarnessConfig.SignInCovers` says which variables those are: the sign-in's
own, the other variables of its `oneOfGroup`, and their numbered forms. Reset
and config deletion sign out. A project copy leaves sign-ins and their
bindings behind. A re-snapshot only narrows a sign-in's routes, as
[Routes on saved secrets](#routes-on-saved-secrets) says.

## Three file sets, each with one owner

A config's files are three sets, kept **separate** so each writer can replace
its own without reconstructing another's (ADR 26-11-04-028):

| Set | Owner | Written by | Never written by |
| --- | --- | --- | --- |
| `Files` | the bundle | `snapshotImageMetadata` (create, seed, refresh) | any request |
| `ConfiguredFiles` | saved harness changes | save-back (every path), `harness edit` of a saved file; cleared by reset | seed, refresh |
| `FileOverrides` | a person | `fileOverrides` on create/update, `harness edit` of a bundle file; cleared only by `reset --include-overrides` | seed, refresh, save-back, a plain reset |

At each path a sandbox is given the override, else the saved file, else the
bundle's. A save never writes an override (ADR 26-11-04-711 §2): what a box
wrote stays undoable by a plain reset, and at a path an override holds it is
shadowed until the person removes or edits theirs. The CLI sends a person's whole set back with only the named
paths changed (`--file`, `--remove-file`, `--clear-file`), under the revision
it read.

`FileOverrides` is NULL only on a config from before the set existed, whose
person-added files may still sit in `Files`. `splitFileOverrides` moves every
`Files` path the freshly read bundle doesn't declare into it, once, at the
first re-snapshot: `SeedBuiltIns` re-snapshots a built-in whose set is NULL
even when its digests haven't moved, and a refresh splits a config registered
by hand. Until then a write of the set is refused (409, naming the refresh),
since it would end the split. Every config created since holds a non-nil set,
so code that writes one must never write nil.

## A person's environment

The environment is two fields, split the same way (ADR 26-12-15-359 §4):

| Field | Owner | Written by | Never written by |
| --- | --- | --- | --- |
| `Env` | the bundle | `snapshotImageMetadata` | any request |
| `EnvOverrides` | a person | `envOverrides` on update (`harness update --env`, `--remove-env`, `--clear-env`); cleared only by `reset --include-overrides` | seed, refresh, save-back, a plain reset |

`EnvOverrides` holds plain values. `envOverridesFromAPI` refuses a name the
box runs on (`sandboxconfig.RuntimeEnvVar`) and a variable the bundle
declares for a credential — a declared secret or a save-back provider's
variable — with its numbered forms (`NAME_2`): a credential is bound as a
secret and reaches a box as a sentinel. An entry the stored set holds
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

- `reconciler.createOptionsFromSandbox` reads all three sets off the stored
  `HarnessConfig` onto `sandbox.ResolvedHarnessConfig`'s matching fields.
- `poolruntime.agent_client` forwards them across the server→pool-agent
  boundary as three fields on the wire (`pool-agent/api/openapi/pool.yaml`'s
  `ResolvedHarnessConfig` schema), since that boundary is an independently
  generated OpenAPI contract, not a shared Go type.
- `pool-agent/sandboxruntime.buildSandboxDocument` assigns the bundle baseline to
  `sandboxconfig.Document.Image.Files`, and the saved files followed by the
  overrides to `Document.Runtime.Files`, so `sandboxconfig.Effective`'s
  existing `mergeFiles(image, runtime, project)` does the actual overlay-by-path
  — a later runtime entry wins at a path — the same function that already
  merges a project's `.discobox/settings.json` `filesAdd` in
  (`pkg/sandboxconfig/effective.go`). No merge logic lives in this package.

## Routes on saved secrets

A bundle may declare routes on a secret (ADR 26-10-02-924 §2; see
[`harness/DESIGN.md`](../../../../harness/DESIGN.md)). They are snapshotted
with the secret declarations and written onto the secrets in
`ConfiguredSecretIDs` and the config's sign-ins only. A secret a person bound
to the config keeps the routes that person gave it. A re-snapshot narrows a
sign-in's routes to its provider's routes for its type and never widens them.
The sign-in keeps its token URL and client ID. A sign-in whose provider or
variable the bundle dropped keeps its routes until it is signed out.

- A secret a save mints is created with its routes, so the rebind that
  follows hands running sandboxes a sentinel already held to them.
- `syncConfiguredSecretRoutes` appends independent restrictions to every owned saved secret when
  the bundle is re-read (`RefreshHarnessConfigImage`, `SeedBuiltIns`). It runs in one
  transaction with the config's snapshot and marks the sentinel delivery of
  the sandboxes holding a changed secret (`MarkSecretHoldersDirtyTx`), so the
  routes, the snapshot and their delivery commit together; see
  [`sandboxes/DESIGN.md`](../sandboxes/DESIGN.md).

## Reset

Reset (`ResetHarnessConfig`, `POST .../reset`; ADR 26-11-02-152 §3) returns a
config to its bundle's defaults: it deletes the secrets saved changes created
(`ConfiguredSecretIDs`, cascading their bindings, their holders marked). It
signs out the config's sign-ins and clears `ConfiguredFiles`. The bundle
baseline and any secret a person bound to the config by hand stay. A person's `FileOverrides` and `EnvOverrides`
are kept too, unless the caller asks for them to go (`includeOverrides`,
`admin harness reset --include-overrides`; ADR 26-11-04-711 §1, ADR
26-12-15-359 §4). It claims the row's revision first, so a save in
flight against the old overlay conflicts. Nothing about whether the harness can
run changes, so reset is allowed on the project default and on a harness with
nothing saved, which it leaves as it is. The refusal to delete a built-in
points at reset only when there is something saved for it to remove.

`UpdateHarnessConfig` can replace a person's set (`fileOverrides`) or the
saved one (`configuredFiles`), never the bundle's; that is how the CLI's file
editing (`harness edit`, and `f` on the console's harnesses screen) applies
hand edits. An edited saved file stays a saved file and is cleared on reset;
an edited bundle file becomes an override, which a plain reset keeps.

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
- `SandboxRuntime` is this package's whole seam onto sandboxes, and it carries
  save-back's caller-authorized access (`AcquireSandboxHTTPClient`, so a save
  only works from inside a user request); server-authorized delivery of
  committed capture receipts; and config-change fan-outs that rebind
  credentials and upgrade bundle pins.

## Saving local harness configuration

A registered bundle's `SaveBack` definition is snapshotted with its manifest.
The agent reports a redacted preview and retains an immutable, bounded candidate;
only an authenticated user can ask this service to fetch its credential payload.
Preview reads observe running boxes without starting or repairing them, including
when a stop races a console listing. Private capture and acknowledgment calls use explicit agent scopes and are not
proxied as user routes.

A preview's file changes are described from the stored config, never from the
sandbox (`describeCapturePreview`): `previous` is the file a save replaces —
the override over the saved file over the bundle's, at the current revision —
and a removal's `file` is the one beneath the topmost set holding the path
(`fileBeneath`). A save always patches `ConfiguredFiles`, never an override
(ADR 26-11-04-711 §2): at a path an override holds the saved file is shadowed,
and the preview says so. Clients diff the
two; entries already present in the current saved state are omitted, comparing
compact JSON so JSON layout alone is not a change, preserving numeric precision. At overridden paths this
comparison uses the saved file over the bundle, so an override cannot hide a
real saved-file change beneath it. File presence and create-only behavior
remain meaningful. Credentials and pending handoffs are retained. The agent's
immutable candidate and its size limits are untouched by this projection.

`commitCapture` locks the config and bound secret rows, checks the candidate's
identity, manifest and registered definition, and answers 409 for a
credential at a variable a sign-in covers. It then commits a
patch to `ConfiguredFiles`, owned secrets, harness-config bindings, the origin's
sentinels (`MaterializeSandboxSecretsTx`), dirty marks and an idempotency
receipt in one transaction. The origin receives a sentinel for each newly
captured env unless its own binding of the variable wins; other boxes running
the config are marked and materialize it. Missing fields
leave remote state alone. Removing a settings override reveals the bundle baseline;
missing local credentials never delete shared secrets. Provider endpoints and
routes come from registered metadata. Hand-bound secrets survive replacement:
the config receives a new owned secret instead of modifying the user's secret.
An owned secret is updated in place, keeping its binding and every holder's
sentinel, so a save that replaces its value marks its holders
(`MarkSecretHoldersDirtyTx`): their pools are sent the value's new generation
and drop the value they hold, rather than spending the login it replaced on
the next request (#1022).

The receipt contains the accepted baseline, never exported credential values.
A retry after a lost reply reads the receipt and retries acknowledgment rather
than replaying a potentially rotated OAuth token. Only after that durable commit
does the agent install sentinels. An acknowledgment failure reports
`saved-handoff-pending`; the config reconciler retries the pending receipt under
an explicit server-only write scope without waking a stopped origin or asking
for its credentials again. The receipt and dirty mark survive restart. An
unrelated settings or name edit still permits the accepted handoff with
current conditional revisions and the receipt's credential documents. A changed manifest,
harness or binding identity instead sends an explicit superseded acknowledgment:
the origin releases retained accepted credentials without installing stale
sentinels. The receipt is terminal only after the origin accepts that outcome.
An OAuth refresh of the same binding is safe. Local credentials remain usable
until handoff succeeds.
The originating harness and proxy can still race upstream OAuth refresh while
the harness caches real credentials (ADR 26-10-26-573).

Every config row update uses a revision compare-and-swap. The public editor
request carries the revision originally read, so loading the latest row at
request time cannot hide an intervening edit. Save-back instead locks and reads
the current rows and applies the chosen patch regardless of the candidate's
config or credential revisions (ADR 26-11-04-538). At a shared saved path or
captured credential the last commit wins; unrelated fields and personal
overrides survive. A credential marked keep retains the current binding and
value, including a renewal since capture. Receipt replay never reapplies it.
There is one save mode, with no force parameter or revision-conflict retry.

Provider destination policy follows ADR 26-11-04-772: capture and bundle refresh
select by delivered credential type, including numbered accounts, and append
independent `Secret.RouteConstraints` for owned secrets. Previous route lists
remain enforced. Manual bindings are unchanged, except one a new constraint
strands (#1105): a binding naming a body place the constraint allows nowhere
would stay reported as granted while the proxy refused it, and refusing the
config apply or the login save would fail the harness, so the stranded routes
are taken from it (`removeStrandedBindingsTx`): it keeps the routes that still
work, and is removed when no open route is left, each change recorded with the
cause and its holders marked.
A provider marked `manualRoutes`
refuses new automatic capture and adds an empty denying list to an old owned
credential on refresh. The fixed diagnostic directs the person to bind a secret
with explicit endpoint routes. See [the inventory](../../../../harness/credential-destinations.md).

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
