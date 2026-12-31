# Codex CLI

[System configuration](system-config.toml) and [hooks](hooks.json) are
installed with Codex. The [launcher](launch.sh) records the actual working
directory through [trust.cjs](trust.cjs) so direct starts and source-less
boxes see the same folder trust. Serialize updates from different folders.

Keep `CODEX_HOME` local to the sandbox. The launcher bind-mounts only the
source and UID-specific memories directory. Codex needs a real memory
root. If the mount cannot be prepared, launch with local memory instead
of sharing the entire home, which also holds credentials and sessions.

For resume, inspect the rollout's first record under the sessions tree.
Match the working directory and interactive source, including the older
missing-source case. A batch or subagent rollout can exist even though
`resume --last` would open an empty session. Start fresh with the prompt
when no eligible session exists.

The [sign-in writer](codex-signin.cjs) keeps API key and ChatGPT modes
mutually exclusive in `.codex/auth.json`. Preserve account and plan
metadata when replacing a login. The shared engine removes an empty
file on sign-out because an empty object can still trigger login handling.
