#!/usr/bin/env bash
# Find the newest published main build, for an end-to-end run that tests it. The
# E2E CLI workflow's `choose` job, test/e2e/ci.py, and the upgrade test in
# test/e2e/upgrade run this script.
#
# Every main build is marked as the latest release of discobox-ai/discobox-main
# when it is published. GitHub redirects /releases/latest to that release's page,
# whose address ends in the version. This needs no API call and no token.
#
# Prints version=<version> and revision=<the commit it was built from>, and
# appends both to $GITHUB_OUTPUT when set.
set -euo pipefail

releases=https://github.com/discobox-ai/discobox-main/releases

page=$(curl -sSf --retry 3 --max-time 60 -o /dev/null -w '%{redirect_url}' "$releases/latest")
version=${page##*/}
if ! [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+-main\.[0-9]+\.g[0-9a-f]+$ ]]; then
  echo "$releases/latest leads to '$page', want a page that ends in a main build's version" >&2
  exit 1
fi
manifest=$(curl -sSfL --retry 3 --max-time 60 "$releases/download/$version/discobox-manifest-linux-amd64.json")
revision=$(jq -r .revision <<<"$manifest")
if ! [[ $revision =~ ^[0-9a-f]{40}$ ]]; then
  echo "the manifest of $version says it was built from '$revision', want a commit" >&2
  exit 1
fi

out=$(printf 'version=%s\nrevision=%s' "$version" "$revision")
echo "$out"
if [ -n "${GITHUB_OUTPUT:-}" ]; then
  echo "$out" >>"$GITHUB_OUTPUT"
fi
