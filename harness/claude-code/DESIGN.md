# Claude Code

[Managed settings](managed-settings.json) install lifecycle hooks alongside
the CLI. The rex SessionStart hook reports a resume command. A restored
shell can therefore launch Claude directly. Both the [launcher](launch.sh)
and [restart declaration](harness-restart.json) use [prepare.sh](prepare.sh)
for work that must survive that path, including setting the UID-specific
memory directory through a managed drop-in.

The launcher checks for the working directory's conversation files under
the Claude projects tree. Preserve the vendor's path encoding, including
long and non-ASCII paths. Continuing without a conversation can exit to
the shell. A fresh launch sends the pending prompt after `--`.

The [sign-in writer](claude-code-signin.cjs) coordinates OAuth in
`.claude/.credentials.json` with the API key in `.claude.json`. A leftover
key can take precedence over OAuth. Preserve inference scopes beside a
file-delivered token. The [initializer tests](initialize_test.go) cover
the separate path for a bound token. Avoid overwriting an unrelated
credential file from the user's home.

Keep telemetry settings separate from controls that suppress session
titles. The sandbox uses the title to name the box.
