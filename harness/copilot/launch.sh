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
# stopped at sign-in) has no session, and `copilot --continue` then opens a
# new, empty one, dropping the prompt (issue #1682). So a resume continues only
# when Copilot would find a session, and otherwise starts a fresh one with the
# prompt, which no session means never reached Copilot.
#
# Copilot keeps a session as session-state/<id>/ under COPILOT_HOME, and
# writes its events.jsonl with the first message; a launch that sends none
# leaves the directory without it. `--continue` resumes the newest session
# that has one, whatever directory it ran in (Copilot 1.0.122).
has_session() {
	for events in "${COPILOT_HOME:-$HOME/.copilot}"/session-state/*/events.jsonl; do
		[ -f "$events" ] && return 0
	done
	return 1
}


launch=${1-}
set --
if [ "$launch" = "--resume" ] && has_session; then
	set -- --continue
else
	# Copilot takes no positional prompt. --interactive starts the TUI and
	# submits the prompt; the `=` form keeps a prompt that starts with a dash
	# from being read as another flag.
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
	if [ -n "$prompt" ]; then
		set -- "--interactive=$prompt"
	fi
fi

# --allow-all approves every tool, path and URL. The sandbox is the isolation
# boundary, so Copilot's own prompts would only guard a machine that exists to
# be written to — the same baseline the other images set. It is a flag because
# the image's COPILOT_ALLOW_ALL=true, which trusts the directory Copilot starts
# in, leaves an interactive session on manual approval (ADR 26-10-02-840 §4).
exec copilot --allow-all "$@"
