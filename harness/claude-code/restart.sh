#!/bin/sh
# Claude Code's UserPromptSubmit hook: registers the session a prompt was just
# sent in as the command that restarts this terminal, over OSC 7577 (ADR
# 26-12-04-219). The runtime types it in place of
# `discobox-harness-run --resume '<prompt>'` when the terminal is started
# again, so the terminal resumes this session rather than the directory's
# newest.
#
# On a prompt, not on SessionStart: a session nobody has sent a prompt has no
# conversation to resume, and registering it then would leave a terminal
# stopped before its first message restarting without the prompt the box was
# given, which `--resume '<prompt>'` still sends. After `/clear` or a switch
# of session, the next prompt registers the session now running.
#
# It registers only for the claude the launcher started, whose pid the
# launcher records. Claude Code runs a hook through `/bin/sh -c`, and Ubuntu's
# dash stays the hook's parent rather than exec'ing it, so that claude is the
# hook's parent or that shell's. A claude started by something inside it (a
# `claude -p` one of its tools runs) inherits the variable, but its hooks'
# parent and grandparent are that claude and its shell, and it is not the
# terminal's to register. The report carries the token the terminal gave its
# program (DISCOBOX_RESTART_TOKEN), without which it registers nothing.
#
# It never fails the prompt: a hook that exits non-zero is reported to the
# person, and a terminal with nothing registered falls back to `--resume`.
set -u

[ -n "${DISCOBOX_CLAUDE_CODE_PID-}" ] || exit 0
if [ "$PPID" != "$DISCOBOX_CLAUDE_CODE_PID" ]; then
	# The parent's parent, the fourth field of /proc/<pid>/stat, counted after
	# the command name, which is in parentheses and may hold spaces.
	stat=$(cat "/proc/$PPID/stat" 2>/dev/null) || exit 0
	rest=${stat##*) }    # "<state> <ppid> ..."
	rest=${rest#* }
	[ "${rest%% *}" = "$DISCOBOX_CLAUDE_CODE_PID" ] || exit 0
fi
[ -n "${DISCOBOX_RESTART_TOKEN-}" ] || exit 0

session=$(node -e '
let input = "";
process.stdin.on("data", (chunk) => (input += chunk)).on("end", () => {
	try {
		const id = JSON.parse(input).session_id;
		if (typeof id === "string" && /^[A-Za-z0-9-]+$/.test(id)) {
			process.stdout.write(id);
		}
	} catch {}
});
') || exit 0
[ -n "$session" ] || exit 0

# Every prompt runs this; the terminal is written to only when the session
# changed, which keeps the write out of the way of claude's own drawing. The
# record is this claude's in this run: the pid it kept and the run's token name
# it, so a pid reused after the box restarts does not find a record of an
# earlier run, whose registration the store may since have lost or replaced.
# The token is named by its hash: the token itself is the run's secret, and a
# file name in /tmp is anyone's to list.
run=$(printf '%s' "$DISCOBOX_RESTART_TOKEN" | sha256sum | cut -c1-32)
last="${TMPDIR:-/tmp}/discobox-claude-code-restart.$DISCOBOX_CLAUDE_CODE_PID.$run"
[ "$(cat "$last" 2>/dev/null)" != "$session" ] || exit 0

# The argv, NUL-separated and base64 encoded, as OSC 7577 carries it.
cmd=$(printf 'discobox-harness-run\000--resume-session\000%s' "$session" | base64 | tr -d '\n')
# Claude Code starts a hook in a session of its own, with no controlling
# terminal and pipes for its output, so the report goes to claude's own
# terminal, its standard output. The sandbox gives a terminal to the user it
# runs as, so the hook, as that user, can open it.
terminal=$(readlink "/proc/$DISCOBOX_CLAUDE_CODE_PID/fd/1" 2>/dev/null) || exit 0
case $terminal in /dev/pts/[0-9]*) ;; *) exit 0 ;; esac
# One write, so it does not land in the middle of claude's own output any
# more than one write can.
if { printf '\033]7577;token=%s:cmd=%s\033\134' "$DISCOBOX_RESTART_TOKEN" "$cmd" >"$terminal"; } 2>/dev/null; then
	printf '%s' "$session" >"$last" 2>/dev/null
fi
exit 0
