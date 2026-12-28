# Claude Code Harness Design

The `claude-code` bundle: Claude Code on the shared harness contract. What every
harness shares (the bundle contract, managed layers, canonical hook names,
source-scoped memory, credential documents) is in [`harness/DESIGN.md`](../DESIGN.md);
this is what is particular to Claude Code.

## Image

- **`egressHosts`** names the four hosts Claude Code's network documentation
  lists for the API, sign-in, token refresh, and claude.ai connectors.
  Plugins, the changelog, artifacts, and Chrome are optional and left to a
  level a person sets.
- **Claude Code sends no telemetry.** Its env layer sets `DISABLE_TELEMETRY`,
  `DISABLE_ERROR_REPORTING` and `DISABLE_FEEDBACK_COMMAND` for every discobox
  on it, restricted or not: telemetry, error reports, and `/feedback` (`/bug`)
  are off, from an unrestricted discobox too. Its other background calls are
  not held back (pull request status through `gh`, quota probes, plugin and
  MCP directory lookups); a restricted discobox's proxy refuses those its
  egress does not allow. Not `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, which
  holds those back as well: it also stops Claude Code titling the session, and
  that title is what names a box while its agent is idle (ADR 26-10-31-618).
- **The updater is off**: `DISABLE_AUTOUPDATER` in the env layer, since the
  agent version store is the version source.
- **`FORCE_HYPERLINK=1`.** An exec the console opens is given
  `TERM=xterm-256color` and nothing that says its terminal takes OSC 8
  hyperlinks, which Claude Code asks for before it writes one, so the env
  layer sets it and its markdown links are written as links, which `termpane`
  draws. The env layer reaches every exec in a claude-code discobox, and what
  `claude` runs from them: anything else following the `supports-hyperlinks`
  convention reads the variable too, ahead of asking whether it writes to a
  terminal, and may put OSC 8 into a pipe. That cost is kept to the one image
  whose agent needs the hint, rather than made every exec's default.

## Hooks

The managed layer is `/etc/claude-code/managed-settings.json` on Linux/WSL.
The image bakes this file beside the Claude Code binary, making the hook
definition an image-owned compatibility unit; the Go driver does not
construct or merge Claude Code's hook format.

A second `SessionStart` group runs rex's hook with its output discarded.
In a terminal on rex it has Claude Code report how to resume its session, and
elsewhere it does nothing. It discards the output because rex's hook also
tells the agent about rex, and the image does not run `rex skill setup`.

Claude Code's hook vocabulary is the canonical one, so `claude-code` is absent
from `CanonicalHookEvent`'s table and passes through (see
[Canonical hook event names](../DESIGN.md#canonical-hook-event-names)).

## Memory and temp tree

`autoMemoryDirectory` is `.../users/<uid>/harnesses/claude-code/memories`
under the source-data mount (see
[Source-scoped memory](../DESIGN.md#source-scoped-memory)). A path naming the
uid cannot be baked into the image's `/etc/claude-code/managed-settings.json`,
so the launcher records it as the managed drop-in
`/etc/claude-code/managed-settings.d/discobox-memory.json` before starting
`claude`. That makes it the sandbox's environment rather than a launch flag:
the harness terminal launches at sandbox start, and a `claude` typed into
any shell afterwards finds the same memory. The policy layer also keeps it
out of `.claude/settings.json`, which is the user's own file. The policy
layer also outranks anything `.claude/settings.json` says.

Claude Code's temp tree — session scratchpads among it — is environmental
too: the image's env sets `CLAUDE_CODE_TMPDIR=/var/lib/claude-code` and
declares that path a `data` volume owned by the sandbox user, so scratchpads
survive an upgrade and travel with an export. Claude Code adds `claude-<uid>`
beneath it and refuses a directory another uid owns.

## Credentials

The harness declares two credential documents in `harness.credentialFiles`
and `harness.credentialSettings`:

- `~/.claude/.credentials.json` holds a subscription login's OAuth blob. Its
  secret leaf is `claudeAiOauth.accessToken`, bound to
  `CLAUDE_CODE_OAUTH_TOKEN`. That variable is an `oauth` secret with the fixed
  Anthropic `tokenUrl` and `clientId` from the provider definition, so the
  control plane refreshes the access token as it expires (see
  `resources/harnessconfigs/DESIGN.md`, OAuth secrets). The blob's refresh
  token is a placeholder. The blob's `scopes` and `subscriptionType` are not
  credentials. They say what the login may do. Claude Code enables Remote
  Control only when it finds `user:profile` recorded beside the token, so
  Discobox keeps the recorded scopes rather than assuming them.
- `primaryApiKey` in `~/.claude.json` holds an Anthropic Console account's
  long-lived managed key, a plain `token` secret (`ANTHROPIC_API_KEY`).
  Startup also sets `primaryApiKey` from the current sentinel context when
  the field is absent or carries a known old alias. Startup keeps a newer
  local login, until the agent's restore puts a delivered one back over it.

A `/login` inside a box writes a real credential into one of these files.
Nothing reads it out. Within 30 seconds the agent puts a delivered login back
over it, and removes the credential Claude Code would use instead: the
`competing` fields `claudeAiOauth` and `primaryApiKey`. With no login
delivered, the box's login stays. A token bound with `secret bind` has no
credential document, so a newer local login is kept over it.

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

`harness.providers` declares both providers. `anthropic` carries the
`signIn` a client outside a box runs (ADR 26-12-15-359 §1): `pkce-paste` at
claude.ai with Claude Code's client and scopes, `json` encoding. It declares
no `subscriptionType` claim: the plan `.credentials.json` records (`max`,
`pro`) is Claude Code's own mapping of what its OAuth profile reports, not a
value at a path a claim can name. A credential bound with no recorded plan
is written with its scopes alone (see the launcher, below).

### A sign-in from a client

`claude-code-signin.cjs` writes a sign-in (see
[A sign-in in the launcher](../DESIGN.md#a-sign-in-in-the-launcher)). An OAuth
sign-in sets `claudeAiOauth` in `~/.claude/.credentials.json`: the sentinel as
the access token, a placeholder refresh token, an expiry in 2100, the scopes
it was granted (`user:inference` when none were recorded) and its plan as
`subscriptionType`. The proxy renews the real token, so the CLI never
refreshes. It removes `primaryApiKey` from `~/.claude.json`, which Claude Code
would prefer. A key sign-in sets `primaryApiKey` and removes `claudeAiOauth`.
The launcher's `init` writes no `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`
entry for a variable a sign-in holds or displaces.

## Launcher

- The launcher runs `claude-code-prepare`, which writes the memory setting,
  runs the sign-in restore (`signin.cjs ... restore`), and then runs
  `claude-code-capture init`. `harness-restart.json` declares that Claude Code
  reports and names the same script as its preparation, so a session rex
  resumes without the launcher gets all three
  ([restart declarations](../DESIGN.md#image-contract)).
- `claude-code-capture init` merges onboarding, the
  auto-mode nudge marker, and trust for the actual current directory into
  `.claude.json`, preserving other projects, preferences and newer local
  credentials. Malformed state is left intact and startup fails. The
  initializer takes the credential lock (`harness-capture.lock`) while it
  merges, so its writes never interleave with the agent's install or
  restore.
- A `CLAUDE_CODE_OAUTH_TOKEN` bound with no credential document (a
  `claude setup-token` token, or any token bound by hand) logs in from the
  same sentinel context
  ([ADR 26-12-03-730](../../docs/adr/26-12-03-730-a-bound-credential-carries-its-scopes-and-plan-into-the-sandbox-beside-its-sentinel.md)).
  `init` writes `.claude/.credentials.json` as a document would, with the
  current sentinel as `accessToken` and the binding's recorded `scopes` and
  `subscriptionType` from the context's `metadata`. With none recorded it
  writes `scopes: ["user:inference"]`, a setup token's fixed scope: Claude
  Code takes a file-read token for inference only with scopes beside it. It
  writes when the file is absent, holds a known old alias, or is still the
  file `init` last wrote (its digest in
  `.config/discobox/claude-code-credentials.sha256`), so metadata that
  arrives after the first launch reaches the next one. `init` keeps a
  delivered document or a newer local login, apart from the agent's restore.
  The file `init` writes is not a
  delivered document, so the agent's restore loop does not repair it after a
  401.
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
- `.claude/settings.json` is literal. The bundle defaults to
  bypass-permission mode and disables claude.ai connectors with
  `disableClaudeAiConnectors: true`. A configured settings file takes
  precedence over the bundle default.
  The OAuth route to `mcp-proxy.anthropic.com` remains available when connectors
  are enabled. `~/.claude.json` carries the credential and per-workspace trust
  map and stays local to the box.
