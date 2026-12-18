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
# stopped at sign-in) has no session, and `pi --continue` then opens a new,
# empty one, dropping the prompt (issue #1682). So a resume continues only when
# pi would find a session for this directory, and otherwise starts a fresh one
# with the prompt, which no session means never reached pi.
#
# pi writes a session file, *.jsonl, once it holds a message, and its first
# line is the session header, naming the cwd it ran in. `--continue` looks in
# the session directory PI_CODING_AGENT_SESSION_DIR names, else the
# `sessionDir` setting (the project's .pi/settings.json over the agent
# directory's settings.json), and takes a session there whose header names
# this directory. Without either it looks in sessions/--<this directory, its
# leading separator dropped and every other separator and colon made "-">--/
# under the agent directory (PI_CODING_AGENT_DIR, else ~/.pi/agent), and takes
# any session there (pi 1.8.0).
has_session() {
	node -e '
const fs = require("fs");
const os = require("os");
const path = require("path");
const cwd = process.cwd();
const expand = (p) => (p === "~" ? os.homedir() : p.startsWith("~/") ? path.join(os.homedir(), p.slice(2)) : p);
const agentDir = path.resolve(expand(process.env.PI_CODING_AGENT_DIR || path.join(os.homedir(), ".pi", "agent")));
function setting(file) {
	try {
		const dir = JSON.parse(fs.readFileSync(file, "utf8")).sessionDir;
		return typeof dir === "string" && dir !== "" ? dir : undefined;
	} catch {
		return undefined;
	}
}
const configured =
	process.env.PI_CODING_AGENT_SESSION_DIR ||
	setting(path.join(cwd, ".pi", "settings.json")) ||
	setting(path.join(agentDir, "settings.json"));
const own = path.join(agentDir, "sessions", "--" + cwd.replace(/^[/\\]/, "").replace(/[/\\:]/g, "-") + "--");
const dir = configured ? path.resolve(expand(configured)) : own;
// The default directory holds this cwd alone; any other is matched by header.
const filter = dir !== own;
function header(file) {
	try {
		const fd = fs.openSync(file, "r");
		const chunk = Buffer.alloc(65536);
		const n = fs.readSync(fd, chunk, 0, chunk.length, 0);
		fs.closeSync(fd);
		const record = JSON.parse(chunk.subarray(0, n).toString("utf8").split("\n", 1)[0]);
		return record.type === "session" ? record : undefined;
	} catch {
		return undefined;
	}
}
let files;
try {
	files = fs.readdirSync(dir).filter((name) => name.endsWith(".jsonl"));
} catch {
	files = [];
}
const found = files.some((name) => {
	const record = header(path.join(dir, name));
	return record !== undefined && (!filter || record.cwd === cwd);
});
process.exit(found ? 0 : 1);
'
}


launch=${1-}
set --
if [ "$launch" = "--resume" ] && has_session; then
	set -- --continue
else
	# pi sends each positional argument as a message of its own, so the prompt
	# is one argument, after `--` so a dash-led prompt stays a prompt. `--` does
	# not stop pi reading an argument that starts with @ as a file to attach,
	# though, so such a prompt leads with a space, which pi sends as it is
	# (ADR 26-10-15-259 §4).
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
	case "$prompt" in
	@*) prompt=" $prompt" ;;
	esac
	if [ -n "$prompt" ]; then
		set -- -- "$prompt"
	fi
fi

# A client sign-in (ADR 26-12-15-359 §3) is written into
# ~/.pi/agent/auth.json before every launch, over any login there for its
# provider, and once it is signed out, what was written for it is taken out.
# A failure is reported and the launch goes on.
mkdir -p "$HOME/.config/discobox"
flock -x "$HOME/.config/discobox/harness-capture.lock" \
	node /usr/local/libexec/discobox/harness-capture/signin.cjs pi \
	/usr/local/libexec/discobox/pi-image.json /usr/local/libexec/discobox/pi-signin.cjs || :

# --approve trusts the project's own pi settings and resources for this
# process. Without it pi asks, in a dialog that stalls the launch, whenever the
# directory holds .pi/ settings or .agents/skills — which a repository keeping
# its skills there always does. The sandbox is the isolation boundary, the same
# baseline the other images set; pi asks no approval before a tool call at all.
exec pi --approve "$@"
