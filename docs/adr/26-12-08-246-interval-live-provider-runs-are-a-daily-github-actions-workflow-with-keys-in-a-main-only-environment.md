# 26-12-08-246 — Interval live provider runs are a daily GitHub Actions workflow, with keys in a main-only environment

- **Status**: Accepted (supersedes in part
  [26-11-18-174](26-11-18-174-live-provider-checks-run-on-an-interval-and-at-release-in-a-box-the-manager-launches-with-test-keys.md),
  for interval runs alone: §2's "the manager owns the schedule", §3's
  keys held in the manager's store, §4's validation box, and §5's comment
  on a standing issue per driver. It narrows §1 for interval runs:
  `--harness-check no` lets a run pass without the harness row, and of §6 an
  interval run does not remove an earlier run's leftovers before it starts.
  §2's release validation and "never on a pull request", §3's keys dedicated
  to testing, §5's filing of each new failure as an issue, and §6's one run
  per key, within this workflow, stand)
- **Date**: 2026-12-08
- Decided by the owner and recorded on #2320: daily runs in GitHub Actions,
  with the keys in the `live-providers` environment, limited to `main`, and
  this ADR landing Accepted with its implementation (2026-12-10); a failed
  run filed by the factory, a run that tests nothing counted as a skip and
  never a pass, and one key per provider (2026-12-16).

## Context

ADR 26-11-18-174 has the manager launch every live provider run, interval
and release alike, in a validation box bound to test keys from its own
credential store. Its "Alternatives rejected" turned down GitHub Actions
secrets: a hosted runner's egress cannot be held to the provider's hosts,
and no proxy refuses or redacts the key there.

The manager's schedule and its `validate-provider` skill have not been
built, so no interval run has happened. The owner wants one now, built
quickly: a daily run of the remote drivers known to work (boxd and archil
today; daytona joins once discobox links it and it runs green), whose
failure the factory turns into an issue.

## Decision

### 1. Interval runs are a scheduled workflow

`.github/workflows/live-providers.yml` runs once a day on a schedule, and
by hand (`workflow_dispatch`), against the head of `main`; a run by hand of
another branch is skipped. It has one job per driver, whose work is the
Taskfile targets `ci:live-run:build` and then `ci:live-run:run`
(`scripts/live-run-ci.sh`), with two steps after them: the sweep (`ci:live-run:sweep`, after a failed or
cancelled run, §4) and the summary. What either does against the provider is
`scripts/live-run.sh`, as 26-11-18-174 §1 asks.
The job builds the commit's server, CLI, disco-vm and bundles, starts its
own server on a Unix socket, runs §1's procedure (`scripts/live-run.sh`),
and keeps the report and the run's records as an artifact. The report's table goes to the
run's summary, and a failed procedure fails the job.

It never runs on a pull request.

### 2. The keys are in a main-only environment

Each provider key is a secret of the `live-providers` environment, in the
variable disco-vm reads for its driver (`BOXD_API_KEY`, `ARCHIL_API_KEY`),
and the harness's Anthropic key is `ANTHROPIC_API_KEY`. The environment's
deployment-branch policy allows `main` alone and has no required
reviewers, so a scheduled run does not wait, and a workflow pushed to any
other branch cannot read the keys. That policy, not the job's `if`, is what
keeps the keys to reviewed code. The job declares the environment. The
keys are in the environment of the step that runs the live run, and the
driver's alone in the sweep's: the build before it has none, since it goes
through the shared task action, which hands its environment to every step
inside it and may run its target twice. The
owner adds and rotates the keys. They stay keys of test accounts, as
26-11-18-174 §3 asks.

A driver whose secret is not set is skipped: its job stays green and its
summary says it was skipped and why, so it is not read as a pass. The build
before it has no key to ask, so it still runs for that driver, and a build
that fails fails the job. A driver this build does not link is skipped the
same way. With no
Anthropic key, the run does not check the harness's credential or ask it a
prompt (`--harness-check no`): those rows are SKIP, and the rest still run.

### 3. The factory files a failed run

A failed job is what reports a failure: the factory, watching the scheduled
runs, files the issue from the job's summary and evidence. For interval runs
this replaces 26-11-18-174 §5's comment on a standing issue per driver.

### 4. One run per driver at a time

Each driver's job is in a concurrency group of its own, never cancelled in
progress, so the workflow never runs two live runs on one key at once
(26-11-18-174 §6). Nothing holds it apart from a release run on the same key,
and it looks for no earlier run's machines before it starts.
A run cut short anyway, cancelled by hand or past its step's time limit,
is killed seconds later, before its own cleanup can remove what it made.
So the procedure records each scope it makes as it makes it, and a last
step, run only after a failed or cancelled job, stops whatever of the run is
still up, its server among it, and removes what is left in those scopes, listed and removed as
the procedure's own cleanup does (`scripts/live-run.sh --sweep`).

## Consequences

- No validation box or agent is in an interval run: the script runs alone
  on a CI runner, next to the keys.
- What 26-11-18-174 rejected GitHub Actions for still holds: the runner's
  egress is open, and no proxy refuses or redacts a key there. The keys are
  in those steps' environment and the provider config's temporary file, never
  on a command line. What bounds a leaked key is its test account.
- The repository is public, so a run's artifacts are too. Only the report,
  the recorded scopes, the resource records and the egress answers are
  uploaded. Pool journals and terminal captures are not, since nothing bounds
  what is in them, so a failure that needs one is run again by hand; the
  report quotes a few lines of a screen when a harness check fails. The
  server and build logs stay on the runner, and the sweep step prints the
  server log's tail to the job log, where GitHub masks the secrets.
- Release validation is unchanged: the manager's validation box, as
  26-11-18-174 §§3 to 5 say.
- `scripts/live-run.sh` takes `--harness-check yes|no` and `--sweep`.

## Alternatives rejected

- **Waiting for the manager's schedule** (26-11-18-174 §§2 to 4). The owner
  wants daily runs now, and the schedule and skill are not built.
- **An environment secret with required reviewers.** A scheduled run with
  nobody to approve it would wait forever. The environment adopted has a
  branch policy only.
- **Repository secrets.** They reach a workflow on any branch, so anyone who
  can push a branch could read the keys without review.
