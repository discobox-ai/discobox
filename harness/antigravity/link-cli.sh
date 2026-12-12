#!/bin/sh
set -eu

# shellcheck source=/dev/null
. "$(dirname "$0")/agent.conf"
agent=/usr/local/lib/discobox/antigravity/antigravity
[ "$(timeout 10 "$agent" --version)" = "$AGENT_NATIVE_VERSION" ]
exec /usr/local/libexec/discobox/link-command "$@" "$agent" agy
