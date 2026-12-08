# 26-12-02-231 — Health carries the last error of each pool it waits on

- **Status**: Accepted (supersedes [26-11-14-624](26-11-14-624-after-an-upgrade-the-server-is-not-ready-until-its-pools-are.md)
  §2's "counts the pools and never names them" and its rejected alternative
  "Name the pools, and why each waits, in the health answer": `/healthz` also
  carries, for each waited-on pool that has one, its name and its last error;
  the states, their codes, the count and the five-minute bound stay)
- **Date**: 2026-12-02
  Accepted by the owner by merging #1951, 2026-12-07.
  Amended in its implementation's PR, 2026-12-07, before anything shipped
  against it: §1's last error also takes the error a pool's latest reconcile
  pass ended with when its provider did not answer, and the earlier run's
  `errorMessage` no longer counts. Running the issue's case showed that a
  provider that does not answer fails the pass before the pool's row is
  written, so it records no `errorMessage` (Context). No other kind of pass
  error is carried, so what health exposes stays what was accepted
  (Consequences).
- **Issue**: [#1822](https://github.com/discobox-ai/discobox/issues/1822); split from [#1797](https://github.com/discobox-ai/discobox/issues/1797)
- **Relates to**: [26-11-15-294](26-11-15-294-a-report-after-the-reconcile-started-the-pools-agent-is-the-new-agents.md),
  [26-11-22-507](26-11-22-507-a-disabled-provider-takes-no-new-pools-and-its-existing-pools-keep-working.md)
  (which pools are waited on; unchanged)

## Context

With Docker Desktop off, every command waits on `Upgrading pools: 1 left`
(`cli/internal/cli/root.go`, `serverStartupText`) for up to five minutes and
points at `discobox admin server logs`. The cause, `dial unix
/var/run/docker.sock: connect: no such file or directory`, is only in that
log. The user waiting cannot act on a count.

The server already knows the cause at the moment it answers. A reconcile that
fails in the provider's work records the pool's `ErrorMessage` and settles
(`server/internal/resources/pools/reconciler.go`, `failReconcile`), and the
upgrade watch turns it into what the pool waits on, `its reconcile failed:
<first line>` (`server/internal/resources/pools/upgrade.go`,
`upgradeWaitingOn`). A pass whose provider cannot be built, as a Docker
provider whose daemon does not answer, fails earlier, before it writes the
row (`PoolReconciler.resolve`): the engine logs it and retries,
and the pool's row and the watch see a pool still waiting for its reconcile.
This is the issue's own case, found when it was run. Either way the reason
reaches the log and stops there: ADR
26-11-14-624 §2 keeps `/healthz` to a count, because it answers anyone, before
authentication, on every listener, and a pool's error belongs to its project.

The owner, on #1822 (2026-12-02), choosing between an admin-only route the CLI
would read while it waits, the CLI listing pools through the pool API, and
`/healthz` itself: "Write a Proposed ADR that supersedes 26-11-14-624 §2 and
lets /healthz carry the waiting pools' last errors."

## Decision

### 1. `/healthz` carries each waited-on pool's last error

Wherever `/healthz` reports `poolsUpgrading` (in `upgrading_pools`, and on a
`ready` server whose wait ran out), it also carries `poolErrors`: one entry,
`{pool, error}`, for each pool the upgrade watch still waits on that has an
error. `pool` is the pool's name; `error` is its last error.

A pool's last error is, in this order:

1. the error its latest reconcile pass in this server run ended with, when
   that error is its provider not answering (`sandbox.ErrProviderNotReachable`,
   the Docker daemon above). The server keeps it in memory beside what else
   the watch knows of the run; a pass that ends any other way clears it.
   No other error a pass returns is carried: one returned before the row
   can be the store's, or a provider build's, made with the provider's
   secrets in hand, which no API gave out before;
2. failing that, its recorded `errorMessage` (a failed reconcile, or an
   offline verdict), once a reconcile of it has settled in this run: before
   that, the row's error is an earlier run's, whose cause may be gone;
3. failing that, why its provider kept the box it last provisioned
   (`sandbox.ReportBoxKept`), while that keep is the latest settle.

A pool waiting on something that is not an error, such as its reconcile, its
agent's first report, or its last handover's drain, gets no entry. It is still
counted. Which pools are waited on, and when one is upgraded, is 26-11-14-624
§1 as amended, unchanged.

### 2. Bounded, and the count stays the total

Each `error` is its first line, cut at 200 bytes, as the log's is. The list is
sorted by pool name and holds at most five entries. `poolsUpgrading` still
counts every pool waited on, so a reader sees how many it was not shown.

### 3. Clients show it

- The CLI's server-start wait shows the first entry on its line:
  `Upgrading pools: 1 left; docker: dial unix /var/run/docker.sock: …`, and
  says how many more have an error when there are. The text comes from the
  server and is made terminal-safe before it is drawn, as the health warnings
  already are.
- `admin server status` and the connection diagnosis list every entry.
- The ready-with-warning text of 26-11-14-624 §3 is unchanged; the entries ride
  beside it.

The log still names every waited-on pool and what it waits on, errors or not.

## Alternatives rejected

- **An admin-only route the CLI reads while it waits.** It keeps errors behind
  authentication, but the waiting client then needs credentials and a second
  request while the server is half-upgraded, and a second contract beside
  health for one state. The owner chose health.
- **The CLI lists pools through the pool API.** No server change, but it lists
  per project, cannot tell which pools the upgrade waits on, and needs the
  same credentials.
- **Record a pass that fails before the row as the pool's `errorMessage`.**
  `failReconcile` marks the generation observed and settles the pass, which
  is what tells a scheduler a failure is settled rather than retried, and an
  unreachable provider is retried. Keeping it in the watch, which already
  keeps a kept box and a drain in memory for the run, changes nothing the
  rest of the server reads.
- **Carry every error a pass returns.** It would cover any failure before
  the row, but it would hand an unauthenticated caller the store's errors
  and those of building a provider with its secrets filled in, which only
  the server's log held. An unanswering provider is the case this decision
  is for, and its error is of the kind the Consequences accept.
- **Errors without pool names.** Once two pools fail, a list of errors does
  not say which pool to fix, and an error usually names its provider anyway.
- **What every waited-on pool waits on, error or not.** "Waiting for its
  reconcile" is progress, not something to act on, and the count already says
  a pool is not done.
- **Carry them only on the local socket listener.** The autolaunched server,
  where the reported case happens, listens only there, but a listener-dependent
  answer is a second shape of one contract, and the owner chose health on every
  listener.

## Deferred

Hiding `poolErrors` from a listener reachable by people who are not the pools'
projects' members (a TCP listener on a server shared between teams, or
hosted). Revisit when discobox runs a server for more than one tenant, or an
operator asks to keep provider errors off an unauthenticated port.

## Consequences

Anyone who can reach a server's port can read, while its pools upgrade or after
the wait ran out with some still stuck, the names of those pools and the first
line of their provider errors: host paths, daemon sockets, provider endpoints,
and a provider's own words when it does not answer. Nothing a pass returns
before the row reaches health unless its provider did not answer.
A server reached only through its owner's socket exposes nothing new. An
operator who exposes a TCP listener exposes this too.

An older CLI ignores `poolErrors` and shows the count, as it does today. A newer
CLI against an older server finds none and shows the count.
