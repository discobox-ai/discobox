#!/usr/bin/env bash
# Runs `depot build` with the arguments given, and runs it again when the
# registry does not serve a manifest that the build has just pushed.
#
# For an image with several platforms, depot pushes one manifest for each
# platform, then reads each one back to merge them under the image's tag. ghcr
# can answer 404 to that read for a moment after it accepted the push (#2780).
# The layers are cached by then, so another run repeats little more than the
# push.
#
# Only that error is retried, and only for a repository named by a -t argument:
# a manifest missing from any other repository, such as a base image's, is not
# one this build pushed. Any other failure ends the script at once. The
# script always exits with the status of the last depot run.
#
# Called by the Taskfile's release:image and vm:push.

set -euo pipefail

# Seconds to wait before each further attempt.
delays=(10 30)

log=$(mktemp)
trap 'rm -f "$log"' EXIT

# The error for a manifest in each repository the build pushes to, as one
# regular expression. `-t ghcr.io/owner/name:tag` is read back from
# https://ghcr.io/v2/owner/name/manifests/.
repos=''
previous=''
for arg in "$@"; do
  if [ "$previous" = -t ]; then
    repo=${arg%:*}
    url="https://${repo%%/*}/v2/${repo#*/}"
    repos="${repos:+$repos|}${url//./\\.}"
  fi
  previous=$arg
done
if [ -z "$repos" ]; then
  echo "depot-build.sh: name the image to push with -t <registry>/<name>:<tag>" >&2
  exit 2
fi
unserved="httpReadSeeker: failed open: content at ($repos)/manifests/sha256:[0-9a-f]{64} not found"

for delay in "${delays[@]}" ''; do
  status=0
  depot build "$@" 2>&1 | tee "$log" || status=$?
  if [ "$status" -eq 0 ]; then exit 0; fi
  if [ -z "$delay" ] || ! grep -qE "$unserved" "$log"; then exit "$status"; fi
  echo "::warning title=Retrying depot build::The registry does not serve a manifest this build just pushed; building again in ${delay}s."
  sleep "$delay"
done
