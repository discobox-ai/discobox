#!/bin/sh
# Claude Code's SessionStart hook: reports the session just started, resumed,
# or begun anew by `/clear`, to the terminal over OSC 7577, the Program
# Resume Protocol (ADR 26-12-04-219), as the argv that resumes it:
# `discobox-harness-run --resume-session <id>`, in claude's directory. A
# terminal that implements the protocol runs that when it is started again,
# in place of `discobox-harness-run --resume '<prompt>'`, so the terminal
# resumes this session rather than the directory's newest. A session claude
# started on the box's prompt (the launcher's DISCOBOX_CLAUDE_CODE_PROMPT,
# source "startup") reports that prompt after the id: the launcher starts
# fresh with it when the session has no conversation yet, so a terminal
# stopped before the prompt was saved still sends it. A report that cannot
# carry the prompt (the protocol takes no control character, a newline
# included, and the terminal no sequence over 4096 bytes) is not made, and
# the terminal falls back to `--resume '<prompt>'`; the session claude
# resumes then reports itself.
#
# It reports only for the claude the launcher started, whose pid the launcher
# records. Claude Code runs a hook through `/bin/sh -c`, and Ubuntu's dash
# stays the hook's parent rather than exec'ing it, so that claude is the
# hook's parent or that shell's. A claude started by something inside it (a
# `claude -p` one of its tools runs) inherits the variable, but its hooks'
# parent and grandparent are that claude and its shell, and it is not the
# terminal's to report. The report is signed with the token the terminal gave
# its program (OSC7577_TOKEN), which the launcher keeps in a file of the
# user's alone rather than in claude's environment, where any command claude
# runs would print it; without it the hook reports nothing.
#
# It never fails the session: a hook that exits non-zero is reported to the
# person, and a terminal with nothing reported falls back to `--resume`.
set -u

[ -n "${DISCOBOX_CLAUDE_CODE_PID-}" ] || exit 0
pid=$DISCOBOX_CLAUDE_CODE_PID
if [ "$PPID" != "$pid" ]; then
	# The parent's parent, the fourth field of /proc/<pid>/stat, counted after
	# the command name, which is in parentheses and may hold spaces.
	stat=$(cat "/proc/$PPID/stat" 2>/dev/null) || exit 0
	rest=${stat##*) }    # "<state> <ppid> ..."
	rest=${rest#* }
	[ "${rest%% *}" = "$pid" ] || exit 0
fi
[ -n "${DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE-}" ] || exit 0
token=$(cat "$DISCOBOX_CLAUDE_CODE_RESUME_TOKEN_FILE" 2>/dev/null) || exit 0
[ -n "$token" ] || exit 0

# The session id, then the prompt when this session is the one claude started
# on it, after a newline and before a closing "." that keeps the command
# substitution from stripping trailing newlines. Nothing for a prompt with a
# control character, which no argv element may hold.
fields=$(node -e '
let input = "";
process.stdin.on("data", (chunk) => (input += chunk)).on("end", () => {
	try {
		const hook = JSON.parse(input);
		const id = hook.session_id;
		if (typeof id === "string" && /^[A-Za-z0-9-]+$/.test(id)) {
			const prompt = hook.source === "startup" ? process.env.DISCOBOX_CLAUDE_CODE_PROMPT || "" : "";
			if (/\p{Cc}/u.test(prompt)) {
				return;
			}
			process.stdout.write(id + "\n" + prompt + ".");
		}
	} catch {}
});
') || exit 0
fields=${fields%.}
session=${fields%%"
"*}
prompt=${fields#*"
"}
[ -n "$session" ] && [ "$session" != "$fields" ] || exit 0

b64() { printf '%s' "$1" | base64 | tr -d '\n'; }

# The directory claude runs in, which the resume runs in.
cwd=$(readlink "/proc/$pid/cwd" 2>/dev/null) || exit 0
case $cwd in /*) ;; *) exit 0 ;; esac
argv="$(b64 discobox-harness-run),$(b64 --resume-session),$(b64 "$session")"
[ -z "$prompt" ] || argv="$argv,$(b64 "$prompt")"
body="pid=$pid:time=$(date +%s):argv=$argv:cwd=$(b64 "$cwd")"
mac=$(printf '%s:%s' "$body" "$token" | sha256sum | cut -d' ' -f1)
# The terminal takes a sequence of at most 4096 bytes (ESC ] 7577 ; body
# :mac=<64> ESC \): a longer report would be dropped whole.
[ "$((${#body} + 80))" -le 4096 ] || exit 0

# Claude Code starts a hook in a session of its own, with no controlling
# terminal and pipes for its output, so the report goes to claude's own
# terminal, its standard output. The sandbox gives a terminal to the user it
# runs as, so the hook, as that user, can open it.
terminal=$(readlink "/proc/$pid/fd/1" 2>/dev/null) || exit 0
case $terminal in /dev/pts/[0-9]*) ;; *) exit 0 ;; esac
# One write, so it does not land in the middle of claude's own output any
# more than one write can.
{ printf '\033]7577;%s:mac=%s\033\134' "$body" "$mac" >"$terminal"; } 2>/dev/null
exit 0
