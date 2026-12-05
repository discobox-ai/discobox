#!/bin/sh
# Generated from harness/codex-cli/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node '/usr/local/libexec/discobox/codex-runtime/main.mjs' codex "$(dirname "$0")/codex-image.json" "$@"
