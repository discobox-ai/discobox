# Claude Code harness

Anthropic's Claude Code CLI. Its declaration is [`harness.json`](harness.json) and its vendor
operations are [`adapter.ts`](adapter.ts); what every built-in shares, and
when each part runs, is [`../DESIGN.md`](../DESIGN.md#built-in-harness-shape).
This file is what is particular to this vendor.

| Identity | |
| --- | --- |
| Directory | `claude-code` |
| Harness ID and built-in config slug | `claude-code` |
| Hook provider | `claude-code` |
| Bundle | `discobox-harness-claude-code` |
| Package and command | `@anthropic-ai/claude-code`, `claude` |

## What it declares

- **Launch**: the prompt after `--` (form `separator`), so one that starts with a
  dash, or names a subcommand, is still the prompt; a relaunch is `--continue`,
  only when there is a conversation to continue (`resumeNeedsSession`, see
  [Resume](#resume)); no `retry`.
- **Environment**: telemetry, error reports, `/feedback` and the updater off,
  `FORCE_HYPERLINK=1`, and `CLAUDE_CODE_TMPDIR` on a `data` volume (see
  [Environment, egress and memory](#environment-egress-and-memory)).
- **Settings**: the seed `.claude/settings.json` (dark theme, bypass
  permissions, claude.ai connectors off); no policy asset: the managed layer is the generated hooks
  file.
- **Local state**: `local-state` trust (onboarding, the auto-mode nudge, the
  working directory's trust, in `.claude.json`); `managed-setting` memory, the
  drop-in `/etc/claude-code/managed-settings.d/discobox-memory.json`.
- **Credentials**: `ANTHROPIC_API_KEY` and `CLAUDE_CODE_OAUTH_TOKEN`,
  file-delivered, with routes and a rejection scope; four `egressHosts`; a
  `file` store, `.claude/.credentials.json`.
- **Hooks**: `command`, Claude Code's format, at
  `/etc/claude-code/managed-settings.json`, every documented event.

## Adapter operations

- `credentials`: `logins` reads both credential documents (`capture.credentialFiles`):
  the store's own, `.claude/.credentials.json` (the subscription login), and
  `.claude.json` (the API key), which it shares with the box's onboarding and
  trust map and is never exported as a file; `token`; `renewable`; `renew`
  (the subscription login, `oauth`); `signedOut`: a signed-out credentials
  file is no login to keep; `deliver` (each login into the document it came
  from; the API key's only creates `.claude.json`), `compose`, `replace`.
- `sessions.has`: whether this directory has a conversation to continue (see
  [Resume](#resume)).
- `localState.prepare`: the trust and onboarding merge, and the API key's
  sentinel, preserving a newer local login.
- `oauth` and `credentialsFile` are also what `scripts/nested-claude-auth.sh`
  builds a nested login from.

## Environment, egress and memory

- **`egressHosts`** names the four hosts Claude Code's network documentation
  lists for the API, sign-in, token refresh, and claude.ai connectors
  (`api.anthropic.com`, `claude.ai`, `platform.claude.com`,
  `mcp-proxy.anthropic.com`). Plugins, the changelog, artifacts, and Chrome
  are optional and left to a level a person sets.
- **Claude Code sends no telemetry.** `environment.static` sets
  `DISABLE_TELEMETRY`, `DISABLE_ERROR_REPORTING` and `DISABLE_FEEDBACK_COMMAND`
  for every discobox on it, restricted or not: telemetry, error reports, and
  `/feedback` (`/bug`) are off, from an unrestricted discobox too. Its other
  background calls are not held back (pull request status through `gh`, quota
  probes, plugin and MCP directory lookups); a restricted discobox's proxy
  refuses those its egress does not allow. Not
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, which holds those back as well:
  it also stops Claude Code titling the session, and that title is what names
  a box while its agent is idle (ADR 26-10-31-618).
- **The updater is off**: `DISABLE_AUTOUPDATER` in `environment.static`, since
  the agent version store is the version source.
- **`FORCE_HYPERLINK=1`.** An exec the console opens is given
  `TERM=xterm-256color` and nothing that says its terminal takes OSC 8
  hyperlinks, which Claude Code asks for before it writes one, so the env
  layer sets it and its markdown links are written as links, which `termpane`
  draws. The env layer reaches every exec in a claude-code discobox, and what
  `claude` runs from them: anything else following the `supports-hyperlinks`
  convention reads the variable too, ahead of asking whether it writes to a
  terminal, and may put OSC 8 into a pipe. That cost is kept to the one
  harness whose agent needs the hint, rather than made every exec's default.
- **Memory** (`localState.memory: managed-setting`): `autoMemoryDirectory` is
  `.../users/<uid>/harnesses/claude-code/memories` under the source-data mount
  (see [source-scoped memory](../DESIGN.md#source-scoped-memory)). A path
  naming the uid cannot be baked into the bundle's
  `/etc/claude-code/managed-settings.json`, so the shared launcher records it
  as the managed drop-in
  `/etc/claude-code/managed-settings.d/discobox-memory.json` before starting
  `claude`. That makes it the sandbox's environment rather than a launch flag:
  the harness terminal launches at sandbox start, and a `claude` typed into any
  shell afterwards finds the same memory. The policy layer also keeps it out
  of `.claude/settings.json`, which a saved harness change replaces with the
  user's own settings, and outranks anything that file says.
- **Temp tree.** Claude Code's temp tree — session scratchpads among it — is
  environmental too: `environment.static` sets
  `CLAUDE_CODE_TMPDIR=/var/lib/claude-code` and `environment.volumes` declares
  that path a `data` volume owned by the sandbox user, so scratchpads survive
  an upgrade and travel with an export. Claude Code adds `claude-<uid>`
  beneath it and refuses a directory another uid owns.

## Resume

**A resume continues only a conversation there is.** `claude --continue` with
none for its directory exits 1, leaving the login shell, and a primary
relaunched before anyone sent a message has none. So its launcher
(`/usr/local/libexec/discobox/claude-code-run`) passes
`--resume-check claude-code-capture` to the shared launcher, which continues
only when `claude-code-capture session` (the adapter's `sessions.has`) finds a
conversation file where Claude Code looks for this directory's
(`adapter.ts` says how it names them), and otherwise starts a fresh session
with the prompt, which no conversation means was never sent. A check that
cannot answer (the runtime fails to load) is said, and the launch starts fresh
the same way. It never retries on exit 1, which would restart after real
failures. Nor does it retry a failed model request at its start: Claude Code
stays on its screen and retries the request itself.

## Credentials and settings

`/login` inside a box writes one of two credentials, both read by the export:

- `~/.claude/.credentials.json` — a subscription login's rotating OAuth blob
  (access token + **refresh token** + expiry), saved as an `oauth` secret
  (`CLAUDE_CODE_OAUTH_TOKEN`) with the fixed Anthropic `tokenUrl`/`clientId`
  from the provider definition, so the control plane refreshes the access
  token as it expires (see `server/internal/resources/harnessconfigs/DESIGN.md` → OAuth
  secrets). Only `/login` yields a refresh token; `claude setup-token` does
  not. The blob's `scopes` and `subscriptionType` travel with it. They are not
  credentials — they say what the login may do — and Claude Code gates Remote
  Control on finding `user:profile` recorded beside the token, so they are
  kept rather than assumed.
- `primaryApiKey` in `~/.claude.json` — an Anthropic Console account's
  long-lived managed key, saved as a plain `token` secret
  (`ANTHROPIC_API_KEY`). A later sandbox gets its sentinel back **in the same
  field**, through a credential document whose `primaryApiKey` is an explicit
  secret reference. Startup also initializes this field from the current
  sentinel context when absent or carrying a known old alias; it preserves a
  newer local login.

Neither credential is exported as an environment variable. Both are declared
`delivery: file` (`harness.SecretDeliveryFile`), so the sentinel is minted and
rendered into the file the CLI reads, and the variable is withheld — a CLI
that finds both prefers the variable, and the variable carries none of the
metadata the file does. The delivered credentials file's expiry is far out,
so Claude Code never tries to rotate a sentinel.

- Both credentials declare `rejectionScope` (see
  [Credentials](../DESIGN.md#credentials)): `api.anthropic.com`,
  `/v1/messages`. Anthropic's runner poll refuses a subscription login that
  works and its event logging accepts anything, so neither is evidence
  ([ADR 26-10-13-595](../../docs/adr/26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md)).
  The rule declares `statuses: [403]`: Anthropic refuses a revoked OAuth token
  on `/v1/messages` with `403 permission_error`, which Claude Code reads as a
  dead login, and an API key refused there is as stranded
  ([ADR 26-12-01-379](../../docs/adr/26-12-01-379-a-harness-declares-the-statuses-that-refuse-its-login-and-the-proxy-reports-them.md)).

## Launcher and save-back

- The launcher's preparation (`localState.trust: local-state`, the adapter's
  `localState.prepare`, under the capture lock) merges onboarding, the
  auto-mode nudge marker, and trust for the actual current directory into
  `.claude.json`, preserving other projects, preferences and newer local
  credentials. Malformed state is left intact and startup fails. The capture
  lock serializes the merge with credential handoff; trust is never exported
  into shared settings.
- A `CLAUDE_CODE_OAUTH_TOKEN` bound with no credential document (a
  `claude setup-token` token, or any token bound by hand) logs in from the
  same sentinel context
  ([ADR 26-12-03-730](../../docs/adr/26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)).
  The adapter writes `.claude/.credentials.json` as a document would, with the
  current sentinel as `accessToken` and the binding's recorded `scopes` and
  `subscriptionType` from the context's `metadata`. With none recorded it
  writes `scopes: ["user:inference"]`, a setup token's fixed scope: Claude
  Code takes a file-read token for inference only with scopes beside it. It
  writes when the file is absent, holds a known old alias, or is still the
  file the adapter last wrote (its digest in
  `.config/discobox/claude-code-credentials.sha256`), so metadata that
  arrives after the first launch reaches the next one. A delivered document
  or a newer local login is kept. Capture sees the file as `keep`, never as a
  new login. It is not a delivered document, so the agent's restore loop
  does not repair it after a 401.
- **A resume continues only a conversation there is.** `claude --continue`
  with none for its directory exits 1, leaving the login shell, and a primary
  relaunched before anyone sent a message has none. So the launcher continues
  only when a conversation file exists where Claude Code looks for this
  directory's (`launch.sh` says how it names them), and otherwise starts a
  fresh session with the prompt, which no conversation means was never sent.
  It never retries on exit 1, which would restart after real failures. Nor
  does it retry a failed model request at its start: Claude Code stays on its
  screen and retries the request itself.
- **A launch prompt is one positional after `--`**, so a dash-led prompt is
  not an option (#1802); one over an argument's limit goes there as
  `discobox-harness-prompt`'s pointer to its file (ADR 26-12-01-209 §3).
  Claude Code's `@path` mentions would attach the file instead, but whether
  one that size reaches the first message whole is unchecked, so they are not
  used.
- `.claude/settings.json` is exported as the user left it, and remains
  literal. The bundle defaults to bypass-permission mode and disables
  claude.ai connectors with `disableClaudeAiConnectors: true`. A saved or
  explicitly configured settings file takes precedence over the bundle default.
  The OAuth route to `mcp-proxy.anthropic.com` remains available when connectors
  are enabled. `~/.claude.json` carries the credential and per-workspace trust
  map and stays local to the box.
- Both credentials declare `rejectionScope` (see
  [Credentials](../DESIGN.md#credentials)): `api.anthropic.com`,
  `/v1/messages`. Anthropic's runner poll refuses a subscription login that
  works and its event logging accepts anything, so neither is evidence
  ([ADR 26-10-13-595](../../docs/adr/26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md)).
- Cleared OAuth tokens in an export represent sign-out (the adapter's
  `credentials.signedOut`) and leave delivery restorable; a remaining refresh token stays
  protected.

## Hooks

The managed layer is `/etc/claude-code/managed-settings.json` on Linux/WSL.
The bundle installs this file beside the Claude Code binary, making the hook
definition a bundle-owned compatibility unit: the generator writes it from
the declared `hooks.events`, every documented event.

Claude Code's hook vocabulary is the canonical one, so `claude-code` is absent
from `CanonicalHookEvent`'s table and passes through (see
[Canonical hook event names](../DESIGN.md#canonical-hook-event-names)).
