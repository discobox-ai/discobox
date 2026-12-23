# OpenCode Harness Design

The `opencode` bundle: opencode 2 (`@opencode/cli`), which replaced opencode 1
(`opencode-ai`) and keeps its credentials in a database rather than a file
([ADR 26-10-15-848](../../docs/adr/26-10-15-848-the-opencode-harness-runs-opencode-2.md)).
What every harness shares is in [`harness/DESIGN.md`](../DESIGN.md); this is
what is particular to opencode.

## Image

- **`egressHosts`** is empty until opencode's hosts are established from its
  own documentation (ADR 26-10-01-032 §3), so a restricted project lists them
  itself.
- **The updater is off**: `OPENCODE_DISABLE_AUTOUPDATE` in the env layer,
  since the agent version store is the version source.
- opencode has no memory feature to point at the source-data mount.

## Hooks

The managed layer is `/etc/opencode/opencode.json`, naming an image-owned
plugin directory by absolute path under `plugins`
([ADR 0147](../../docs/adr/0147-opencode-publishes-its-lifecycle-through-an-image-owned-plugin.md)).
opencode has no command hook at any layer — its lifecycle reaches plugins
and nothing else — so `hook-plugin/` (an opencode 2 plugin: a directory whose
`server.js` default-exports `{id, setup}`; a single file is refused) is what
claude-code, codex-cli and copilot declare as commands, and it invokes the same generic
publisher. It publishes only when `DISCOBOX_HOOK_SOCKET` is set, which keeps
it silent in a build and outside a Discobox terminal. It hears the lifecycle
through the bus, which a plugin subscribes to after opencode starts: the
TUI, which is how the launcher runs a session, creates its session later and
published every event in each run measured, while `opencode run` can create
its session, and exit, before the subscription is up. The managed layer is
read last of all, after the user's global config and a project's, and plugin
entries accumulate across layers rather than replacing, so naming this one
neither loses to a configured file nor drops a plugin the user
added. Its policy baseline is a launch flag rather than a system layer (see
Credentials and settings).

The plugin publishes an **allowlist** of nine bus events plus the tool
domain's `execute.before` / `.after` hooks, published as `tool.execute.before`
/ `.after`, which carry the call's input. opencode's bus carries per-token
events — `session.text.delta` fires for every delta of every message — and a denylist
would publish each event opencode ships next by default. That makes opencode's
trail coarser than Claude Code's on purpose: it records a turn's shape and not
its content. A test in `harness/opencode` reads the allowlist out of the plugin
and fails if an event is published with no canonical name and no entry saying
it has none.

**`Stop`, `StopFailure`, `SessionStart` and `PostCompact` depend on a filter,
not only on a name.** opencode publishes `session.execution.succeeded`,
`session.execution.failed`, `session.created` and `session.compaction.ended`
per *session*, and its subagent tool runs child sessions, so a child's success
is indistinguishable by name from the user's turn ending.
`session.execution.failed` is `StopFailure` because a retried model error is
`session.retry.scheduled` and the execution fails once, after the last retry.
The image's plugin publishes all four for the root session only, learning
that a session is a child from the `parentID` on its `session.created` and
treating an unknown session as the root. If that filter goes, all four
entries in `CanonicalHookEvent`'s table must go with it; a test in
`harness/opencode` runs the plugin against the filtered set it declares and
fails if the two drift apart.

## Launch prompt

