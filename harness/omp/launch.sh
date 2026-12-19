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
# already contains it, so `--continue` replaces it rather than re-sending it.
#
# A primary relaunched before its harness got a message (the first launch
# stopped at sign-in) has no session, and `omp --continue` then opens a new,
# empty one, dropping the prompt (issue #1682). So a resume continues only when
# omp would find a session for this directory, and otherwise starts a fresh one
# with the prompt, which no session means never reached omp.
#
# omp keeps a session as a *.jsonl file in a directory of the sessions root
# named for the cwd. The names have changed across releases and omp moves old
# ones forward, so the file is found by its session header instead
# (`"type":"session"`, after a title record), which names the cwd it ran in,
# and `--continue` takes only this directory's. It also passes over a session
# another client started (its header names an `origin`) and one that is
# empty: omp writes a header-only file for `/new` and before a first prompt is
# answered, and `--continue` takes a session only once it has a title, a
# reply, or a user message with text. The root is sessions/ under
# PI_CODING_AGENT_DIR when that is set, else $XDG_DATA_HOME/omp/sessions when
# that directory's omp/ exists, else ~/.omp/agent/sessions (omp 19.4.9).
has_session() {
	node -e '
const fs = require("fs");
const os = require("os");
const path = require("path");
const cwd = process.cwd();
const xdg = process.env.XDG_DATA_HOME ? path.join(process.env.XDG_DATA_HOME, "omp") : undefined;
const root = process.env.PI_CODING_AGENT_DIR
	? path.join(path.resolve(process.env.PI_CODING_AGENT_DIR), "sessions")
	: xdg && fs.existsSync(xdg)
		? path.join(xdg, "sessions")
		: path.join(os.homedir(), ".omp", "agent", "sessions");
const hasText = (content) =>
	typeof content === "string"
		? content.trim() !== ""
		: Array.isArray(content) && content.some((part) => part && typeof part.text === "string" && part.text.trim() !== "");
// Calls visit with each record of file in turn until visit returns a result.
function scan(file, visit) {
	const fd = fs.openSync(file, "r");
	try {
		const chunk = Buffer.alloc(1 << 20);
		let rest = "";
		for (;;) {
			const n = fs.readSync(fd, chunk, 0, chunk.length, null);
			const lines = (rest + chunk.subarray(0, n).toString("utf8")).split("\n");
			rest = n === 0 ? "" : lines.pop();
			for (const line of lines) {
				let record;
				try {
					record = JSON.parse(line);
				} catch {
					continue;
				}
				const result = visit(record);
				if (result !== undefined) return result;
			}
			if (n === 0) return undefined;
		}
	} finally {
		fs.closeSync(fd);
	}
}
// The title record comes before the header, so what the session holds is
// noted as it goes and decided once the header has been read.
function resumable(file) {
	let header;
	let held = false;
	try {
		return (
			scan(file, (record) => {
				if (record.type === "session" && header === undefined) {
					header = record;
					if (record.cwd !== cwd || record.origin !== undefined) return false;
				}
				if (record.type === "title" && typeof record.title === "string" && record.title.trim() !== "") held = true;
				const message = record.type === "message" ? record.message : undefined;
				if (message && (message.role === "assistant" || (message.role === "user" && hasText(message.content)))) held = true;
				return header !== undefined && held ? true : undefined;
			}) === true
		);
	} catch {
		return false;
	}
}
function list(dir) {
	try {
		return fs.readdirSync(dir, { withFileTypes: true });
	} catch {
		return [];
	}
}
const found = list(root).some(
	(bucket) =>
		bucket.isDirectory() &&
		list(path.join(root, bucket.name)).some(
			(entry) => entry.isFile() && entry.name.endsWith(".jsonl") && resumable(path.join(root, bucket.name, entry.name)),
		),
);
process.exit(found ? 0 : 1);
'
}


launch=${1-}
set --
if [ "$launch" = "--resume" ] && has_session; then
	set -- --continue
else
	# omp sends each positional argument as a message of its own, and reads one
	# starting with @ as a file to attach. After `--` every argument is literal
	# text, so a prompt that leads with a dash or an @ stays a prompt.
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
	if [ -n "$prompt" ]; then
		set -- -- "$prompt"
	fi
fi

# The egress proxy for omp's Anthropic transport (proxy-env.sh). The terminal's
# login shell has sourced it already; a launch from anywhere else has not.
if [ -r /etc/profile.d/omp-proxy.sh ]; then
	# shellcheck disable=SC1091 # Installed by the image (proxy-env.sh).
	. /etc/profile.d/omp-proxy.sh
fi

# Import the delivered credentials into omp's store, under the lock the agent
# holds to install and restore them. The guard keeps a login made in the box:
# the import runs only while the store holds nothing but what Discobox
# delivered.
CREDENTIALS="$HOME/.config/discobox/omp-credentials.json"
if [ -s "$CREDENTIALS" ]; then
	mkdir -p "$HOME/.config/discobox"
	(
		flock -x 9
		if /usr/local/libexec/discobox/omp-capture guard; then
			if ! omp auth import "$CREDENTIALS" >/dev/null 2>&1; then
				printf '%s\n' "discobox: omp could not import the harness's credentials." >&2
			fi
		fi
	) 9>"$HOME/.config/discobox/harness-capture.lock"
fi

# A client sign-in (ADR 26-12-15-359 §3) is written into omp's credential
# store before every launch, after the delivered credentials are imported, as
# its provider's only credential; once it is signed out, what was written for
# it is taken out. A failure is reported and the launch goes on.
mkdir -p "$HOME/.config/discobox"
flock -x "$HOME/.config/discobox/harness-capture.lock" \
	node /usr/local/libexec/discobox/harness-capture/signin.cjs omp \
	/usr/local/libexec/discobox/omp-image.json /usr/local/libexec/discobox/omp-signin.cjs || :

# --auto-approve approves every tool. The sandbox is the isolation boundary, so
# omp's own prompts would only guard a machine that exists to be written to —
# the same baseline the other images set. A flag rather than the settings
# overlay, so the user's per-tool `tools.approval` rules still apply
# (ADR 26-10-14-718 §4).
#
# --allow-home keeps omp where Discobox started it: started in $HOME, omp
# otherwise moves itself to a temporary directory.
exec omp --auto-approve --allow-home "$@"
