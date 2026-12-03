#!/bin/sh
set -eu

# The harness-run convention (ADR 0086 §3): the runtime types
# `discobox-harness-run [--resume] '<prompt>'` into the terminal's login shell.
#
# The prompt trails a resume too (ADR 0086 §4), so a user whose first launch
# failed can still see what the sandbox was asked to do. The resumed session
# already contains it, so `--continue` replaces it rather than re-sending it.
launch=
if [ "${1-}" = "--resume" ]; then
	set -- --continue
elif [ "$#" -gt 0 ]; then
	# A prompt is one prompt, however many words the shell split it into: the
	# command is typed, so `discobox run . fix the failing tests` arrives here
	# as four arguments. Joining everything after the flags back together with
	# single spaces is the wrapper's half of the convention (ADR 0086 §3).
	prompt="$1"
	shift
	for word in "$@"; do
		prompt="$prompt $word"
	done
	set --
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
