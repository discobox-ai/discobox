#!/bin/sh
set -eu

target=${DISCOBOX_BIN_DIR:-/usr/local/bin}/discobox-harness-run
# A legacy built-in or third-party bundle owns any other launcher, including
# a symlink. Compare with the exact old core no-op before replacing it.
if [ -L "$target" ]; then
    exit 0
fi
if [ -e "$target" ]; then
    [ -f "$target" ] || exit 0
    if ! cmp -s ./legacy-core-harness-run "$target" &&
        ! grep -Fxq '# Discobox core harness dispatcher.' "$target"; then
        exit 0
    fi
fi

tmp=$(mktemp "${target}.XXXXXX")
trap 'rm -f "$tmp"' EXIT
install -m 0755 ./harness-run "$tmp"
mv -f "$tmp" "$target"
