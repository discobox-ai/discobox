# omp Harness Design

The `omp` bundle: omp, "oh-my-pi" (`@oh-my-pi/pi-coding-agent`), a Bun script
that runs on the base image's Bun. Its slug, folder, image and hook provider
are all `omp`. A harness whose credentials are any number of providers'
([ADR 26-10-14-718](../../docs/adr/26-10-14-718-the-omp-harness-imports-its-credentials-and-publishes-through-an-extension.md)).
What every harness shares is in [`harness/DESIGN.md`](../DESIGN.md); this is
what is particular to omp.

## Image

- **`egressHosts`** is empty until omp's hosts are established from its own
  documentation (ADR 26-10-01-032 §3), so a restricted project lists them
  itself.
- **`PI_PROXY` follows `HTTPS_PROXY`** (`proxy-env.sh`, installed as
  `/etc/profile.d/omp-proxy.sh` and sourced by the launcher). omp's Anthropic
  transport is its own client that reads only `PI_PROXY`, and without it
  connects direct, which a sandbox's egress does not allow: every Anthropic
  request hangs into "Connection error.". It is derived rather than written
  into the manifest, where a build in a discobox would rewrite the loopback
  address (ADR 26-10-01-425).
- `ONNXRUNTIME_NODE_INSTALL_CUDA=skip`, at build time and in the image's env
  (the version store installs omp in the sandbox): omp's onnxruntime-node
  dependency otherwise downloads onnxruntime's CUDA build from GitHub on
  install, which no sandbox can use and which hung a build outright.
- **The updater is off**: `startup.checkUpdate: false` in the settings
  overlay (omp only ever announces an update).
- omp's memory backends are off by default and are not pointed at the
  source-data mount.

## Hooks

omp has **no system layer** for hooks or settings. Its lifecycle reaches
JavaScript extensions alone, as opencode's does, so `hook-extension.js` is the
unit, installed beside the launcher; the image's harness files put a one-line
re-export of it in `~/.omp/agent/extensions/discobox-hooks.js`. omp discovers
that directory beside the user's own `extensions:` setting rather than instead
of it — an overlay naming `extensions:` replaces the user's list, which is why
the extension is not named there. It publishes an allowlist of events, each
payload projected to its scalar fields and a tool event's `input`: omp's
payloads carry the system prompt, transcript, images and compaction entries
under many names. The home file can be removed and `--no-extensions` skips
it, which claude-code's and Copilot's hooks survive. The policy baseline is
the `PI_CONFIG_FILES` overlay `/etc/omp/discobox.yml`, scalars only, and two
launch flags (see Credentials and settings).

**omp's session events are the main session's**: omp rebinds every extension
into each subagent session, so the extension publishes `session_start`,
`session_shutdown`, `before_agent_start`, the two compaction events and
`session_stop` only when `ctx.agent.kind` is not `sub`. Tool events are
published for every session. `tool_result` is `PostToolUse` for a failed tool
too, with `isError` in the payload. `before_subagent_spawn`,
`auto_retry_start` and `credential_disabled` have no Claude Code counterpart
and get no canonical name.

## Credentials and settings

The image declares no secrets. A box signs in with `/login`; every omp
browser sign-in (ChatGPT 1455, Anthropic 54545, Gemini CLI 8085, Antigravity
51121, OpenRouter 54549) also takes the redirect URL pasted back, which is the
way when its port is taken on the user's machine.

`harness.providers` declares omp's providers. Three of them carry
the `signIn` a client outside a box runs (ADR 26-12-15-359 §1): `anthropic`
(`pkce-paste`, with pi's scopes), `openai-codex` (`codex-device-code`, as
Codex's) and `xai-oauth` (`device-code`, with the client and scopes pi's xAI
login uses).

- **Credentials live in SQLite** (`~/.omp/agent/agent.db`), and omp moves them
  with `omp auth export` and `omp auth import`: `{version: 1, credentials:
  [{provider, credential}]}`, where a credential is `{type: api_key, key}` or
  `{type: oauth, access, refresh, expires, …identity}`. An import replaces the
  same provider's key and the same account's login, and keeps the rest.
