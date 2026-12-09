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
#
# Given a session id, it asks for that session's conversation, <id>.jsonl,
# rather than any.
has_conversation() {
	node -e '
const fs = require("fs");
const path = require("path");
const projects = process.argv[1];
const session = process.argv[2] || "";
if (session !== "" && !/^[A-Za-z0-9-]+$/.test(session)) {
	process.exit(1);
}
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
		const want = session === "" ? (file) => file.endsWith(".jsonl") : (file) => file === session + ".jsonl";
		return fs.readdirSync(path.join(projects, dir)).some(want);
	} catch {
		return false;
	}
});
process.exit(found ? 0 : 1);
' "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects" "${1-}"
}

# `--resume-session <id> [--startup]` is the argv this harness reports over
# OSC 7577 as what resumes it (ADR 26-12-04-219; claude-code-restart, the
# SessionStart hook, reports it as each session starts), which the terminal
# runs in place of `--resume` when it is started again. It resumes that
# session when it has a conversation. One with none yet (claude stopped
# before a message was saved) makes `claude --resume` fail, so it then starts
# fresh. `--startup` marks the session claude started on the box's prompt,
# which was never sent while there is no conversation: that fresh start takes
# the prompt from DISCOBOX_PROMPT_FILE, as a first launch does. A session
# begun by `/clear` or resumed starts fresh with no prompt. It never continues
# the directory's newest conversation instead, which may be another
# terminal's.
resume=
startup=
launch=${1-}
session=${2-}
if [ "$launch" = "--resume-session" ] && [ "${3-}" = "--startup" ]; then
	startup=1
fi
set --
if [ "$launch" = "--resume-session" ]; then
	if [ -n "$session" ] && has_conversation "$session"; then
		resume=1
		set -- --resume "$session"
	fi
elif [ "$launch" = "--resume" ]; then
	if has_conversation; then
		resume=1
		set -- --continue
	fi
fi
# DISCOBOX_CLAUDE_CODE_STARTUP tells the SessionStart hook that the session
# claude starts now is on the box's prompt, so it reports `--startup`.
unset DISCOBOX_CLAUDE_CODE_STARTUP
if [ -z "$resume" ] && { [ "$launch" != "--resume-session" ] || [ -n "$startup" ]; } &&
	[ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
	prompt=$(discobox-harness-prompt --message)
	if [ -n "$prompt" ]; then
		set -- -- "$prompt"
		DISCOBOX_CLAUDE_CODE_STARTUP=1
		export DISCOBOX_CLAUDE_CODE_STARTUP
	fi
fi

# Claude Code's memory lives in the primary source's durable data, keyed by the
# uid the way the pool cache is (ADR 0094): every sandbox on a source mounts the
# same tree whatever uid it runs as, so sandboxes that agree on a uid share
# memories, and one that does not can neither write the other's files nor take
# them over. The mount's root is chowned to whoever created a sandbox last, so
# the partition is made through sudo rather than depending on who owns its
# parent.
#
# The path names the uid, so the image's static managed settings cannot carry
# it. The launcher writes it as a managed-settings drop-in instead: policy, like
# the rest of the image's Claude Code settings, so a `claude` typed into any
# shell afterwards finds the same memory, `.claude/settings.json` (which a
# saved harness change replaces) never holds it, and nothing that file says outranks
# it.
SOURCE_DATA=/.discobox/data-per-source/primary
MANAGED_DROP_INS=/etc/claude-code/managed-settings.d
USER_DATA="$SOURCE_DATA/users/$(id -u)"
MEMORIES="$USER_DATA/harnesses/claude-code/memories"
# Where memories lived before they were keyed by uid. They are carried over
# only to the uid that owns them, never claimed by another.
LEGACY_MEMORIES="$SOURCE_DATA/harnesses/claude-code/memories"

if [ -d "$SOURCE_DATA" ]; then
	if sudo -n install -d -m 0755 "$SOURCE_DATA/users" &&
		sudo -n install -d -o "$(id -u)" -g "$(id -g)" -m 0700 "$USER_DATA"; then
		if [ ! -e "$MEMORIES" ] && [ -d "$LEGACY_MEMORIES" ] &&
			[ "$(stat -c %u "$LEGACY_MEMORIES")" = "$(id -u)" ]; then
			mkdir -p "$(dirname "$MEMORIES")"
			cp -a "$LEGACY_MEMORIES" "$MEMORIES" ||
				printf '%s\n' "discobox: could not carry over Claude Code memories from $LEGACY_MEMORIES" >&2
		fi
		mkdir -p "$MEMORIES"
		if ! sudo -n install -d -m 0755 "$MANAGED_DROP_INS" ||
			! printf '{"autoMemoryDirectory":"%s"}\n' "$MEMORIES" |
			sudo -n tee "$MANAGED_DROP_INS/discobox-memory.json" >/dev/null; then
			printf '%s\n' "discobox: could not record source-scoped Claude Code memories; using local storage" >&2
		fi
	else
		printf '%s\n' "discobox: could not prepare source-scoped Claude Code memories; using local storage" >&2
	fi
fi

/usr/local/libexec/discobox/claude-code-capture init
# The claude this execs keeps this pid. The SessionStart hook reports only for
# the claude the launcher started, never one started inside it (a `claude -p`
# its tools run), which inherits the variable, not the pid.
DISCOBOX_CLAUDE_CODE_PID=$$
export DISCOBOX_CLAUDE_CODE_PID
# The terminal's OSC 7577 token goes to the hook in a file only this user can
# read, not in claude's environment, where every command claude runs, and so
# everything those print into the conversation, would carry it. The protocol
# asks a program to keep the token from the programs it starts. One file per
# terminal, in a directory of the user's alone, replaced at each launch, so
# launches leave nothing behind; with no token there is no file to name, and
# one a terminal above this one named is not passed on.
unset DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE
if [ -n "${OSC7577_TOKEN-}" ]; then
	tokens="${XDG_STATE_HOME:-$HOME/.local/state}/discobox/claude-code-resume"
	token_file="$tokens/${DISCOBOX_TERMINAL_ID:-terminal}"
	if mkdir -p "$tokens" && chmod 0700 "$tokens" &&
		(umask 077 && printf '%s' "$OSC7577_TOKEN" >"$token_file.$$" && mv -f "$token_file.$$" "$token_file"); then
		DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE=$token_file
		export DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE
	fi
fi
unset OSC7577_TOKEN
exec claude "$@"
