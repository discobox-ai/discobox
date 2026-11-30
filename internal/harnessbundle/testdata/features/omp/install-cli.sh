#!/bin/sh
# Generated from harness/omp/harness.json by discobox-harness-bundle
# (ADR 26-11-06-596). Change the declaration, not this file.
set -eu
export ONNXRUNTIME_NODE_INSTALL_CUDA='skip'
exec /usr/local/libexec/discobox/npm-global install '@oh-my-pi/pi-coding-agent'
