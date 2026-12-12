#!/bin/sh
# rex by its own installer, which adds its package repository and installs the
# newest release of its stable channel. Unpinned on purpose: rex moves fast
# (ADR 26-12-08-817 §8), and test/rexconformance says whether a new one still
# does what Discobox relies on.
#
# Downloaded whole before it runs, so a failed download fails the step rather
# than handing sh half a script, or none, which would succeed.
set -eu

installer=$(mktemp)
trap 'rm -f "$installer"' EXIT
# Both are bounded, so that a stall fails the step rather than holding the apt
# lock for as long as the box is up.
curl -fsSL --connect-timeout 20 --max-time 120 --retry 5 --retry-max-time 300 --retry-all-errors \
  -o "$installer" https://pkgs.superlogical.com/rex/install.sh
timeout --kill-after=30 600 sh "$installer"
