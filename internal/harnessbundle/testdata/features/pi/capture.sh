#!/bin/sh
# Generated from harness/pi/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node "$(dirname "$0")/harness-runtime/main.mjs" pi "$(dirname "$0")/pi-image.json" "$@"
