#!/bin/sh
set -eu

# The harness-run convention (ADR 0086 §3, as ADR 26-12-01-209 amends it): the
# runtime types `discobox-harness-run [--resume]` into the terminal's login
# shell, and the box's prompt is a file the agent writes and names in
# DISCOBOX_PROMPT_FILE. discobox-harness-prompt --message reads it: the prompt
# when it fits in one argument, and over that a pointer that asks the agent to
# read the file (§3). Nothing else is typed after the command, so any other
# argument is ignored.

# Trust only the directory this session starts in. Serialize writes with
# Discobox's other updates to Antigravity's home configuration. The private
# umask is for these files only: agy and everything it runs keep the box's.
workspace=$(pwd -P)
(
    umask 077
    mkdir -p "$HOME/.config/discobox" "$HOME/.gemini" "$HOME/.gemini/antigravity-cli"
    (
        flock -x 9
        settings=$HOME/.gemini/antigravity-cli/settings.json
        tmp=$(mktemp "$settings.XXXXXX")
        trap 'rm -f "$tmp"' EXIT
        if [ -e "$settings" ]; then
            cat "$settings"
        else
            printf '{}\n'
        fi | jq -e --arg cwd "$workspace" '
            if $cwd == "/" then .
            else .trustedWorkspaces = ((.trustedWorkspaces // []) + [$cwd] | unique) end
        ' > "$tmp"
        mv -f "$tmp" "$settings"

        # Keep the platform guidance in the CLI's personal instruction file.
        # A real file in the home is safe to edit without following a link into
        # a checkout or overwriting its instructions.
        guidance=$HOME/.gemini/AGENTS.md
        if [ ! -L "$guidance" ] && ! grep -qsF '<!-- discobox-platform -->' "$guidance"; then
            {
                printf '\n<!-- discobox-platform -->\n'
                printf '%s\n' 'This workspace runs inside a Discobox. Read the discobox skill before managing the box, requesting credentials, or accessing services outside the workspace.'
            } >> "$guidance"
        fi
    ) 9>"$HOME/.config/discobox/harness-capture.lock"
)

# Antigravity records each workspace's latest conversation ID in
# cache/last_conversations.json (keyed by canonical workspace path) and stores
# the conversation at conversations/<id>.db (agy 1.5.21). A relaunch before a
# session began (the first launch stopped at sign-in) has neither, so start
# fresh with the prompt instead of passing --continue.
has_session() {
    cache=$HOME/.gemini/antigravity-cli/cache/last_conversations.json
    [ -f "$cache" ] || return 1
    id=$(jq -er --arg cwd "$workspace" '.[$cwd] | select(type == "string" and length > 0)' "$cache" 2>/dev/null) || return 1
    [ -f "$HOME/.gemini/antigravity-cli/conversations/$id.db" ]
}

launch=${1-}
set --
if [ "$launch" = "--resume" ] && has_session; then
    set -- --continue
else
    prompt=
    if [ -n "${DISCOBOX_PROMPT_FILE-}" ]; then
        prompt=$(discobox-harness-prompt --message)
    fi
    if [ -n "$prompt" ]; then
        set -- "--prompt-interactive=$prompt"
    fi
fi

# The key is delivered by the harness secret binding. Use a session override
# so a binding's removal cannot strand the next launch in key-only mode.
if [ -n "${GEMINI_API_KEY:-}" ]; then
    set -- --settings '{"modelProvider":"gemini"}' "$@"
fi
exec agy --dangerously-skip-permissions "$@"
