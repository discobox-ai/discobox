#!/bin/sh
set -eu

# Trust only the directory this session starts in. Serialize writes with
# Discobox's other updates to Antigravity's home configuration.
umask 077
workspace=$(pwd -P)
mkdir -p "$HOME/.config/discobox" "$HOME/.gemini/antigravity-cli"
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

# The key is delivered by the harness secret binding. Use a session override
# so a binding's removal cannot strand the next launch in key-only mode.
if [ "${1-}" = --resume ]; then
    set -- --continue
elif [ "$#" -gt 0 ]; then
    prompt=$1
    shift
    for word do
        prompt="$prompt $word"
    done
    set -- "--prompt-interactive=$prompt"
fi
if [ -n "${GEMINI_API_KEY:-}" ]; then
    set -- --settings '{"modelProvider":"gemini"}' "$@"
fi
exec agy --dangerously-skip-permissions "$@"
