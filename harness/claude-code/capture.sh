#!/bin/sh
set -eu
# Claude Code's init (runtime.cjs): onboarding, trust and a bound credential,
# written into the same credential-bearing local state the agent's restore and
# the sign-in writer change. Take their lock across the whole
# read/modify/write.
if [ "${1-}" != init ]; then
    echo "usage: claude-code-capture init" >&2
    exit 2
fi
mkdir -p "$HOME/.config/discobox"
exec flock -x "$HOME/.config/discobox/harness-capture.lock" node /usr/local/libexec/discobox/harness-capture/runtime.cjs claude-code "$(dirname "$0")/claude-code-image.json" "$@"
