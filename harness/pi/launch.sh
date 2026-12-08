#!/bin/sh
set -eu

# The harness-run convention (ADR 0086 §3): the runtime types
# `discobox-harness-run [--resume] '<prompt>'` into the terminal's login shell.
#
# The prompt trails a resume too (ADR 0086 §4), so a user whose first launch
# failed can still see what the sandbox was asked to do. The resumed session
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

resume=
if [ "${1-}" = "--resume" ]; then
	shift
	if has_session; then
		resume=1
		set -- --continue
	fi
fi
if [ -z "$resume" ] && [ "$#" -gt 0 ]; then
	# A prompt is one prompt, however many words the shell split it into: the
	# command is typed, so `discobox run . fix the failing tests` arrives here
	# as four arguments. Joining everything after the flags back together with
	# single spaces is the wrapper's half of the convention (ADR 0086 §3).
	#
	# pi sends each positional argument as a message of its own, so the prompt
	# is one argument, after `--` so a dash-led prompt stays a prompt. `--` does
	# not stop pi reading an argument that starts with @ as a file to attach,
	# though, so such a prompt leads with a space, which pi sends as it is
	# (ADR 26-10-15-259 §4).
	prompt="$1"
	shift
	for word in "$@"; do
		prompt="$prompt $word"
	done
	case "$prompt" in
	@*) prompt=" $prompt" ;;
	esac
	set -- -- "$prompt"
fi

# --approve trusts the project's own pi settings and resources for this
# process. Without it pi asks, in a dialog that stalls the launch, whenever the
# directory holds .pi/ settings or .agents/skills — which a repository keeping
# its skills there always does. The sandbox is the isolation boundary, the same
# baseline the other images set; pi asks no approval before a tool call at all.
exec pi --approve "$@"
