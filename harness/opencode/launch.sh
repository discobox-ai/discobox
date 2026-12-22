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
# stopped at sign-in) has no session, and `opencode --continue` then stays on
# a new session's home screen, dropping the prompt (issue #1682). So a resume
# continues only when opencode would find a session, and otherwise starts a
# fresh one with the prompt, which no session means never reached opencode.
#
# opencode keeps sessions in its database, so opencode itself is asked: its
# `session list` names the top-level sessions of the current project, newest
# first, and is empty exactly when `--continue` finds none (opencode 2.4.6).
#
# A list that fails, does not finish in 30 seconds, or is not JSON is no
# answer, and the resume goes on as asked rather than starting another
# session with the prompt: unlike a session file the other launchers find
# missing, a failed list says nothing about whether there is a session, and
# opencode's database still holds the one there may be.
has_session() {
	sessions=$(timeout 30 opencode session list --standalone --format json --max-count 1 </dev/null 2>/dev/null) || return 0
	[ "$(printf '%s' "$sessions" | jq 'length' 2>/dev/null)" != 0 ]
}

launch=
arg=${1-}
set --
if [ "$arg" = "--resume" ] && has_session; then
	set -- --continue
else
	prompt=
	if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
		prompt=$(discobox-harness-prompt --message)
	fi
fi
if [ -n "${prompt-}" ]; then
	# opencode's positional argument is the project directory, not a prompt.
	# Its --prompt is not used either: the TUI submits that before the model
	# registry holds the project's providers, so the prompt went to opencode's
	# built-in free model (opencode 2.4,
	# https://github.com/anomalyco/opencode/issues/66110). Once that is fixed,
	# `set -- "--prompt=$prompt"` here replaces the launch plugin.
	#
	# Instead the TUI starts empty, and the image's launch plugin submits the
	# prompt once the registry has loaded, on the model the TUI then chooses,
	# and says which. The prompt reaches it in a file of its own, never an
	# argument or the environment every command opencode runs would inherit.
	launch=$(mktemp -d "${TMPDIR:-/tmp}/discobox-opencode-launch.XXXXXX")
	printf '%s' "$prompt" >"$launch/prompt"
	export DISCOBOX_OPENCODE_LAUNCH="$launch"
fi

# A client sign-in (ADR 26-12-15-359 §3) is written before every launch into
# the file opencode-credentials sync imports from, over the configured entry
# for its provider; once it is signed out, what was written for it is taken
# out. A failure is reported and the launch goes on.
mkdir -p "$HOME/.config/discobox"
flock -x "$HOME/.config/discobox/harness-capture.lock" \
	node /usr/local/libexec/discobox/harness-capture/signin.cjs opencode \
	/usr/local/libexec/discobox/opencode-image.json /usr/local/libexec/discobox/opencode-signin.cjs || :

# The configured credentials live in opencode's database, which only opencode
# writes (ADR 26-10-15-848 §3). A failure is said and not fatal: opencode still
# runs, on whatever it already holds or on its free models.
if ! /usr/local/libexec/discobox/opencode-credentials sync; then
	printf '%s\n' "discobox: could not load the configured opencode credentials; starting without them" >&2
fi

# Web search is Discobox's setting (.config/discobox/opencode-harness.json),
# edited in the sandbox and saved as a harness change like opencode's own. opencode 2 searches the web with every provider
# by default, so only "off" needs saying, and a permission rule denying the
# tool is what removes it from what the model is offered.
SETTINGS="$HOME/.config/discobox/opencode-harness.json"

# What the launcher says goes on top of the inline config layers the box's
# environment already holds, a user's own included: it adds to them and never
# replaces one. A value that is not a JSON object is one opencode could not
# read either, and is replaced; so is a field inside one that an edit has to
# go into and cannot (a `permission` that is not an object, `plugins` that is
# not an array), and only that field. No edit can then fail, or undo another:
# what the launcher has to say never stops opencode from starting.
empty='{}'
layer() {
	printf '%s' "${1:-$empty}" | jq -c 'if type == "object" then . else error("not an object") end' 2>/dev/null || printf '%s' "$empty"
}
config=$(layer "${OPENCODE_CONFIG_CONTENT-}")
said=
if [ -f "$SETTINGS" ] && [ "$(jq -r '.webSearch == false' "$SETTINGS" 2>/dev/null || true)" = true ]; then
	config=$(printf '%s' "$config" | jq -c '.permission = ((.permission | objects) // {}) | .permission.websearch = "deny"')
	said=1
fi

# The launch plugin, named only by a launch that has a prompt: through
# opencode's and its TUI's environment config layers, which add to the plugins
# every other layer names. An opencode started inside the box inherits both
# layers, and with them the plugin, which finds no prompt of its own and does
# nothing (launch-plugin/); a launch inside it names the plugin once.
if [ -n "$launch" ]; then
	plugin=/usr/local/libexec/discobox/opencode-launch-plugin
	# shellcheck disable=SC2016 # jq's $p, not the shell's
	add_plugin='.plugins = (((.plugins | arrays) // []) - [$p]) + [$p]'
	config=$(printf '%s' "$config" | jq -c --arg p "$plugin" "$add_plugin")
	OPENCODE_CLI_CONFIG_CONTENT=$(layer "${OPENCODE_CLI_CONFIG_CONTENT-}" | jq -c --arg p "$plugin" "$add_plugin")
	export OPENCODE_CLI_CONFIG_CONTENT
	said=1
fi
if [ -n "$said" ]; then
	export OPENCODE_CONFIG_CONTENT="$config"
fi

# --standalone runs opencode's server inside this process rather than in the
# per-user background service. The service outlives the terminal that started
# it, and the hook plugin publishes for the terminal whose environment it runs
# in, so under a shared service every terminal's hooks would be the first's
# (ADR 26-10-15-848 §2).
#
# --auto approves every tool use a rule does not deny. The sandbox is the
# isolation boundary, so opencode's own prompts would only guard a machine that
# exists to be written to — the same baseline the claude-code and codex images
# set. A flag rather than configuration: opencode's system layer
# (/etc/opencode) is its *managed* configuration, which outranks a project's own
# rules, and the user's global config is replaced by a saved harness change.
exec opencode --standalone --auto "$@"
