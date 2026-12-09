# Claude Code Harness Design

The `claude-code` bundle: Claude Code on the shared harness contract. What every
harness shares (the bundle contract, managed layers, canonical hook names,
source-scoped memory, save-back) is in [`harness/DESIGN.md`](../DESIGN.md);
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

Claude Code's hook vocabulary is the canonical one, so `claude-code` is absent
from `CanonicalHookEvent`'s table and passes through (see
[Canonical hook event names](../DESIGN.md#canonical-hook-event-names)).

## Restart command

The terminal resumes the session it was running, not the directory's newest
([ADR 26-12-04-219](../../docs/adr/26-12-04-219-a-program-registers-its-restart-command-over-osc-7577.md)).
Claude Code does not speak OSC 7577, the Program Resume Protocol, itself, so
the harness reports for it from a hook, as other terminals that implement
the protocol do for Claude Code. A second `SessionStart` hook, `restart.sh`
installed as `/usr/local/libexec/discobox/claude-code-restart`, reports
`discobox-harness-run --resume-session <id>` in claude's directory under
claude's pid, signed with the terminal's `OSC7577_TOKEN` as the spec says,
each time a session starts, is resumed, or is begun anew by `/clear`. The
launcher keeps the token out of claude's environment, where every command
claude runs and everything it prints would carry it, and hands it to the
hook in a 0600 file (`DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE`). The hook
writes to the launcher's claude's standard output (`/proc/<pid>/fd/1`), not
`/dev/tty`: Claude Code starts hooks in a session of their own, with no
controlling terminal, and the sandbox gives a terminal to the user it runs
as, so the hook can open it. The terminal checks that the reported pid is on
it, and removes the record when that claude exits while the terminal goes
on.

It reports only for the claude the launcher started: the launcher exports
`DISCOBOX_CLAUDE_CODE_PID` as the pid `claude` keeps when it is exec'd, and
the hook reports only when that is its parent or its parent's parent
(Claude Code runs a hook through `/bin/sh -c`, and Ubuntu's dash stays the
hook's parent). A `claude -p` that claude's tools run inherits the variable,
but its hooks are one shell further down.

The session claude started on the box's prompt is reported with `--startup`:
the launcher tells the hook (`DISCOBOX_CLAUDE_CODE_STARTUP`), and only a
`startup` session carries it, not one begun by `/clear` or resumed. The
launcher's `--resume-session <id> [--startup]` resumes that session when its
conversation file exists, and otherwise starts fresh: with the box's prompt
from `DISCOBOX_PROMPT_FILE` for a `--startup` session, whose prompt was never
sent, and with none for another. A session nobody sent a message has no
file, and `claude --resume` fails on it. It never continues the directory's
newest conversation, which may be another terminal's. The prompt is never in
the report, so any prompt is carried and none is shown as the restart
command. The token file is one per terminal, under
`$XDG_STATE_HOME/discobox/claude-code-resume` (mode 0700), replaced at each
launch.
Reporting at session start, rather than on the first prompt, is what keeps
the terminal's record current through `/clear` and a resume. The reported argv is the
launcher, so a resume still prepares memory and capture state.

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
out of `.claude/settings.json`, which a saved harness change replaces with
the user's own settings, and outranks anything that file says.

Claude Code's temp tree — session scratchpads among it — is environmental
too: the image's env sets `CLAUDE_CODE_TMPDIR=/var/lib/claude-code` and
declares that path a `data` volume owned by the sandbox user, so scratchpads
survive an upgrade and travel with an export. Claude Code adds `claude-<uid>`
beneath it and refuses a directory another uid owns.

## Credentials

`/login` inside a box writes one of two credentials, both read by the export:

- `~/.claude/.credentials.json` — a subscription login's rotating OAuth blob
  (access token + **refresh token** + expiry), saved as an `oauth` secret
  (`CLAUDE_CODE_OAUTH_TOKEN`) with the fixed Anthropic `tokenUrl`/`clientId`
  from the provider definition, so the control plane refreshes the access
  token as it expires (see `resources/harnessconfigs/DESIGN.md` → OAuth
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

- The launcher runs `claude-code-capture init`. It merges onboarding, the
  auto-mode nudge marker, and trust for the actual current directory into
  `.claude.json`, preserving other projects, preferences and newer local
  credentials. Malformed state is left intact and startup fails. The
  initializer takes the capture lock while merging, serializing with
  credential handoff; trust is never exported into shared settings.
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
- Cleared OAuth tokens in an export represent sign-out and leave delivery
  restorable; a remaining refresh token stays protected.
