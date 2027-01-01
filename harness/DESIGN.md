# Harness Design

This package owns the shared harness bundle contract (the manifest labels and
their layering, volume and env resolution) and the built-in harness bundles:
their manifests, harness-owned hook definitions, launchers, and the
launch-time credential writers.

A harness has no setup step (ADR 26-11-02-152). Every registered harness runs.
A box on a harness config with no login starts the harness's CLI signed out.
The person can then sign in in one of two ways. A sign-in from a client
outside any box ([A sign-in in the launcher](#a-sign-in-in-the-launcher))
reaches every box on the harness config. A sign-in with the CLI's own command
inside one box reaches no other box, and a login the box is delivered is put
back over it ([Putting delivered logins back](#putting-delivered-logins-back)).
Nothing reads a harness's files out of a
box ([ADR 26-12-18-506](../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)).

## Presentation

The `harness` object declares how a client shows it (`Presentation`:
`description`, `vendor`, `icon`, `accentColor`, `homepage`) beside its
`name`. A layer overrides each
presentation field it declares, and one naming a different harness `id`
from a layer beneath that named one starts the presentation afresh, so a bundle built from another harness's
never shows that harness's vendor or mark. All of it is bundle data, validated for
format with the manifest: plain bounded text, an icon that is SVG path data
alone in a 24×24 view box (`ValidateIconPath`, a grammar walk with size and
complexity bounds; a client sets it as a path's `d` filled with
`currentColor`), a `#RRGGBB` color, and HTTPS links.

A bundle's author supplies and licenses its mark. The built-ins' are
vendors' marks, unmodified but for a uniform scale into the view box:
Claude Code's and Copilot's from Simple Icons (CC0 path data), Codex's the
OpenAI Blossom from OpenAI's brand kit (`cdn.openai.com/brand`), drawn in
the client's text color with no accent, as OpenAI's guidelines want it in
black or white. The other harnesses declare no icon.

## Providers

`harness.providers` (`Provider`, ADR 26-12-15-359 §1) lists the credential
providers a harness signs in to: the variable each login is delivered at, its
types (`token`, `oauth`), `routes` (with `typeRoutes`) or `manualRoutes`,
`multipleAccounts`, and an optional `signIn`. A `manualRoutes` entry has no
fixed destination and takes no sign-in.

`signIn` (`SignIn`) is how a client outside any box signs in: one of three
fixed protocols (`pkce-paste`, `device-code`, `codex-device-code`) with its
endpoints, client ID and scopes, the `encoding` of its code exchange and
renewals (`json` or `form`), and `claims`, values the CLI needs beside the
token, each read from the token response, a JWT in it, or a `GET` of a
declared URL with the access token, by a path of keys. The claim named
`subscriptionType` is the login's plan. `Validate` checks format
only: bounded text, the fields a flow and a claim source use and no others,
and absolute HTTPS URLs without user information or a fragment
(`ValidatePublicURL`). Approving a destination is the client's trust policy,
never the bundle's.

`harness.secrets` stays the only source of `oneOfGroup` and `delivery`. A
variable listed in both `harness.secrets` and `harness.providers` has the same
routes in each. A layer that declares providers replaces the whole providers
list. The server rejects a bundle that still declares `saveBack`. The error
message names where each save-back credential field moved (ADR 26-12-18-506 §2).

The built-ins declare their providers here. Sign-in is on the
entries whose login a client can run: Claude Code's, omp's and pi's
`anthropic` (`pkce-paste`); Codex's `openai`, omp's `openai-codex` and
opencode's `openai` (`codex-device-code`, with the account ID and plan read
from the id_token); and Copilot's `github` and the xAI OAuth entries of omp,
opencode and pi (`device-code`). Every other provider's login is made in a
box, or bound as a key.

A harness is signed out until a box on it is delivered the login its image
declares it needs. Each `required` secret is one need, and the secrets of one
`oneOfGroup` are one need together. An image with no `required` secret and some
providers, as omp and pi have, needs any one provider's credential.
`harness.signInOptional` says the CLI does useful work with no login, so the
harness needs none (ADR 26-12-22-640 §1). Only opencode and shell set it. A
launch on a signed-out harness offers a sign-in or warns. See
[whether a harness is signed in](../server/internal/resources/harnessconfigs/DESIGN.md#whether-a-harness-is-signed-in).

The server stores a login a person makes from a client on the harness
config as a sign-in. The sign-in's secret holds the token URL, client ID and
encoding from the config's snapshot of the provider's declaration at that
moment, and its routes come from the same snapshot. A later bundle never
changes where the sign-in renews. See
[harness configs](../server/internal/resources/harnessconfigs/DESIGN.md#sign-ins-from-a-client).

## Credential documents

A harness lists which of its files are credential documents in
`harness.credentialFiles`. It gives each document's schema in
`harness.credentialSettings` (`harnesscred.Declaration`, embedded in `Image`;
ADR 26-12-18-506 §2). A credential document holds exact JSON objects
`{"$secret":"ENV_NAME"}`. The sandbox agent replaces each such object with the
box's sentinel, but only at a leaf the schema types as a secret kind. The
substitution uses JSON encoding. It has no template language and no access to
the rest of the sandbox's configuration. Every other file is literal, and so
is template-like text inside a credential document that is not such an object
([ADR 26-10-30-457](../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)).
The sandbox agent's design describes how the agent installs credential
documents and how its restore loop writes them back
([Harness credential documents](../sandbox-agent/DESIGN.md#harness-credential-documents)).

The credential lock is the file `~/.config/discobox/harness-capture.lock`. The
sandbox agent holds it while it installs or restores a credential document,
and the launch-time writers and the sign-in engine take it too.

Each launcher owns workspace trust and onboarding for its CLI. Two CLIs,
claude-code and codex-cli, keep trust in a file. Their launchers record trust
in box-local state before starting the CLI. When that state shares a file with
credentials, the launcher takes the credential lock first. The other harnesses
trust through the image's env or a launch flag, or have no trust step. Each
harness's `DESIGN.md` says which.

The launch-time writers put a delivered credential into the box. None of them
reads a credential out of the box. Each writer takes the credential lock and
reads the agent's context file, `~/.config/discobox/harness-sentinels.json`.
That file holds the current `sentinels`, every sentinel the box was ever
delivered (`knownSentinels`), and the variables' `metadata`.
`capture/runtime.cjs` holds Claude Code's `init`, run through its
`claude-code-capture` wrapper. The file names still say "capture" because the
writers began as part of save-back.

- **Claude Code's `init`** writes the `primaryApiKey` sentinel into
  `.claude.json`. For a bound `CLAUDE_CODE_OAUTH_TOKEN`, it also writes the
  credentials file that a credential document would produce, with the token's
  recorded scopes and plan (`claude-code-normalize.cjs`, `credentialsFile`).
  It replaces a value only when the value is absent, is an earlier sentinel,
  or is the file `init` wrote itself.
- **The sign-in writers** ([A sign-in in the launcher](#a-sign-in-in-the-launcher)).
- **omp's and opencode's restore commands**, which import the delivered
  logins into their databases.

A harness whose credentials live in a database (opencode, omp) reads them
through the CLI's `auth export`, never SQL. opencode writes them through its
`auth` commands. `omp auth import` adds an OAuth login as a second account, so
omp's restore writes through the store API that omp itself loads (see
[omp](omp/DESIGN.md#credential-delivery)). The credential lock orders
Discobox's own writers. It cannot order them against a vendor CLI's own OAuth
refresh.

## Putting delivered logins back

A login delivered into a file or a database is put back wherever the box holds
something else, every 30 seconds
([ADR 26-12-23-117](../docs/adr/26-12-23-117-discobox-puts-its-delivered-logins-back-over-a-login-made-in-a-box.md)).
The sandbox agent restores credential documents itself, from what the bundle
declares:

- `credentialSettings[].competing` names the top-level fields the CLI would use
  instead of a delivered login, such as Codex's `auth_mode`.
- `credentialSettings[].derived` names the leaves the CLI derives and stores
  itself, such as the Copilot token pi exchanges.

The agent knows no CLI's store. `credentialRestoreCommand` is the bundle's
command that puts sign-ins and database logins back. The agent runs it every
pass, and the launcher runs it before the CLI starts. The command:

- reads without the credential lock, takes it only when something differs, and
  reads again under it;
- leaves a database the CLI has not created for the launch;
- passes what `auth export` prints only through memory and pipes, never a
  command line, the environment, a file, or its output.

A login delivered as an environment variable, which is how Copilot gets its
login, cannot be put back.

`capture/settings.cjs` bundles the pinned `smol-toml` and `yaml` parsers.
Codex's trust writer (`codex-cli/trust.cjs`) uses it to read Codex's TOML.
`go tool task generate:harness-settings` builds it from `settings-source.cjs`.
Only the codex-cli bundle ships `capture/settings.cjs` and
`settings-LICENSE.txt`. `capture/runtime.test.cjs` and
`capture/signin.test.cjs` test the writers. `TestCaptureRuntime` runs the
first, and `TestSignInWriters` runs the second.

## Image Contract

Built-in harness Dockerfiles use the repository root as their build context,
including release and remote dev builds, so each can copy the shared launcher
scripts in `capture/` into its own feature. The watcher tracks those scripts
for all six coding harnesses. The shell harness carries none of them.

- **A harness is a bundle** ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §2): a `FROM scratch` image of its features, `/features/<name>/`, applied
  and never run, whose labels carry its manifest. The platform is a bundle
  too, and a harness bundle never inherits it: the server composes the
  platform bundle's `10-platform` layer (`PlatformLayer`) under the harness
  bundle's own (`ComposeBundleLabels`). No harness is an image (§10): every
  box runs its provider's image — on the Docker driver, the sandbox base
  image — and the sandbox agent applies its platform and harness bundles at
  every start (§7, `agentlayer`).
- One bundle contains at most one harness. Its identity, seed files,
  secret declarations, credential documents, env defaults, declarative
  volumes, supplementary groups (`additionalGroups`), features, the
  destinations it needs to reach (`harness.egressHosts`, joining the harness's
  egress level and never restricting anything themselves, ADR 26-10-01-032 §3),
  the hooks its wiring publishes (`harness.hooks`, below), and any command
  overrides are published in the bundle's OCI labels (`harness.ImageMetadata`) for
  server-side registration. `image.json` is the authoring source a label is
  compacted from (see `Taskfile.yml`). A bundle with a sign-in writer or a
  launch-time writer also installs `image.json` in the box as
  `<id>-image.json`. Those writers read `harness.providers` from it, so a
  client's sign-in and the box's writers take provider definitions from one
  source.
- **A configure declaration is refused** (ADR 26-11-02-152 §2): a `config`
  key under `harness` — the configure command, its reminder, its callback
  ports — fails to parse (`Image.UnmarshalJSON`), naming the retired key, so a
  bundle written for the removed flow is not registered without the setup
  step its author expected.
- **What a platform has is declared, and what it lacks is the declaration's
  absence** — never a probe at runtime or an optional interface (ADR 0145 §3).
  A bundle declares no `platform` and no `imageKind`, because its steps
  select the platform they run on and the kind of box is its pool's (ADR
  26-10-16-423 §2, ADR 26-11-01-122); a label naming either is refused at
  registration. `ValidateFor` keeps the rules 0145 §§3, 5 set for a
  non-Linux manifest — its one `account` by name alone and the absolute
  `shell` its terminals type into, and no Linux container mechanism — as the
  contract a non-Linux bundle would be judged by. No such bundle is
  registered today: every manifest is a bundle's, judged as Linux, which names
  neither, because both come from the account the sandbox resolves from its
  own passwd database (ADR 0025). `features` says what the filesystem ships
  beyond running commands — `desktop`, `docker` (nested Docker and its runc
  wrapper) — and the platform layer declares both. A feature merges like a
  group: any layer adds one, none removes one. `ImageMetadata.ValidateFor`
  judges the merged manifest by its platform's OS: a non-Linux one with
  volumes, `additionalGroups`, a desktop or nested Docker is refused, each a
  Linux container mechanism its VM has nothing to do with. An image built on a
  base layer from before `features` existed declares none though it ships
  both; nothing reads `features` yet, and the first thing that does has to
  read such a Linux image as the base it is.
- **`egressHosts` is what the agent needs to run, not every host it can use.**
  A harness declares the hosts its CLI's own network documentation lists for
  the API, sign-in and token refresh, and leaves optional features to a level
  a person sets. One whose hosts are not yet established from its own
  documentation declares none (ADR 26-10-01-032 §3), so a restricted project
  lists them itself. Each harness's `DESIGN.md` says which it declares.
- **`usage` says where a harness's model responses are and how to read
  them** (ADR 26-12-01-953 §3): a list of `{hosts, paths, format}`
  (`pkg/modelusage.Route`), its host matched as a secret route's is and its
  path leniently (`secretroute.PathMayMatch`: any reading that could be the
  route's path counts), with a POST for an HTTP format and a WebSocket upgrade for one carried
  that way. Formats are `anthropic-messages` and `openai-responses`; another
  is refused at registration. The server snapshots it on the harness config
  and the pool proxy counts the tokens of each response on those routes.
  Layers add routes; none removes one.
- **A manifest is a stack of layers** (ADR 0086 §2). A bundle's effective
  manifest is `harness.ComposeBundleLabels`: the platform's `10-platform`
  layer, then every `io.discobox.image.v1.<NN>-<name>` label the bundle
  carries in ascending order of that suffix, then its own
  `io.discobox.image.v1` label last (`ResolveImageLabels` resolves the
  bundle's part). Docker inherits a parent's labels and a `LABEL` replaces
  only the key it names, so a third party's bundle built `FROM` a harness's
  carries the layers that one contributed. Layers merge by identity — `env` per key, `volumes`/`files` by path,
  `secrets` by name, groups, egress hosts and hook events by union; a harness's scalar fields
  (a hook provider among them) and commands go to the last layer that sets
  them — and none of them may unset.
  A layer is a fragment: only the merged result is validated, at registration.
  A layer that names an `apiVersion` names `discobox.ai/image/v1`
  (`ImageAPIVersion`), which every manifest Discobox ships declares, or
  `discobox.dev/image/v1` (`LegacyImageAPIVersion`), the namespace it was
  first published in, which bundles already in registries carry; any other is
  refused. A legacy layer is read as it stands, never rewritten, so a config
  snapshotted from such a bundle keeps its manifest digest.
  `00`–`49` is reserved for layers Discobox ships (`LayerNumberReserved`).
  The same inheritance carries `ReclaimLabel` onto every image built `FROM`
  the sandbox base image, as one Discobox may reclaim (ADR 0040); no bundle
  carries it, and registration refuses a "bundle" that does.
- A declared volume says which primary volume backs it (`data` or `cache`),
  and `path` may use `%HOME%` and `uid`/`gid` `%UID%`/`%GID%`; `ResolveVolumes`
  expands them against the sandbox user and judges the path by the sandbox's
  platform (`sandboxpath`), never by the host's. Declared volumes are a Linux
  container mechanism: on any other platform there is nothing to bind, and
  `ResolveVolumes` refuses a declaration rather than ignoring it — which is
  also what keeps `%UID%`/`%GID%`, tokens only a volume carries, to the
  platform where they mean something (ADR 0145 §6). Boot chowns only the
  mountpoint as declared, never what is under it or what the image shipped
  around it, so what an image ships under home keeps the image's ownership. A
  path under `%HOME%` the user must write is a declared volume with
  `%UID%`/`%GID%`; a tree the image ships is handed to a group (setgid and
  `additionalGroups`, [ADR 0107](../docs/adr/0107-homebrew-is-image-content-on-an-overlay-handed-to-a-group.md)); a per-user file is a `harness.files` entry
  ([sandbox-agent REVIEW](../sandbox-agent/REVIEW.md), "Boot cost"). A cache path is per sandbox user unless it declares
  `scope: shared`, which is refused on a `data` path (`ValidateVolume`,
  [ADR 0094](../docs/adr/0094-the-pool-cache-is-partitioned-by-the-sandbox-users-uid.md)).
  An env value's `%HOME%` is expanded by `ExpandEnvHomeTokens`, and left in
  place when the home is not yet known.
- A `data` volume may declare `excludeFromExport`: its backing directory, and
  every declared path beneath it, stays out of an export
  ([ADR 0129](../docs/adr/0129-the-sandbox-agent-reads-the-tree-an-export-carries.md) §2).
  The rule for setting it is that an export carries the discobox's work, not
  what was installed into it — a nested daemon's store or a package manager's
  prefix is excluded, the user's home and the agent's own state are not. It is
  refused on a `cache` path, which never travels (`ValidateVolume`, which also
  judges kind and scope, and which both registration and `ResolveVolumes`
  call). Absent means the path travels.
- A volume's `mode` is a POSIX mode word, and `ResolveVolumes` converts it to
  `os.FileMode` rather than casting: the two agree only on the low nine bits,
  and setuid/setgid/sticky sit far higher up in Go's encoding than in POSIX's.
  A cast loses them silently — nothing errors, and the path is simply created
  without the bit. That matters because setgid on a directory is the only way an
  image can hand a tree to a *group*, which is what it must do whenever the uid
  that will use the tree is not known until the sandbox boots
  ([ADR 0107](../docs/adr/0107-homebrew-is-image-content-on-an-overlay-handed-to-a-group.md) §2).
- **A harness extends a harness, never the platform** (§2). A bundle
  carrying a `10-platform` or `10-sandbox-base` layer of its own was built
  `FROM` the platform, or a release from before bundles' sandbox agent
  image, which would pin the agent
  it was built with, and is refused. It names instead the
  `platformAPIVersion` it needs (`PlatformAPIVersion`), which must be the one
  the platform's layer provides. A bundle carrying a whiteout is refused: its
  layers add feature directories side by side and delete nothing.
- **The harness command is a convention.** The image installs its agent as
  `/usr/local/bin/discobox-harness-run` (`harness.RunCommand`) and the runtime
  types `discobox-harness-run [--resume]`, with nothing after it. `runCommand` and
  `relaunchCommand` in a manifest are *overrides*, and nothing Discobox ships
  sets one. The convention is resolved at registration
  (`harnessconfigs.conventionCommands`), which is where the reserved `shell`
  slug is known — the sandbox knows its harness by the config's generated id
  and cannot tell a login shell from an image that declared nothing.
  The platform's core feature ships `discobox-harness-run` as a shim that
  execs nothing, so a harness installing no agent lands the user at a prompt
  rather than at a `command not found`; a harness bundle's feature overwrites
  it. See ADR 0086 §3, ADR 26-10-16-423 §4 and ADR 26-12-01-209 §2.
- **On Linux every harness runs under the platform's runner.** The
  platform-owned `discobox-primary-run` script runs the resolved command as its
  child, including overrides and resume commands. For the primary it also runs
  the source's `.discobox/scripts/pre-harness`, if any, and reports how the
  harness ended over OSC 7501 (`done` for a zero exit, `error` otherwise), so a
  launcher that fails before its agent reports anything is still seen to have
  ended. A failed hook leaves the login shell for recovery. Harness bundles
  keep their existing launcher contract. See
  [the sandbox launch gate](../sandbox-agent/DESIGN.md#harness-runner-and-launch-gate),
  ADR 26-11-05-719 and ADR 26-12-01-895.
- **A harness declares how it is restarted** on a box whose terminals run on
  rex ([ADR 26-12-12-338](../docs/adr/26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md) §4).
  `/usr/local/libexec/discobox/harness-restart.json`, a root-owned file of the
  bundle's, says whether the CLI reports how to resume it (`reports`, OSC
  7577), the command every start needs that a resume skipping the launcher
  would lose (`prepare`), and rex rules of its own (`rules`). Every harness
  bundle installs its own, `{}` when it reports nothing, in a `restart` step
  with a `check` that `cmp`s the bundled file against the installed one: the
  path is one for the box, and a switch of harness removes nothing the last
  harness installed, so a bundle with none would inherit the last one's.
  `{}` means rex runs the runner with `--resume`. Claude Code is the one
  built-in that reports. The shell harness has no bundle and installs none:
  rex's restore never reads the file for it, so a stale one is harmless. See
  [Restore](../sandbox-agent/DESIGN.md#restore).
- **A wrapper reads the prompt from a file** (ADR 26-12-01-209). The sandbox
  agent writes a terminal's prompt to a file of the run user's alone and
  names it in `DISCOBOX_PROMPT_FILE`. The primary's is the box's prompt, its
  words joined with single spaces, rewritten before every launch; a terminal
  created through the API with a `prompt` keeps its file for its relaunches
  within a boot, and has none after a reboot. With no prompt there is no
  variable. A
  wrapper reads it with core's `discobox-harness-prompt --message`, which
  prints the prompt when it fits in one argument (100,000 bytes, defined
  there and nowhere else) and, over that, a pointer asking the agent to read
  the whole file. Every built-in uses the pointer above the limit; a harness
  may hand its CLI the file natively instead only where a test shows the CLI
  puts the whole file into its first message. The prompt is text, never an
  option: each wrapper hands it where its agent cannot parse it as a flag —
  after `--`, joined to its flag, or (opencode) in a file its launch plugin
  reads, see [opencode's design](opencode/DESIGN.md#launch-prompt) — so a
  prompt that starts with a dash ("--verbose does nothing") is still the
  prompt. Nothing but `--resume` is typed after the command — a terminal
  takes a prompt and no arguments (a command with arguments is a plain
  exec) — so a wrapper ignores any other argument. This is the wrapper's half
  of the convention and part of what a third-party harness bundle signs up
  for. Each included `launch.sh` is tested by running it under a POSIX shell
  with a stubbed agent and the real `discobox-harness-prompt`
  (`internal/launchertest.TestDelivery`, or opencode's own `runWrapper`,
  which also stubs its credentials store and reads the launch plugin's
  handoff).
- **The prompt is there on every launch**, relaunch included (ADR 0086 §4):
  the agent rewrites the file each time. A wrapper resuming a session ignores
  it — each included launcher replaces it with its own resume flag, while
  a launcher finding nothing to resume starts a fresh session with it (each
  harness's `DESIGN.md` describes its session check). A person at the shell after a failed
  launch runs `discobox-harness-run` again and the prompt is still there;
  `cat "$DISCOBOX_PROMPT_FILE"` shows it.
- The resolved manifest is snapshotted onto the harness config at registration
  and re-snapshotted later — by `SeedBuiltIns` whenever a built-in's bundle
  reference, its digest or the manifest composed from it on the platform's
  layer (`ManifestDigest`) has moved, and by `RefreshHarnessConfigImage` when
  an owner re-inspects a user-registered bundle. A snapshot is a cache of a
  mutable tag's current contents, not a permanent record (ADR 0016).
- Runtime commands are never supplied by the server or pool-agent: the
  harness's feature installs its CLI when a box provisions it, as the next
  point says.
- Each harness folder owns its `Dockerfile`, `image.json`, launcher, writers,
  and other image-specific assets. The folder is the harness's feature
  ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §4): its `provision.yaml` installs the CLI (`install-cli.sh`) and places
  each file where the harness reads it, requiring the platform features it
  runs on (`node`, and `bun` for omp). An npm CLI is installed by the node
  feature's `npm-global`: with the npm the node feature chose (adopted or
  its own), into Discobox's prefix `/usr/local/lib/discobox/npm`, its
  commands linked into `/usr/local/bin` — never `npm install -g`, whose npm
  and prefix are whatever the box's PATH finds, on boxd one user's nvm. The
  `cli` step's `check-cli.sh` (`npm-global check`) puts it back when it
  left the prefix or was shadowed. Launchers and their writers
  run `node` by name: the node feature links the chosen one into
  `/usr/local/bin`. See
  [`provision`](../sandbox-agent/provision/DESIGN.md#where-a-feature-installs).
- **A harness Dockerfile builds one artifact, its bundle** (§2): one `FROM
  scratch` stage, `bundle`, holding the feature's files under
  `/features/<feature>/` and the manifest in labels, published as
  `discobox-harness-<name>`, the name a box applies and a third party builds
  `FROM`. `harness/shell`'s bundle carries no feature, only its label. A
  published harness bundle is one `linux/amd64` manifest with no attestations
  — its content is the same on every architecture, and its steps select
  theirs when they run — where the platform bundle is a multi-platform
  index: Linux on amd64 and arm64, and darwin on arm64 (ADR 26-11-11-963 §9),
  each entry with its own platform layer.
- **A manifest argument is required, not optional.** `LABEL key=${ARG}` with no
  argument passed labels the image with the empty string, which is a build
  mistake that produces a working image nothing can register — so the platform
  stage of `sandbox-agent/Dockerfile` and every harness bundle stage refuse the
  build through `${ARG:?}` when their argument is missing, rather than leaving
  it for a server to report at seed time. Any build path publishing these
  (`build:*`, `release:images`, the development watcher) passes it.
- **The platform layer** (`10-platform`) is `sandbox-agent/image.json`, beside the Dockerfile that
  labels it, on the platform bundle's Linux entries; its darwin entry's is
  `sandbox-agent/image.darwin.json` (the env and PATH of a macOS sandbox, and
  no volumes, groups, desktop or Docker). `image.json` carries what is true of every Linux box the platform provisions
  rather than of any harness:
  - `DISPLAY=:0`, because the platform's `desktop` feature installs the
    socket-activated desktop (Xorg dummy on `:0`, Xfce, x11vnc, websockify — see
    [`sandbox-agent/DESIGN.md`](../sandbox-agent/DESIGN.md)).
    Without it nothing in a sandbox can open a window: `DISPLAY` reaches an exec
    only through `sandbox.json`'s env, which is where the image layer lands. It
    is safe to declare always because nothing runs until something connects —
    `xvfb.service` is `static`, pulled up on demand by the proxy service
    `x11-display.socket` activates — so
    an unused `DISPLAY` starts no X server.
  - `%HOME%` is a `data` volume owned by the sandbox user. It keeps user
    files and configuration across rebuilds and exports, with separate cache
    mounts for the disposable paths beneath it.
  - `/var/lib/discobox` is a `data` volume that carries sandbox-agent state.
    The nested `/var/lib/discobox/harness-capture` declaration keeps a
    backing path mounted with mode `0700` and out of an export. An older
    agent kept save-back's checkpoints at that path. An agent of this release
    empties the path when it starts. Boot also excludes that state from
    ancestor backing trees when it exports older layouts. If the declaration
    were dropped, an existing box's backing tree would sit where the agent
    can no longer reach it. See
    [Harness credential documents](../sandbox-agent/DESIGN.md#harness-credential-documents).
  - The four `/nix` volumes: `/nix` on `cache` with `scope: shared`, with
    `/nix/var/nix/profiles`, `/nix/var/nix/gcroots` and
    `/nix/var/nix/daemon-socket` carved back onto `data`. The store is
    pool-shared, so a closure one sandbox realizes is free for the next; the
    per-user profile state is not, because both are keyed by username and every
    sandbox in a pool runs the same user. A cache path is always a plain
    bind, which would hide a store installed at `/nix`, so the platform's `nix`
    feature puts the store it installs at `/usr/local/lib/discobox/nix`.
    `discobox-nix-seed.service` copies that store into the cache. See ADR 0075.
    `daemon-socket` is per-sandbox for a different reason: it holds the address
    each sandbox's own `nix-daemon.socket` listens on, and a socket path on a shared
    directory names one listener for the whole pool. Nothing else the image
    listens on lives under `/nix` (ADR 26-10-14-129; the wiring is in
    [`sandbox-agent/DESIGN.md`](../sandbox-agent/DESIGN.md)). All three
    carve-outs are `excludeFromExport`: `profiles` and `gcroots` point into
    `/nix`, which never travels, and a socket file is nothing to carry.
    `nix-seed`'s per-sandbox stamp lives inside `profiles`
    (`.discobox-seeded`), so a restore that left the profiles behind re-seeds
    them rather than trusting a stamp that travelled without them.
  - The Homebrew prefix, `/home/linuxbrew/.linuxbrew`, as a `data` volume:
    the platform's `brew` feature installs Homebrew there, and a sandbox's own
    installs persist. Boot wires it as an overlay or as a bind
    ([`sandbox-agent/DESIGN.md`](../sandbox-agent/DESIGN.md) says which). The
    tree is handed to the `brew` group rather than to a uid
    ([ADR 0107](../docs/adr/0107-homebrew-is-image-content-on-an-overlay-handed-to-a-group.md)).
    It is `excludeFromExport`: `brew install`'s results are the same kind of
    thing as `apt-get install`'s. The record of how the volume was wired stays
    behind with it, so a restored box wires the prefix as a new box does. Its
    Homebrew is the snapshot's, or the one the `brew` feature installs again.
  - The **agent version store**, `%HOME%/.local/share/discobox/agents` on
    `cache`, and npm's download cache `%HOME%/.npm` beside it
    ([ADR 0114](../docs/adr/0114-a-sandbox-pins-its-agent-version-from-a-pool-cached-store.md)).
    The store holds one directory per agent version, so a sandbox can be
    pinned to one while the pool moves on; `~/.npm-global` is deliberately
    *not* cached, because npm's global tree is unversioned and is ahead of
    `/usr/local/bin`'s shims on PATH.
  - No container runtime's state (`/var/lib/docker`, `/var/lib/containerd`,
    and Kubernetes'): it stays on the box's root, a container's anonymous
    volume or a machine's root disk, never a declared volume, since a
    machine's data root can be FUSE, which no overlay upper directory takes
    ([ADR 26-11-23-993](../docs/adr/26-11-23-993-container-runtime-state-is-on-the-boxs-root-never-on-a-declared-volume.md)).
    It is not exported.
  - `features`: `desktop` and `docker`, because a manifest that leaves a
    feature out has not got it. The platform's `desktop` feature installs the
    desktop. Its `docker` feature installs no Docker: it configures the Docker
    that the box's image already has.
  - The rest of the persistent and cached paths, the `brew`, `docker`, and
    `kvm` supplementary groups, the `NIX_*`/`HOMEBREW_*`/`PATH`/
    `NPM_CONFIG_PREFIX` env, and the pnpm `storeDir` seed file.
- Among built-in harnesses, only
  [Claude Code](claude-code/DESIGN.md#memory-and-temp-tree) adds a `data` path,
  `/var/lib/claude-code`, for its user-owned session scratchpads.
- **The agent version a sandbox runs comes from that store, not from the
  image** ([ADR 0114](../docs/adr/0114-a-sandbox-pins-its-agent-version-from-a-pool-cached-store.md)).
  A harness bundle's feature declares what it installed in
  `/usr/local/libexec/discobox/agent.conf` (`AGENT_PACKAGE`, `AGENT_BIN`, and
  optionally `AGENT_IMAGE_DIRS`, where its own copy is read from when not
  Discobox's npm prefix), and the platform does the rest from
  `/etc/profile.d/sandbox-agent-store.sh`: `discobox-agent-store pin` points
  `~/.local/bin/<bin>` at the newest version in the store, once per sandbox and
  never again (a pin for another package of the same command, left by an
  earlier image, is replaced), and a detached `refresh` advances the store at most twice a day
  per pool user. Launchers are untouched by this — the pin is ahead of
  `/usr/bin` on PATH, so `launch.sh` still just runs its agent — and an image
  with no `agent.conf` (the `shell` harness) is unaffected. Because the store is
  the version source, each image also turns its agent's own updater off, in
  its env layer or its system config (each harness's `DESIGN.md` says how).
  `discobox-harness-upgrade` is the by-hand "newest, now".
- An image says what the discobox terminal can do when its agent will not
  infer it, in its own env layer, never every exec's default: an env layer
  reaches every exec in the box, and other programs read the same variables
  (claude-code's `FORCE_HYPERLINK=1`).
- **A sign-in's callback port needs no declaration.** A browser sign-in ends
  at a callback server on the CLI's own localhost, at a port the identity
  provider registered or one picked each run. The console's workspace forward
  binds each port a box listens on at its own number when that number is free
  on the user's machine, which is where the redirect sends the browser; when
  it is taken, the CLI's device-code or paste-back sign-in is the way. The
  configure flow's declared, exactly-bound ports are retired with it
  (ADR 26-11-02-152 §2, superseding ADR 26-10-09-867).

## Driver Model

- `harness.Driver` identifies one built-in harness's included bundle through
  `ID()` and `Definition()`, and nothing else. The definition catalog is a
  registration shortcut — seeding reads only a definition's `ID` (the slug),
  `Name` and `Bundle` (`harnessdefs.Seeds`); runtime metadata comes from the
  bundle's labels, composed on the platform layer. A driver holds no behavior
  a harness bundle cannot declare for itself — that is what keeps a
  third-party harness a pure registration story.
- A `Definition` names its bundle, `discobox-harness-<id>`, through
  `harness.BundleRef`, never as a literal, as `PlatformBundleRef` names the
  platform bundle. One `BundleRegistry`/`BundleTag` pair backs every one,
  unset and `local` by default and overwritten at link time by a release
  (`Taskfile.yml`'s `release:binary`), so the built-in harnesses a binary seeds
  are the bundles that shipped with it. One pair rather than a reference per
  bundle: a release publishes them together, and independent references could
  disagree about which release a sandbox is running.
- A harness's **platform** is not a definition's to declare (ADR 0145 §1). A
  bundle names none: one artifact for every architecture, whose steps select
  the platform they run on, so a pool of any platform runs it, and the
  control plane records no harness platform: a sandbox's is its pool's (ADR
  26-11-01-122). See
  [`resources/harnessconfigs/DESIGN.md`](../server/internal/resources/harnessconfigs/DESIGN.md).
- A harness has no setup command. In a box on a harness config with no
  login, every included coding harness starts signed out. See
  [Credentials](#credentials).
- Provider-specific implementations live in one folder per harness, each with
  its own `DESIGN.md` (and `REVIEW.md` where it has pitfalls of its own) for
  what is particular to it, such as its image, hooks, memory, credentials and
  launcher:
  - [`claude-code`](claude-code/DESIGN.md) — Claude Code.
  - [`codex-cli`](codex-cli/DESIGN.md) — OpenAI's Codex CLI.
  - [`opencode`](opencode/DESIGN.md) — opencode 2 (`@opencode/cli`).
  - [`copilot`](copilot/DESIGN.md) — GitHub Copilot CLI (`@github/copilot`).
  - [`omp`](omp/DESIGN.md) — omp, "oh-my-pi" (`@oh-my-pi/pi-coding-agent`),
    on the Bun that the platform's `bun` feature installs.
  - [`pi`](pi/DESIGN.md) — pi (`@earendil-works/pi-coding-agent`), the agent
    omp descends from, on the base image's Node.
  - [`shell`](shell/DESIGN.md) — the login shell, and the end of the
    resolution chain.
- `registry` is the list of harnesses a release ships, exposed as
  `Definitions()` for the control plane to seed built-in harness configs. It is
  a manifest, not a dispatch table: nothing looks a driver up by harness type at
  runtime.

## Managed Layers

Prefer managed or system-owned configuration layers so hook capture is not
subject to repo trust prompts or user/project override. The hook definition
is an image-owned compatibility unit, versioned with the CLI it is written
for; no Go code in this package constructs or merges a harness's hook format,
or writes or merges its settings.
Where a CLI has no system layer for hooks, its lifecycle reaches an
image-owned plugin or extension that the CLI discovers beside the user's own,
never instead of them, and which publishes an allowlist of events rather than
a denylist, so an event the CLI ships next is not published by default.

| Harness | Hook layer |
|---|---|
| [claude-code](claude-code/DESIGN.md#hooks) | `/etc/claude-code/managed-settings.json` |
| [codex-cli](codex-cli/DESIGN.md#hooks) | `/etc/codex/hooks.json`, beside the `/etc/codex/config.toml` system layer |
| [opencode](opencode/DESIGN.md#hooks) | plugin named by `/etc/opencode/opencode.json` ([ADR 0147](../docs/adr/0147-opencode-publishes-its-lifecycle-through-an-image-owned-plugin.md)) |
| [copilot](copilot/DESIGN.md#hooks) | `/etc/github-copilot/policy.d/discobox.json` |
| [omp](omp/DESIGN.md#hooks) | extension in `~/.omp/agent/extensions/` (no system layer, [ADR 26-10-14-718](../docs/adr/26-10-14-718-the-omp-harness-imports-its-credentials-and-publishes-through-an-extension.md)) |
| [pi](pi/DESIGN.md#hooks) | extension in `~/.pi/agent/extensions/` (no system layer, [ADR 26-10-15-259](../docs/adr/26-10-15-259-the-pi-harness-delivers-auth-json-and-exchanges-copilot-in-the-sandbox.md)) |

Every published event runs
`discobox-hook-publish --provider <provider> --event <name>`, the sandbox
agent's generic publisher. Claude Code's `SessionStart` also runs rex's own
hook ([Claude Code](claude-code/DESIGN.md#hooks)).

Each harness's `image.json` declares what its wiring publishes, as
`harness.hooks`: the `provider` it publishes as, which a canonical name is
looked up by and need not be the harness's ID (codex's is `codex`, its
provider `codex-cli`), and the `events` (`{"events": []}` for shell, which
wires none). The server snapshots the list onto the harness config with each
event's canonical name, and `discobox wait --until WORD` refuses a bare hook
word the box's harness does not publish; `hook:NAME` is not checked
([ADR 26-12-01-879](../docs/adr/26-12-01-879-wait-until-refuses-a-hook-the-boxs-harness-does-not-publish.md)).
The declaration and the wiring are one fact in two places, so each harness's
own test (`TestImageDeclaresTheHooksItsWiringPublishes`) hands what its wiring
publishes, read by that package's own parser, to `internal/hooktest`, which
fails unless `image.json` declares the same provider and events; a wiring
change updates `image.json` in the same change. `TestEveryHarnessDeclaresItsHooks`
fails for a harness that declares none.

## Canonical hook event names

A harness names its lifecycle events as it likes, and a caller waiting for one
should not have to know which harness a terminal runs. `CanonicalHookEvent`
(`hookevent.go`) answers Claude Code's name for another harness's event, or the
empty string when Claude Code has no name for it
([ADR 0146](../docs/adr/0146-a-hook-keeps-the-name-its-harness-used-and-gains-a-canonical-one.md)).
The sandbox agent's store calls it as it records each hook — one owner, so no
writer can store a row whose two names disagree — and keeps both names; a wait
or an audit filter then matches either.

- **Claude Code's vocabulary is the canonical one**, so `claude-code` is absent
  from the table and passes through — including events added after the table
  was written, which is the case a table would get wrong.
- **An agreement on spelling is recorded, not assumed.** Codex adopted Claude
  Code's hook vocabulary wholesale, and each of the 11 events it shares is an
  entry mapping a name to itself: two harnesses spelling an event the same way
  is a fact about how they were built, not a contract.
- **An event with no Claude Code counterpart gets no canonical name**, never a
  copy of its own. Codex's `Interrupt` is one; each harness's `DESIGN.md`
  names its others. Copying it in
  would squat a name Claude Code has not chosen, so that when Claude Code does
  choose one, stored hooks already claim it.
- **A session event is the user's session's.** A harness whose subagents run
  as sessions of their own publishes session-scoped events (turn end, start,
  compaction) for the root session only, or a child's turn ending would be
  indistinguishable from the user's; the filter is part of what the table
  entry means, and goes with it (opencode's and omp's `DESIGN.md` say how
  each filters).
- Each image's hook config and this table are kept together by a test in that
  harness's package: publishing an event without deciding what it is called
  across harnesses fails the build.

## Source-scoped memory

The runtime exposes opaque durable data for the primary source at
`/.discobox/data-per-source/primary` in every sandbox — shared by source key,
or private to the sandbox when there is no key to share it under (see
[`pool-agent/DESIGN.md`](../pool-agent/DESIGN.md)); only harnesses
interpret anything beneath it. A harness whose CLI has a memory feature that
can be pointed at a directory keeps its memory there in its own namespace;
one whose CLI has none, or none it can be told where to keep, leaves it
unused (each harness's `DESIGN.md` says which):

- **Memories are keyed by the sandbox user's uid**, as the pool cache is (ADR
  0094): each harness stores them under `.../users/<uid>/harnesses/<name>/`.
  Every sandbox on a source mounts the same tree whatever uid it runs as, so
  sandboxes that agree on a uid share memories and ones that do not neither
  share nor collide. Pool-agent chowns the mount root to the latest creator,
  so the launcher makes `users` (root-owned) and its own `users/<uid>` (0700)
  through the sandbox user's sudo grant rather than relying on who owns the
  parent. Memories written before the partition, at `.../harnesses/<name>/`,
  are copied into it once, and only for the uid that owns them. A launcher
  that cannot make the partition leaves the CLI on its local default.
- The path is the CLI's environment, not a launch flag, wherever the CLI
  allows: the harness terminal launches at sandbox start, and the CLI typed
  into any shell afterwards must find the same memory. It lives in a layer
  a harness config's file override does not replace (claude-code: a managed drop-in;
  codex-cli: its system layer and a bind mount).

Pool-agent and sandbox-agent know only the generic source-data mount and never
a harness memory format.

A harness's *policy* baseline turns its CLI's own approval prompts and inner
sandbox off, since the sandbox is the isolation boundary. Where the baseline
lives decides whether a harness config's file override can replace it, so
each harness chooses the place. codex-cli uses a system layer that the user's
settings file cannot replace. opencode, copilot, omp, and pi use the image's
env or a launch flag. claude-code uses a bundle default in the user's own
settings file, and a file override deliberately takes precedence over that
default. Each harness's `DESIGN.md`
says where its baseline is and why.

## Credentials

A harness has no setup command (ADR 26-11-02-152). A person signs in to a
harness config from the CLI or the console, outside any box, and every box on
it starts with the CLI signed in (see
[A sign-in in the launcher](#a-sign-in-in-the-launcher)). A box on a config
with no login starts its CLI signed out. The person can sign in inside that box
with the CLI's own sign-in, and that login reaches no other box. A harness
config's own files (`FileOverrides`, its file overrides) and the secrets bound
to it reach every box on the config. Credentials arrive as sentinels in the
credential document the CLI reads. Settings arrive as literal files. Each
harness's `DESIGN.md` says what its CLI reads and how Discobox delivers it.

**A credential never reaches another sandbox.** Delivery is a sentinel the
proxy swaps for the real value on an outbound request, only while a binding
covers it. A login made inside a box with the CLI's own sign-in reaches no
other box.

**A secret may declare routes** (`Secret.Routes`,
[ADR 26-10-02-924](../docs/adr/26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md)):
where the harness itself sends the credential, the image's alone. Each route
uses the shared [credential route model](../pkg/secretroute/DESIGN.md).
A sign-in's secret takes its routes from the provider's declaration. A
manually bound secret keeps its owner-approved routes. A harness names the
endpoints and scopes it needs for each credential it declares.

**A secret may declare a `rejectionScope`** (`harness.RejectionRule`: a host,
and path prefixes on a segment boundary), naming the requests that answer for
the credential; only what an upstream makes of one of them draws or clears
the refused credential's band. A harness whose API answers the same
everywhere declares none
([ADR 26-10-13-595](../docs/adr/26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md)).
A rule may also list `statuses`: the `4xx` statuses besides `401` that mean
its upstream refused the credential, which the proxy then retries and reports
as a `401`. A `401` is always one and is never listed, and `407`, `429` and a
duplicate are refused
([ADR 26-12-01-379](../docs/adr/26-12-01-379-a-harness-declares-the-statuses-that-refuse-its-login-and-the-proxy-reports-them.md)).
Each harness's `DESIGN.md` names its scope, if it has one.

A browser sign-in's callback reaches a box through the console's workspace
forward, at its own number when that is free (see [Image Contract](#image-contract));
every built-in also offers a device-code, paste-back or key sign-in for when
it is not.

Literal settings and explicit credential references follow [ADR 26-10-30-457](../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md).

## A sign-in in the launcher

A sign-in made from a client reaches a box as a sentinel at its variable, like
any bound secret, and the secret metadata names it: provider, type, claims
and the variables it displaces (ADR 26-12-15-359 §3). The bundle's restore
command writes it into the CLI's own credential store, before the CLI starts
and every 30 seconds after. The CLI then prefers the sign-in over a login in
the config's file overrides and over a login made in the box.

```mermaid
flowchart LR
    agent["sandbox agent"] -->|"harness-sentinels.json: sentinels, metadata"| engine["signin.cjs"]
    image["<id>-image.json: harness.providers"] --> engine
    engine -->|"one entry per signed-in provider"| writer["<id>-signin.cjs"]
    writer -->|"edits"| store["the CLI's credential files"]
    engine --> record["~/.config/discobox/<id>-signin.json"]
```

- **One engine, a writer per harness.** `harness/capture/signin.cjs` is the
  sign-in engine. Every bundle with a writer installs it in
  `/usr/local/libexec/discobox/harness-capture/`. The launch-time writers in
  `runtime.cjs` use the engine's `safePath`, `atomic`, and `withheld`, so the
  launch-time writers and the engine write files and withhold variables the
  same way. The engine takes a sign-in only for a provider the bundle
  declares, whose variable matches, and whose sentinel the box holds.
  A writer, `<id>-signin.cjs`, says what the entry is in that CLI's format.
  It returns JSON edits (`edits`: keys to set, keys to remove, and keys the
  CLI derives, per file). omp keeps its credentials in a database, so its
  restore command takes the sign-ins from the engine and writes them itself.
  Nothing in the engine knows a provider.
- **It is the file harnesses' restore command.** Each bundle declares
  `signin.cjs ... restore` as its `credentialRestoreCommand`, and runs the same
  before its CLI starts, going on if it fails. `launch.sh` runs it, except in
  a harness whose restart declaration names a `prepare` script, as Claude
  Code's does: that script runs it, so a session resumed without the launcher
  gets it too. With
  `restore`, the engine first reads without the credential lock and, only when
  a file differs, runs itself again under `flock` on
  `~/.config/discobox/harness-capture.lock`. A failure prints which file it
  could not write and never an error's detail. The sandbox agent writes the
  context file for every harness while the box has a sentinel or a sign-in.
  After a sign-out, the agent keeps writing the context file for as long as
  the file exists. The engine therefore sees the sign-out, even in a box with
  no credential file to install.
- **The engine removes only its own entries.** It records each key it wrote,
  with the value and sentinel, in `~/.config/discobox/<id>-signin.json`,
  before and after it writes. After sign-out it removes a recorded key that
  still holds the sentinel or the recorded value, and the keys written with
  it. A key the CLI rewrote since is left alone. A file that this leaves
  holding nothing is removed, since a CLI can read an empty file as a login
  (Codex reads `{}` as ChatGPT and will not start). It writes through no
  symlink, atomically, and keeps the file's mode.
- **It removes a credential the CLI would prefer.** A CLI that prefers one
  credential over another, such as Claude Code's `primaryApiKey` over its
  OAuth tokens, has the other removed when the sign-in is written.
- **A person's files are not edited.** The agent's install leaves out an
  entry of a credential document for a variable the sign-in displaces or has
  no sentinel (`harnesscred.InstallableCredential`). It writes what is left
  into the file there entry by entry (`harnesscred.Declaration.Restore`), so
  it never replaces the launcher's entry for a provider the document lacks.
  The restore loop follows the same rule.

Each harness's `DESIGN.md` says what its writer writes. Copilot has none: it
reads its variable.

## Credential destination policy

Built-in static secrets and providers declare destination policy in their
manifests (ADR 26-11-04-772). Per-type `typeRoutes` overrides common `routes`;
`manualRoutes` says why a provider has no fixed destination. An
account-specific endpoint is one such reason. See [the inventory and evidence](credential-destinations.md).
The shell harness collects no credentials. Server-side refresh endpoints are separate from
sandbox access-token spending.
