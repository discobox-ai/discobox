# Antigravity harness

The `antigravity` harness provides Google's `agy` CLI in Linux boxes. Its
bundle pins the amd64 and arm64 archives by digest. Core's native agent store
handles later discovery, caching and explicit upgrades. The bundle disables
the vendor updater with `AGY_CLI_DISABLE_AUTO_UPDATE=true`.

The launcher adds the current directory to Antigravity's local workspace trust
list under the harness capture lock. It turns on tool auto-approval and reads
the prompt from `DISCOBOX_PROMPT_FILE` through `discobox-harness-prompt
--message`, passing it as one `--prompt-interactive=` argument.

A resume continues only a conversation there is. `agy --continue` with none
opens an empty session, exits 0 and drops the prompt. A conversation is
recorded only once a message is sent: its ID under the canonical workspace
path in `cache/last_conversations.json`, and its store at
`conversations/<id>.db`. So on `--resume` the launcher passes `--continue`
only when both exist for the current directory, and otherwise starts fresh
with the prompt (agy 1.5.21).

On first run, `agy` asks for a colour scheme and then shows Google's Terms of
Service with an interaction-data choice, checked by default. Discobox answers
neither. Finishing that screen sets `onboardingComplete` and
`consumerOnboardingComplete` in `cache/onboarding.json`; the data choice is
not kept in any local file. Save-back captures only those completion flags,
and only once they are true, and the bundle never seeds them. A saved
configuration therefore skips the screen only for the person who has already
accepted it under that saved login.

The launcher adds a Discobox instruction to the personal
`~/.gemini/AGENTS.md`. Antigravity discovers skills in the standard
`.agents/skills` directory and reads instructions from the workspace.

Consumer OAuth uses Antigravity's file-based storage at
`~/.gemini/antigravity-cli/antigravity-oauth-token`. The bundle sets
`AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true`, so the choice does not depend on
`agy` detecting a container (a VM-backed box is not one) or an SSH peer, and
no keyring is started. Save-back exchanges a local login for a sentinel
through the normal harness change flow. The control plane stores the refresh
token and renews the login with the vendor client metadata from the
registered bundle. Only the access-token sentinel enters subsequent boxes.
Only the control plane spends the client secret, and the pool protocol does
not carry it. It is still public: it is in the bundle's `image.json`, which
every box with this harness has. The save-back document excludes local trust and
credential-bearing provider settings.

The manifest records Google's OAuth client ID and client secret for the
distributed `agy` CLI. The CLI exposes the ID in its browser authorization
URL and ships the client secret in the public native binary. Both values are
non-confidential metadata for this installed client. Users' OAuth tokens
remain confidential.

A Gemini API key can be created as a Discobox secret and bound to this harness
as `GEMINI_API_KEY`. The CLI reads the key from the environment and uses it
only with `modelProvider: "gemini"`. The launcher passes that provider as a
session-only `--settings` override whenever the key is bound, rather than
saving it in `settings.json`. A saved provider would outlive the binding: once
the key is unbound, the next box would start in key-only mode with no key and
no way back to Google sign-in. The binding persists through the normal secret
configuration.

Antigravity negotiates OSC 7501 and reports a blocked state at the sign-in
prompt. Other transitions still need verification. The CLI exposes only
user and workspace hook locations. Discobox publishes no hook events from
those layers because they have no established way to protect the platform’s
entries from workspace overrides.
