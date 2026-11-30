#!/bin/sh
# Generated from harness/omp/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
exec node "$(dirname "$0")/harness-runtime/main.mjs" omp "$(dirname "$0")/omp-image.json" "$@"
