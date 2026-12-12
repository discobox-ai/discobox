# Antigravity harness

The `antigravity` harness provides Google's `agy` CLI in Linux boxes. Its
bundle pins the amd64 and arm64 archives by digest. Core's native agent store
handles later discovery, caching and explicit upgrades. The bundle disables
the vendor updater with `AGY_CLI_DISABLE_AUTO_UPDATE=true`.

The launcher adds the current directory to Antigravity's local workspace trust
list under the harness capture lock. It turns on tool auto-approval and reads
the prompt from `DISCOBOX_PROMPT_FILE` through `discobox-harness-prompt
--message`, passing it as one `--prompt-interactive=` argument. On `--resume`,
it passes `--continue` only when `cache/last_conversations.json` names a
conversation for the current directory whose `conversations/<id>.db` exists;
otherwise it starts fresh with the prompt. Google shows its own terms and
telemetry choices during signed-out onboarding. Save-back captures completed
onboarding flags from `cache/onboarding.json` (never pre-seeded in the bundle
and omitted while incomplete) so subsequent boxes using a saved harness
configuration do not re-prompt for theme and first-run setup. The launcher adds
a Discobox instruction to the personal `~/.gemini/AGENTS.md`. Antigravity
discovers skills in the standard `.agents/skills` directory and reads
instructions from the workspace.

Consumer OAuth uses Antigravity's file-based storage. Save-back exchanges a
local login for a sentinel through the normal harness change flow. The control
plane stores the refresh token and renews the login with the vendor client
metadata from the registered bundle. Only the access-token sentinel enters
subsequent boxes. The save-back document excludes local trust and
credential-bearing provider settings.

The manifest records Google's OAuth client ID and client secret for the
distributed `agy` CLI. The CLI exposes the ID in its browser authorization
URL and ships the client secret in the public native binary. Both values are
non-confidential metadata for this installed client. Users' OAuth tokens
remain confidential.

A Gemini API key can be created as a Discobox secret and bound to this harness
as `GEMINI_API_KEY`. The launcher selects the Gemini provider for that session.
The binding persists through the normal secret configuration. The CLI itself
reads its API key from the environment.

Antigravity negotiates OSC 7501 and reports a blocked state at the sign-in
prompt. Other transitions still need verification. The CLI exposes only
user and workspace hook locations. Discobox publishes no hook events from
those layers because they have no established way to protect the platform’s
entries from workspace overrides.
