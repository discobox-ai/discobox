# OpenCode

Run OpenCode's server in the terminal's process with `--standalone`.
A shared service can retain the first terminal's environment and send
another terminal's events to the wrong hook socket. The managed
[hook plugin](hook-plugin) selects lifecycle and tool events. Keep
per-token deltas out of the trail.

## Prompt and resume

The project directory occupies the positional argument. Sending the
prompt before providers have loaded can select the wrong model. On a
fresh [launch](launch.sh) with a message, the [launch plugin](launch-plugin)
reads a launch-specific file and submits it after provider discovery.
Preserve other plugins when composing inline configuration.

Use the CLI's project session list to decide whether to continue.
An empty list calls for a fresh prompt. If the query fails or times
out, try to resume so a transient failure cannot replay the prompt.

## Credentials

OpenCode owns its database. [Credential synchronization](credentials.sh)
uses its export and import commands, combining the resolved document
with [client sign-ins](opencode-signin.cjs). Launch can skip an expensive
sync when the delivered state has not changed. Periodic restore checks
actual store contents. Preserve unrelated providers and treat exports
as sensitive even if delivered credentials are sentinels.