The launch prompt is not `--prompt`. opencode 2.4's TUI submits that as soon
as it is drawn, before the model registry holds the project's providers, so
the prompt went to opencode's built-in free model
([anomalyco/opencode#66110](https://github.com/anomalyco/opencode/issues/66110)).
`launch-plugin/` submits it instead; `launch.sh` names the upstream issue
where it chooses between the two. Pinning an opencode without the race was
not taken: the harness installs opencode's latest release.

```mermaid
sequenceDiagram
    participant L as launch.sh
    participant T as TUI half (tui.js)
    participant S as server half (server.js)
    L->>L: mktemp -d, write prompt
    L->>T: exec opencode --standalone --auto
    T->>T: claim prompt (rename to sending), wait for ready
    S->>S: subscribe model.updated (before the registry loads)
    S->>T: write ready at model.updated
    T->>T: sync location data, read the TUI's model choice
    T->>S: session.create(model), session.prompt
    T->>T: open the session, toast "Sent the prompt to provider/model"
```

- **Only a prompted launch loads it**, through that launch's own layers:
  `OPENCODE_CONFIG_CONTENT` (server half) and `OPENCODE_CLI_CONFIG_CONTENT`
  (TUI half), which add to the plugins every other layer names. The launcher
  adds to whatever those variables already hold, a user's own included; only
  a value its edit cannot go into (not an object, or a `permission` or
  `plugins` of another type) is replaced, so opencode always starts. The prompt
  is what `discobox-harness-prompt --message` reads (over an argument's limit,
  its pointer to the box's prompt file, ADR 26-12-01-209 §3), and travels on
  in a `mktemp -d` file named by `DISCOBOX_OPENCODE_LAUNCH`, never an
  argument or the environment; the TUI half takes it once, so a reload or an
  opencode started inside the box, which inherits both layers, sends nothing.
- **The server half only says when the registry has loaded.** A plugin is set
  up before the registry, which plugins may transform, so its subscription
  cannot miss the `model.updated` that ends the load.
- **The TUI half chooses the model, not the server.** The TUI ranks the
  agent's model, the config's `model`, then the newest `/models` choice in
  `model.json`, which the server's default does not read. It re-syncs its
  location data first; read before that, its choice is still the fallback.
- **The box says which model**: a toast names `provider/model`, and each reply
  in the transcript carries the model's name. Someone who has left the home
  screen by then is not moved; the toast offers the session instead. With no
  `ready` after a minute it submits anyway, on whatever the TUI has chosen.
- **The prompt survives a failed submit**, as it did in `--prompt`'s input: it
  is claimed by renaming it to `sending`, the directory goes only once the
  submit succeeds, and a failure is a dialog holding the prompt and its path.

## Credentials and settings

A user connects as many models.dev providers as they like with `/connect`, so
the image declares no secrets at all: their names are only known once
something is connected. See
[ADR 0127](../../docs/adr/0127-the-opencode-harness-runs-opencode-1.md) and
[ADR 26-10-15-848](../../docs/adr/26-10-15-848-the-opencode-harness-runs-opencode-2.md).
ChatGPT's browser sign-in calls back to 1455 and DigitalOcean's to 1456;
ChatGPT also has a headless sign-in, and the rest connect with a key.

`harness.providers` declares opencode's providers. Two of them carry the
`signIn` a client outside a box runs (ADR 26-12-15-359 §1): `openai`
(`codex-device-code`, as Codex's) and `xai` (`device-code`, with the client
and scopes pi's xAI login uses).

- **Every opencode command runs `--standalone`**: the launcher and the
  credentials helper. Without it opencode talks to a per-user background
  service, which outlives the terminal that started it and would run the hook
  plugin in that terminal's environment for every terminal after it.
- **A resume continues only a session there is.** `--continue` with none
  stays on a new session's home screen and the prompt is lost, so the
  launcher asks `opencode session list` first and, when it is empty, starts
  fresh with the prompt through the launch plugin (opencode 2.4.6). A list
  that fails, times out or is not JSON leaves the resume as asked: it says
  nothing about whether a session exists, and a fresh start beside one there
  is would do its work twice.
- **Credentials are rows in opencode's database**, read and written only
  through `opencode auth export` and `auth import`, opencode's own interchange
  format: `{id, integrationID, label, active, value}`, where `value` is
  `{type: key, key}`, `{type: oauth, methodID, access, refresh, expires,
  metadata}`, or `{type: external, methodID}`. Import never updates an id it
  already holds.
- **One secret per provider**, `OPENCODE_<PROVIDER>_CREDENTIAL`, from the
  provider's active credential. The name is stable per provider, so a sign-in
  that replaces a credential updates its secret in place. An `external`
  credential holds no secret, so it has no secret of its own.
- **The secret's type follows how the credential renews.** A key is a `token`.
  An OAuth sign-in whose `refresh_token` grant the control plane can perform —
  OpenAI (ChatGPT, the client and endpoint the codex image refreshes), xAI
  (whose endpoint takes the request form-encoded, recorded as
  `tokenRequestEncoding: form`) — is an `oauth` secret. Any other OAuth sign-in
  (GitHub Copilot; DigitalOcean and Snowflake, which cannot be renewed from
  here) is a `token` holding its access token.
- **Delivery is an `opencode auth export` document, used as a credential
  document**,
  `.config/discobox/opencode-credentials.json`: each entry under the image's
  own id, `cred_discobox_<provider>`, with the sentinel in place of its key or
  access token, `refresh` a placeholder that can never be spent (or the
  sentinel, where the access token is also the refresh field), and `expires`
  far future where the control plane renews the token, so opencode never
  attempts a refresh the sandbox could not complete.
- **`opencode-credentials` puts the delivered accounts in the store.** The
  launcher runs `opencode-credentials sync` before opencode starts, and the
  sandbox agent runs `opencode-credentials restore`, the bundle's
  `credentialRestoreCommand`, every 30 seconds. Delivered is each entry of the
  document and of the sign-ins that holds a sentinel the box has now. The
  script compares them with `opencode auth export`, and only when something
  differs takes the credential lock and:
  1. logs out a `cred_discobox_` account that holds another value or whose
     provider is no longer delivered;
  2. imports the accounts that are missing;
  3. switches to a delivered account that is not active;
  4. then logs out every other account of a delivered provider, one the person
     connected by hand included.

  An account of a provider nothing is delivered for is left alone. `restore`
  leaves a database opencode has not created yet for the launch. `sync` runs
  no `opencode` command while what it last synced is still what is delivered,
  since each command is a standalone server start (10 to 40 seconds on a
  loaded machine). Between a logout and the import a request has no credential.
  A configuration made under ADR 0127 delivers opencode 1's `auth.json`
  instead. The helper reads it with opencode's own legacy mapping. The helper
  is the one place the image's entries are made (`own`).
- **The policy baseline is `--auto`** on the launch, approving every tool use a
  rule does not deny. opencode's system layer, `/etc/opencode`, is its *managed*
  configuration, which outranks a project's own rules, and the user's global
  config is replaced by a configured file. Neither is the place for the
  baseline.
  opencode has no workspace-trust step.
- **Discobox's own settings for the harness** live in
  `.config/discobox/opencode-harness.json`, a plain harness file the image
  declares, and it holds `webSearch`. A person sets it with `discobox admin
  harness edit opencode .config/discobox/opencode-harness.json`. opencode 2 searches with every
  provider by default, through a keyless search service. The launcher reads
  `webSearch`: `false` denies the `websearch` permission through
  `OPENCODE_CONFIG_CONTENT`, which takes the tool away from the model; `true`
  and `null` — the image's baseline — leave opencode's default.

## A sign-in from a client

`opencode-signin.cjs` writes each sign-in to
`~/.config/discobox/opencode-signins.json`, by provider: `{integrationID,
value}`, where the value is `{type: key, key}` or `{type: oauth, methodID,
access, refresh, expires}` with the sentinel as the access token (see
[A sign-in in the launcher](../DESIGN.md#a-sign-in-in-the-launcher)).
`credentials.sh` then drops the delivered document's entries for an
integration a sign-in holds, and delivers the sign-in's entries in their
place. It never edits opencode's own `auth.json`.
