#!/bin/sh
set -eu

# The harness-run convention (ADR 0086 §3, as ADR 26-12-01-209 amends it): the
# runtime types `discobox-harness-run [--resume]` into the terminal's login
# shell, and the box's prompt is a file the agent writes and names in
# DISCOBOX_PROMPT_FILE. discobox-harness-prompt --message reads it: the prompt
# when it fits in one argument, and over that a pointer that asks the agent to
# read the file (§3). Nothing else is typed after the command, so any other
# argument is ignored.
#
# The prompt is there for a resume too (ADR 0086 §4). This session already
# contains it, so `--continue` replaces it rather than sending it a second time.
#
# A primary relaunched before anyone sent its harness a message (a re-attach
# after a stop, the tour's hand-off) has no conversation, and `claude
# --continue` then prints "No conversation found to continue" and exits 1,
# leaving the user at the login shell (issue #1421). So a resume continues only
# when Claude Code would find a conversation for this directory, and otherwise
# starts a fresh session with the prompt. The first launch hands Claude Code the
# prompt as its first message, which is what records a conversation, so none
# means the prompt never reached it (the launch failed, or stopped at sign-in):
# the case ADR 0086 §4 carries the prompt for, and it cannot be sent twice.
#
# Claude Code keeps a directory's conversations as projects/<name>/*.jsonl,
# where the name is the cwd with every character outside [A-Za-z0-9] made "-",
# and a name over 200 characters is its first 200, "-" and a hash, found by
# that prefix (Claude Code 2.1.331). A conversation file is written with its
# first message. The name is computed in JavaScript, as Claude Code does, so a
# non-ASCII path counts characters, not bytes.
has_conversation() {
	node -e '
const fs = require("fs");
const path = require("path");
const projects = process.argv[1];
const name = process.cwd().replace(/[^a-zA-Z0-9]/g, "-");
let dirs = [name];
if (name.length > 200) {
	const prefix = name.slice(0, 200) + "-";
	try {
		dirs = fs.readdirSync(projects).filter((dir) => dir.startsWith(prefix));
	} catch {
		dirs = [];
	}
}
const found = dirs.some((dir) => {
	try {
		return fs.readdirSync(path.join(projects, dir)).some((file) => file.endsWith(".jsonl"));
	} catch {
		return false;
	}
});
process.exit(found ? 0 : 1);
' "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects"
}

resume=
launch=${1-}
set --
if [ "$launch" = "--resume" ]; then
	if has_conversation; then
		resume=1
		set -- --continue
	fi
fi
if [ -z "$resume" ]; then
	# `claude` takes its prompt as a single positional. The prompt is text, so
	# it follows `--`: without it a prompt that starts with a dash ("--verbose
	# does nothing") is parsed as an unknown option and Claude Code exits
	# before it starts (issue #1802).
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
	if [ -n "$prompt" ]; then
		set -- -- "$prompt"
	fi
fi

/usr/local/libexec/discobox/claude-code-prepare
exec claude "$@"
