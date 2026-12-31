# pi

The [hook extension](hook-extension.js) loads through the user's extension
directory. Select event fields explicitly because even scalar fields can
contain the system prompt. The canonical Stop corresponds to
`agent_settled`. A retry, compaction or queued message can continue after
`agent_end`.

The [launcher](launch.sh) checks the configured session directory and
the default directory derived from the working path. A shared custom
directory needs a matching session header. Continuing without a session
can open an empty one and lose the pending prompt. On fresh launch,
keep the message a single argument. A leading `@` needs protection from
file expansion even after `--`.

The [sign-in writer](pi-signin.cjs) replaces a provider's entry in
`.pi/agent/auth.json`. GitHub Copilot is special. The GitHub sentinel
occupies the refresh field, and pi exchanges it for a Copilot access
token through the proxy. The access token and expiry are derived. Treating
them as drift would undo every successful exchange.