- **One secret per credential**, `OMP_<PROVIDER>_CREDENTIAL`, with `_2` for a
  second account of one provider. A key is a `token`. An OAuth login the
  control plane can renew is an `oauth` secret. Those logins are Anthropic and
  ChatGPT, renewed with the same clients as the claude-code and codex images,
  and xAI, renewed form-encoded. Any other login is a `token` holding its
  access token.
- **Delivery is an `omp auth export` document as a credential document**,
  `.config/discobox/omp-credentials.json`, with sentinels in place of keys and
  access tokens, `refresh` a placeholder (or the sentinel, for GitHub Copilot,
  which stores its token in both), and `expires` far future where the control
  plane renews. An imported sentinel goes out as the request's credential and
  is never refreshed. omp reads ChatGPT's `chatgpt-account-id` from the access
  token's claims, which a sentinel does not carry.

## Credential delivery

`omp-credentials.cjs` puts the delivered logins in omp's store. The launcher
runs it as `launch` before omp starts, and the sandbox agent runs it as
`restore`, the bundle's `credentialRestoreCommand`, every 30 seconds.

- Delivered is each entry of the document that holds a sentinel the box has
  now, with a client sign-in in place of its provider's entries.
- A delivered provider holds exactly the delivered accounts. When
  `omp auth export` shows anything else, the script replaces them all.
- A provider that is no longer delivered loses the accounts that hold an
  earlier sentinel. Every other provider is left alone.
- It writes through `omp-signin-store.ts` under Bun, never `omp auth import`,
  which adds an OAuth login as a second account while a running session stays
  on the first. The store script loads `@oh-my-pi/pi-ai/auth-broker` from
  omp's own install and calls `replaceAuthCredentials`. The API it calls
  (`openLocalAuthCredentialStore`, a synchronous `listAuthCredentials`, an
  asynchronous `replaceAuthCredentials`) is omp 19.7.1's.
- It reads without the credential lock and takes it only to write. `restore`
  leaves a database omp has not created yet for the launch.
- A replaced row stays in `agent.db`, marked disabled, so a replaced real
  token's bytes stay in the file.

- `models.yml` holds literal keys and `!` commands, as pi's `models.json`
  does, so custom providers are configured in each sandbox.
- **The policy baseline** is `PI_CONFIG_FILES=/etc/omp/discobox.yml` in the
  image's env — `startup.setupWizard: false`, whose wizard otherwise stalls an
  unattended launch, and `startup.checkUpdate: false` — and the launcher's
  `--auto-approve` and `--allow-home`. omp has no workspace-trust step;
  `--allow-home` only keeps omp where Discobox started it, since started in
  `$HOME` it otherwise moves itself to a temporary directory. A launch prompt follows `--` as one
  argument: omp sends each positional argument as its own message and reads
  an `@`-led one as a file. A prompt over an argument's limit goes there as
  `discobox-harness-prompt`'s pointer to its file (ADR 26-12-01-209 §3): a
  leading `@path` would attach it, but whether omp puts a file that size whole
  into the first message is unchecked.
- **A resume continues only a session there is.** `--continue` with none for
  this directory opens an empty one and the prompt is lost, so the launcher
  continues only when a session file under omp's sessions root
  (`PI_CODING_AGENT_DIR/sessions`, else `$XDG_DATA_HOME/omp/sessions` once
  that `omp/` exists, else `~/.omp/agent/sessions`) is one `--continue` would
  take: a header naming this directory and no other client, and a title, a
  reply, or a prompt with text. omp writes a header-only file for `/new` and
  before a first prompt is answered, which it passes over. Otherwise the
  launcher starts fresh with the prompt. It matches by header, not by the
  bucket's name, which omp has changed across releases (omp 19.4.9).

## A sign-in from a client

`omp-credentials.cjs` takes the sign-ins from the shared engine (see
[A sign-in in the launcher](../DESIGN.md#a-sign-in-in-the-launcher)) and
writes each as its provider's only account. A sign-in to `openai-codex` sends
no account header, since omp reads the ChatGPT account ID from the access
token and a sentinel is not a JWT.
