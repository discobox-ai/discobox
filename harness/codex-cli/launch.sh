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
# The prompt is there for a resume too (ADR 0086 §4). The resumed session
# already contains it, so `resume --last` replaces it rather than re-sending it.
#
# A primary relaunched before its harness got a message (the first launch
# stopped at sign-in) has no session, and `codex resume --last` then opens a
# new, empty one, dropping the prompt (issue #1682). So a resume resumes only
# when Codex would find a session for this directory, and otherwise starts a
# fresh one with the prompt, which no session means never reached Codex.
#
# Codex records a session as a rollout, sessions/<y>/<m>/<d>/rollout-*.jsonl
# under CODEX_HOME, written with its first message. Its first line is the
# session_meta record, whose payload names the cwd it ran in and the session's
# source. `resume --last` resumes only a rollout whose cwd is exactly this
# directory and whose source is interactive: "cli" or "vscode" (the TUI's), or
# none, which an older rollout lacks and Codex reads as "vscode". It passes
# over `codex exec`'s ("exec"), an MCP client's and a subagent's (Codex
# 0.174.0).
CODEX_HOME_DIR="${CODEX_HOME:-$HOME/.codex}"
has_session() {
	node -e '
const fs = require("fs");
const path = require("path");
const cwd = process.cwd();
function firstLine(file) {
	const fd = fs.openSync(file, "r");
	try {
		const chunk = Buffer.alloc(65536);
		const parts = [];
		for (;;) {
			const n = fs.readSync(fd, chunk, 0, chunk.length, null);
			if (n === 0) break;
			const end = chunk.subarray(0, n).indexOf(10);
			parts.push(Buffer.from(chunk.subarray(0, end < 0 ? n : end)));
			if (end >= 0) break;
		}
		return Buffer.concat(parts).toString("utf8");
	} finally {
		fs.closeSync(fd);
	}
}
function found(dir) {
	let entries;
	try {
		entries = fs.readdirSync(dir, { withFileTypes: true });
	} catch {
		return false;
	}
	return entries.some((entry) => {
		const file = path.join(dir, entry.name);
		if (entry.isDirectory()) return found(file);
		if (!entry.isFile() || !/^rollout-.*\.jsonl$/.test(entry.name)) return false;
		try {
			const meta = JSON.parse(firstLine(file));
			const payload = meta.type === "session_meta" ? meta.payload : undefined;
			return (
				payload !== undefined &&
				payload.cwd === cwd &&
				(payload.source === undefined || payload.source === "cli" || payload.source === "vscode")
			);
		} catch {
			return false;
		}
	});
}
process.exit(found(process.argv[1]) ? 0 : 1);
' "$CODEX_HOME_DIR/sessions"
}


launch=${1-}
set --
if [ "$launch" = "--resume" ] && has_session; then
	set -- resume --last
else
	# `codex` takes its prompt as a single positional. The prompt is text, so
	# it follows `--`: without it a prompt that starts with a dash is parsed as
	# an option, and one that is a subcommand's name ("resume") runs that
	# subcommand (issue #1802).
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
	if [ -n "$prompt" ]; then
		set -- -- "$prompt"
	fi
fi

# Trust the actual cwd in the sandbox's system layer, including restarts and
# source-less boxes. A later direct codex start sees the same trust. Serialize
# starts from different folders so neither loses the other's system entry.
sudo -n flock /run/lock/discobox-codex-trust.lock \
	node /usr/local/libexec/discobox/codex-trust.cjs "$PWD"

# Codex copies to the native clipboard first and writes OSC 52 to its terminal
# only when it sees an SSH (or tmux) session. The image's DISPLAY=:0 gives it a
# native clipboard that works — the box's own X server, which nothing outside
# the box reads — so without this a copy succeeds into that and never reaches
# the user's terminal. A sandbox is a remote session in every sense Codex
# means, and Codex tests only that the variable is set; the value is the
# variable's documented shape ("client_ip client_port server_ip server_port")
# with nothing real to put in it. A real SSH session's value is kept.
# A client sign-in (ADR 26-12-15-359 §3) is written into ~/.codex/auth.json
# before every launch, over any login there, and once it is signed out, what
# was written for it is taken out. A failure is reported and the launch goes
# on.
mkdir -p "$HOME/.config/discobox"
flock -x "$HOME/.config/discobox/harness-capture.lock" \
	node /usr/local/libexec/discobox/harness-capture/signin.cjs codex \
	/usr/local/libexec/discobox/codex-image.json /usr/local/libexec/discobox/codex-signin.cjs || :

export SSH_CONNECTION="${SSH_CONNECTION:-127.0.0.1 0 127.0.0.1 0}"

