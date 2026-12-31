#!/usr/bin/env bash
# Choose the end-to-end CLI tests that a run of the E2E CLI workflow runs, and
# whether it runs them against the newest published main build or a build of its
# own. The workflow's `choose` job runs this script (.github/workflows/e2e-cli.yml).
#
# Usage: scripts/e2e-changes.sh <event> [<base> <head>]
#
# Any event but a pull request runs every test. A pull request runs the tests of
# each command whose file it adds or changes. The tests of `send-key` are in
# TestSendKey in test/e2e/cli/send_key_test.go. A file there with no test
# function of its own name, such as box_test.go, holds helpers and chooses
# nothing. A deleted file chooses nothing either.
#
# The changes are the diff from <base> to <head>, by default HEAD^1 to HEAD.
# actions/checkout checks out a pull request as a merge commit, and that diff is
# what the pull request does to its base branch.
#
# A run tests the published build, with two exceptions that build from source:
#
#   - A run started by hand, which tests the commit it was started on.
#   - A pull request that changes a file outside test/ and docs/ that is not
#     Markdown at the top of the repository. The published build does not have
#     that change. This counts any other file, and not a list of what goes into
#     a build, so that a new directory of code is never left out.
#
# Prints run=<pattern for go test -run> and build=published or build=source, and
# appends both to $GITHUB_OUTPUT when set. The pattern is empty when there is
# nothing to run.
set -euo pipefail

event=${1:?usage: scripts/e2e-changes.sh <event> [<base> <head>]}
base=${2:-HEAD^1}
head=${3:-HEAD}

run=.
build=published
if [ "$event" = workflow_dispatch ]; then
  build=source
elif [ "$event" = pull_request ]; then
  changed=$(git diff --no-renames --diff-filter=d --name-only "$base" "$head" -- test/e2e/cli)
  printf 'Changed files in test/e2e/cli:\n%s\n' "${changed:-(none)}" >&2
  tests=
  while IFS= read -r path; do
    if ! [[ $path =~ ^test/e2e/cli/([a-z0-9_]+)_test\.go$ ]]; then continue; fi
    command=${BASH_REMATCH[1]//_/}
    source=$(git show "$head:$path")
    # The case of the letters is the function's own: send_key is SendKey.
    name=$(grep -m1 -ioE "^func Test$command\(t " <<<"$source" | sed -E 's/^func (.*)\(t $/\1/') || true
    if [ -n "$name" ]; then tests+="${tests:+|}$name"; fi
  done <<<"$changed"
  # The anchors keep TestSend from choosing TestSendKey too.
  run=${tests:+"^($tests)\$"}
  # A deleted file counts here, and a renamed one counts at both of its paths.
  if git diff --no-renames --name-only "$base" "$head" | grep -vE '^(test|docs)/|^[^/]+\.md$' >&2; then
    echo 'The published build does not have the changes above, so this run builds from source.' >&2
    build=source
  fi
fi

out=$(printf 'run=%s\nbuild=%s' "$run" "$build")
echo "$out"
if [ -n "${GITHUB_OUTPUT:-}" ]; then
  echo "$out" >>"$GITHUB_OUTPUT"
fi
