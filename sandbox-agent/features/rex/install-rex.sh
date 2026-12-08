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
curl -fsSL --retry 5 --retry-all-errors -o "$installer" https://pkgs.superlogical.com/rex/install.sh
sh "$installer"
