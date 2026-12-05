#!/bin/sh
# Generated from harness/opencode/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node '/usr/local/libexec/discobox/opencode-runtime/main.mjs' opencode "$(dirname "$0")/opencode-image.json" "$@"
