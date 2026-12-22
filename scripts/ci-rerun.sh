#!/usr/bin/env bash
# Re-run the failed jobs of a CI run on main, once, when Depot's runner failed
# them before their first step (go tool task ci:rerun RUN=<run id>, which
# .github/workflows/ci-rerun.yml runs when CI fails on a push to main).
#
# Usage: scripts/ci-rerun.sh <run id>
#
# A Depot macOS runner sometimes fails its job with the annotation below and no
# steps (#2792). Nothing inside the job can retry that: no step of it ran.
#
# It re-runs only when all of these hold, and otherwise says which did not and
# exits 0:
#   - the run is the first attempt of CI on a push to main, and it failed;
#   - every job that did not pass or skip has no steps and that annotation, so
#     a real failure is never retried, alone or beside this one;
#   - the run's commit is still main's newest. A re-run joins main's
#     concurrency group in ci.yml, which cancels the run in progress, so
#     re-running an older commit would cancel the newest one's CI. This is read
#     last, just before the re-run; a push landing between the two can still
#     lose its run.
#
# Needs gh and jq, GITHUB_REPOSITORY, and a GH_TOKEN with actions: write and
# checks: read.
set -euo pipefail

run=${1:?usage: scripts/ci-rerun.sh <run id>}
api=repos/${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}
fault='Depot cache startup registration failed.'

leave() {
  echo "Not re-running CI run $run: $1."
  exit 0
}

info=$(gh api "$api/actions/runs/$run")
got=$(jq -r '"\(.path) \(.event) \(.head_branch) \(.conclusion) \(.run_attempt)"' <<<"$info")
want='.github/workflows/ci.yml push main failure 1'
[ "$got" = "$want" ] || leave "it is '$got', not '$want'"

# Every page's jobs, then those that neither passed nor were skipped.
failed=$(gh api --paginate "$api/actions/runs/$run/attempts/1/jobs?per_page=100" |
  jq -cs '[.[].jobs[] | select(.conclusion != "success" and .conclusion != "skipped")]')
[ "$(jq length <<<"$failed")" -gt 0 ] || leave "no job of it failed"

ran=$(jq -r 'map(select(.conclusion != "failure" or .steps != []) | .name) | join(", ")' <<<"$failed")
[ -z "$ran" ] || leave "not a runner that failed to start: $ran"

ids=$(jq -r '.[].id' <<<"$failed")
for id in $ids; do
  annotations=$(gh api "$api/check-runs/$id/annotations")
  jq -e --arg fault "$fault" 'any(.[]; .message == $fault)' <<<"$annotations" >/dev/null ||
    leave "job $id has no steps, but not the annotation '$fault'"
done

sha=$(jq -r .head_sha <<<"$info")
ref=$(gh api "$api/git/ref/heads/main")
newest=$(jq -r .object.sha <<<"$ref")
[ "$sha" = "$newest" ] || leave "its commit $sha is no longer main's newest, $newest"

gh api -X POST "$api/actions/runs/$run/rerun-failed-jobs" >/dev/null
jobs=$(jq -r 'map("\(.name) on \(.runner_name)") | join(", ")' <<<"$failed")
echo "::warning title=Re-running CI run $run::Depot's runner failed before the first step ($fault): $jobs"
