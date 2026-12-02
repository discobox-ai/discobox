#!/bin/sh
set -eu
exec node /usr/local/libexec/discobox/harness-capture/runtime.cjs antigravity "$(dirname "$0")/antigravity-image.json" "$@"
