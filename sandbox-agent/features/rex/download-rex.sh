#!/bin/sh
# rex's own installer, which install-rex.sh runs. Unpinned on purpose: rex
# moves fast (ADR 26-12-08-817 §8), and test/rexconformance says whether a new
# one still does what Discobox relies on.
#
# Downloaded whole before it is put in place, so a failed download fails the
# step rather than handing sh half a script, or none, which would succeed.
# Bounded, so that a stalled one fails the step.
set -eu

installer=/usr/local/lib/discobox/rex-install.sh
mkdir -p "${installer%/*}"
curl -fsSL --connect-timeout 20 --max-time 120 --retry 5 --retry-max-time 300 --retry-all-errors \
  -o "$installer.part" https://pkgs.superlogical.com/rex/install.sh
mv "$installer.part" "$installer"
