#!/bin/sh
# Generated from harness/pi/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node '/usr/local/libexec/discobox/pi-runtime/main.mjs' pi "$(dirname "$0")/pi-image.json" "$@"