# Codex has no supported setting for moving only its consolidated memory
# workspace, and deliberately rejects a symlinked memory root. Keep CODEX_HOME
# (auth, config, sessions, and SQLite coordination) sandbox-local and bind the
# source-scoped backing directory onto a real memories directory.
#
# Source data is shared by every sandbox on the source, whatever uid each runs
# as, so memories are keyed by the uid the way the pool cache is (ADR 0094):
# sandboxes that agree on a uid share them, and one that does not can neither
# write the other's files nor take them over. The mount's root is chowned to
# whoever created a sandbox last, so the partition is made through sudo rather
# than depending on who owns its parent.
SOURCE_DATA="/.discobox/data-per-source/primary"
USER_DATA="$SOURCE_DATA/users/$(id -u)"
SHARED_MEMORIES="$USER_DATA/harnesses/codex/memories"
# Where memories lived before they were keyed by uid. They are carried over
# only to the uid that owns them, never claimed by another.
LEGACY_MEMORIES="$SOURCE_DATA/harnesses/codex/memories"
LOCAL_MEMORIES="$CODEX_HOME_DIR/memories"

# Any step that cannot be taken leaves memories local, and Codex still starts.
share_memories() {
	[ -d "$SOURCE_DATA" ] || return 0
	if ! sudo -n install -d -m 0755 "$SOURCE_DATA/users" ||
		! sudo -n install -d -o "$(id -u)" -g "$(id -g)" -m 0700 "$USER_DATA"; then
		printf '%s\n' "discobox: could not prepare source-scoped Codex memories; using local storage" >&2
		return 0
	fi
	if [ ! -e "$SHARED_MEMORIES" ] && [ -d "$LEGACY_MEMORIES" ] &&
		[ "$(stat -c %u "$LEGACY_MEMORIES")" = "$(id -u)" ]; then
		mkdir -p "$(dirname "$SHARED_MEMORIES")"
		cp -a "$LEGACY_MEMORIES" "$SHARED_MEMORIES" ||
			printf '%s\n' "discobox: could not carry over Codex memories from $LEGACY_MEMORIES" >&2
	fi
	mkdir -p "$SHARED_MEMORIES" "$CODEX_HOME_DIR"
	# Replace links made by the older launcher, but never follow or replace a
	# link owned by something else.
	if [ -L "$LOCAL_MEMORIES" ]; then
		case "$(readlink "$LOCAL_MEMORIES")" in
		"$SHARED_MEMORIES" | "$LEGACY_MEMORIES")
			unlink "$LOCAL_MEMORIES"
			;;
		*)
			printf '%s\n' "discobox: Codex memories already link elsewhere; leaving them unchanged" >&2
			return 0
			;;
		esac
	fi
	mkdir -p "$LOCAL_MEMORIES"
	if ! mountpoint -q "$LOCAL_MEMORIES"; then
		if [ -n "$(find "$LOCAL_MEMORIES" -mindepth 1 -maxdepth 1 -print -quit)" ]; then
			printf '%s\n' "discobox: Codex memories already exist locally; leaving them unchanged" >&2
		elif ! sudo -n mount --bind "$SHARED_MEMORIES" "$LOCAL_MEMORIES"; then
			printf '%s\n' "discobox: could not mount source-scoped Codex memories; using local storage" >&2
		fi
	fi
}
share_memories

# Codex's TUI exits at bootstrap when its first requests cannot connect: a
# signed-in start asks the ChatGPT backend for the account's workspace, and a
# failure there ends Codex with "account/read failed ... workspace routing
# discovery failed" and status 1 (issue #767). A box's first request out can
# meet a transient failure, and a launch that ends there ends the box's job, so
# a start that failed before it began a session is made again.
#
# Only status 1 is retried: 0 is a clean exit (also how a user quits the
# sign-in screen), over 128 is a signal (the user or the terminal ended it),
# and anything else (a usage error, a missing binary) would fail the same way
# again. A session began if a rollout appeared under sessions/ during the
# attempt, or one grew (a resume appends to the rollout it resumes): the prompt
# is in it, so starting again would send it twice, and the failure is the
# session's, not the start's. The rollouts are compared by name and size, not
# by time, so no clock has to agree with another.
SESSIONS="$CODEX_HOME_DIR/sessions"
DELAYS="2 5 10 20"
ATTEMPTS=1
for delay in $DELAYS; do ATTEMPTS=$((ATTEMPTS + 1)); done
attempt=1
for delay in $DELAYS ''; do
	before=$(find "$SESSIONS" -type f -exec wc -c {} + 2>/dev/null | sort)
	status=0
	codex "$@" || status=$?
	if [ "$status" -ne 1 ] || [ -z "$delay" ] ||
		[ "$(find "$SESSIONS" -type f -exec wc -c {} + 2>/dev/null | sort)" != "$before" ]; then
		exit "$status"
	fi
	attempt=$((attempt + 1))
	printf '%s\n' "discobox: Codex exited before its session started (status 1); starting it again in ${delay}s (attempt $attempt of $ATTEMPTS)" >&2
	sleep "$delay"
done
