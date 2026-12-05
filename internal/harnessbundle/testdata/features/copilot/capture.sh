#!/bin/sh
# Generated from harness/copilot/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node '/usr/local/libexec/discobox/copilot-runtime/main.mjs' copilot "$(dirname "$0")/copilot-image.json" "$@"
