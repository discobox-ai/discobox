# GitHub Copilot

The [manifest](image.json) delivers the GitHub provider through
`COPILOT_GITHUB_TOKEN`. The launcher needs no credential-store writer.
Keep this login scoped to Copilot traffic. Other GitHub operations use
their own bindings.

[Policy hooks](hooks.json) are installed under GitHub Copilot's policy
directory so they can coexist with user hooks. Folder trust comes from
the image environment, while tool approval comes from the launch
argument. Test both independently when changing packaging.

The [launcher](launch.sh) looks for `session-state/*/events.jsonl` in
the Copilot home, across working directories. Opening a session directory
alone can precede the first message. Continuing without a conversation
can open an empty session and lose the prompt. A fresh launch passes
the message as a single `--interactive=` argument so even a dash-led
prompt stays text.
