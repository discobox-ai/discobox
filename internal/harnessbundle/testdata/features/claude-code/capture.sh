#!/bin/sh
# Generated from harness/claude-code/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
if [ "${1-}" = init ]; then
    mkdir -p "$HOME/.config/discobox" || exit 1
    exec flock -x "$HOME/.config/discobox/harness-capture.lock" node '/usr/local/libexec/discobox/claude-code-runtime/main.mjs' claude-code "$(dirname "$0")/claude-code-image.json" prepare >/dev/null
fi
exec node '/usr/local/libexec/discobox/claude-code-runtime/main.mjs' claude-code "$(dirname "$0")/claude-code-image.json" "$@"
