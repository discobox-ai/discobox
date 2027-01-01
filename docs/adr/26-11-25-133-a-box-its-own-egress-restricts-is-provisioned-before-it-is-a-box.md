# 26-11-25-133 — A box its own egress restricts is provisioned before it is a box

- **Status**: Accepted (narrows [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §8's "a create finding none for its plan … provisions from scratch", for a
  box its own level restricts; extends
  [26-11-17-316](26-11-17-316-a-pool-reports-its-snapshots-and-each-box-what-it-started-from.md)
  §5's `startedFrom` with why a box started from the base)
- **Amended by**:
  [26-12-23-703](26-12-23-703-a-pool-at-its-machine-limit-takes-no-new-sandboxes-and-says-why.md):
  on a pool at its machine limit, a create that needs a new machine is refused
  instead of waiting for a snapshot, unless its plan's build already has a
  machine.
- **Date**: 2026-11-25

  Accepted by the owner by merging #1766, 2026-12-09.
- **Issue**: #1763
- **Relates to**:
  - [26-10-01-032](26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)
    §5, a new box restricted from its first request;
  - [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
    §1's machine-scoped layers, §5's boot that never waits on provisioning,
    and §7's pins applied at every start;
  - [26-11-03-986](26-11-03-986-a-machine-pool-snapshots-a-plan-by-committing-a-vm-it-provisioned-and-shut-down.md)
    §2, a machine pool that builds snapshots only where its driver commits.

## Context

A box made with its own level already restricted (`discobox run
--egress-deny-by-default --egress-allow github.com …`, `admin box create`
with the same flags) comes up with `failed to provision: brew, go, mise, nix,
rust`, its feature downloads refused by its own allow list. "Locked from the
first second" (#1591) costs the box its features, and nothing says which hosts
they would need. `scripts/live-run.sh` works around it by narrowing a box only
after it has provisioned.

What exists today, at `6af0718c`:

- **The server sends a create two policies**
  (`server/internal/resources/sandboxes/reconciler.go`, `createOptions`).
  `egress` is every level merged, the box's own included
  (`store.EffectiveSandboxEgress`). `provisionEgress` is every level but the
  box's own, with no passthrough (`store.ProvisionEgress`,
  `server/internal/store/egress.go`; `egress.Provision`). A server from before
  `provisionEgress` sends none, and the pool then builds no snapshot, because
  a build without a policy would run unrestricted
  (`pool-agent/sandboxruntime/snapshotdocker.go:97-100`,
  `machinesnapshot.go:177-180`).
- **A snapshot build already runs under `provisionEgress`**, anonymously
  (26-10-16-423 §8; `newSnapshotPlan`, `pool-agent/sandboxruntime/snapshot.go`).
  A box started from its plan's snapshot has its features whatever its own
  level says.
- **With no snapshot yet, the box provisions in place under its own level.**
  `deliveredImage` (`snapshotdocker.go:96-118`) starts it from the sandbox
  base image and asks for the build behind it (`requestSnapshot`). A machine
  pool's `snapshotFor` (`machinesnapshot.go:175`) does the same for a new
  machine and for a new root (`remakeOnNewRoot`, `machine.go`). The agent
  inside then fetches through the box's own proxy identity, whose policy is
  `req.Egress` (`pool-agent/sandboxruntime/runtime.go`, `SetSandboxEgress`).
- **Some creates ask for no build.** A plan that cannot be made
  (`snapshotdocker.go:102-105`), a failed snapshot lookup (`:112-114`), a
  cache clear under way and a plan that failed within `snapshotRetryAfter`
  (`snapshot.go`, `requestSnapshot`) all start from the base with no build
  behind them.
- **A build's timeout runs from its request**, not its start
  (`requestSnapshot` makes the context before taking the one-build-at-a-time
  lock), so a queued build can time out before it starts.
- **Every machine driver commits.** At the vm module pool-agent pins
  (`v0.0.0-20261203013526-7fddeeda143a`), libkrun, archil, vz, docker, boxd
  and hcs all report `Capabilities.Commit: true`; only the test driver can
  report false.
- **Levels only widen one another** (`egress.Merge`): `DenyByDefault` is any
  level's, and `Allow` is the union. So a box's own level can make its
  effective policy narrower than `provisionEgress` in exactly one way: it turns
  restriction on where no other level does. An own level that only adds
  hosts, or one under a pool or project that is already restricted, leaves the
  box at least as wide as its provisioning.
- **The box's account has passwordless sudo**
  (`sandbox-agent/boot/user.go`, `ensureUser`). Anything the box's agent holds
  as root, the box's programs can read.
- **A create error settles the box as `failed`** with its generation observed,
  and a settled failure is never tried again
  (`reconciler.go`, `ensure`). The one exception is `ErrPoolAgentUnsupported`:
  the failure is recorded with the state kept and the generation unobserved,
  and the engine retries the create with backoff.
- **Attach, and `admin box create --wait`, give up after a two-minute stall**
  (`sandboxReachableStallTimeout`, `attach_wait.go`). Any write to the
  sandbox or its pool restarts that budget.
- **Moved pins restart a Docker box in place** (`runtime.go`,
  `deliveredMoved`), and its agent applies the new pins' changed steps inside
  the running box, under its own level (26-10-16-423 §7).

The bug, then, is a box restricted by its own level whose plan has no
snapshot: on the dev loop after every agent rebuild (each changes the plan
key), and on any pool's first box of a plan.

## Decision

### 1. The rule: an own-restricted box starts from its plan's snapshot

A create is **own-restricted** when `provisionEgress` is set,
`egress.DenyByDefault` holds, and `provisionEgress.DenyByDefault` does not.
The pool reads this from what the create already carries; nothing new is
sent. A create with `provisionEgress` unset (an older server) is never
own-restricted and behaves as today.

An own-restricted box starts from its plan's snapshot, so its machine-scoped
layers (26-10-16-423 §1) were provisioned anonymously under
`provisionEgress`, never in place under its own level. Its own programs run
only once that is done, and only ever under its own policy, from their first
request. The exceptions are §3's fallback and §5's in-place provisioning.

A create that is not own-restricted is unchanged: it starts from a snapshot
when there is one, and otherwise from the base with the build behind it
(26-10-16-423 §8).

### 2. With no snapshot yet, the create waits for the plan's build

An own-restricted create that finds no snapshot for its plan, on Docker or on
a machine pool whose driver commits, a new machine or a new root alike:

- asks for the plan's build, or joins the one already running or queued
  (one build per plan, as now);
- does not start the box from the base;
- answers that it is waiting for the plan's snapshot (§4);
- once the snapshot is published, starts the box from it, as any create that
  finds one does.

The paths that ask for no build today:

- **Waits, and asks again on the next attempt:** a cache clear under way, a
  failed snapshot lookup.
- **Falls back at once (§3):** a plan that cannot be made, a plan that failed
  within `snapshotRetryAfter`, and a machine pool whose driver does not
  commit.

A build's timeout (`snapshotBuildTimeout`) runs from when it starts, not from
its request, so a build queued behind another is never cut short by the
queue. The create's wait has a ceiling: `snapshotBuildTimeout` after the
build it waits on started, or after its first waiting answer if that build
has not started by then. Past it, the create falls back (§3).

The snapshot is the plan's, so it serves every later box of the plan,
restricted or not. Nothing else about the build changes: anonymous, under
`provisionEgress`.

### 3. A failed or abandoned wait starts the box from the base, and says why

When §2 falls back (the build failed or timed out, the plan cannot be built,
the wait reached its ceiling, or the pool cannot commit), the create starts
the box from the base and provisions in place under its own level, as today.
Its features may fail as they do now, and the box is still usable for what
its level allows. A snapshot is still a cache, never a requirement
(26-10-16-423 §8): a failed build never stops a box from starting.

The box says why through what it started from (26-11-17-316 §5):
`startedFrom` `{"from": "base"}` gains a `reason`, here one that says the
box's own egress restricts it and why its plan's snapshot was not used (with
the build's error where there is one). This is not a reconcile failure: the
create succeeded. The CLI and console show it beside the box's failed
features (ADR 26-11-19-797).

### 4. Waiting is a condition the server retries, not a held request

The pool does not hold the create request open for the build. It answers a
waiting create with a distinct error. The server treats it as it treats
`ErrPoolAgentUnsupported`: it records the reason on the box with the state
kept and the generation unobserved, does not settle a failure, and retries
the create. The retry is on an interval, not the engine's backoff, so a box
starts soon after its snapshot is published. The create stays idempotent: a
retried create finds the plan's build and answers the same way until it is
done or §2's ceiling passes.

The box stays `starting`. Each waiting answer stamps the box's provisioning
progress (`sandboxProgressAt`, a field attach's stall budget watches), so
attach waits for as long as the box does. The wait is bounded by §2's
ceiling, not the stall budget, as `sandboxPoolHostWaitCeiling` bounds a wait
for a pool host. `admin box create --wait` keeps its `--wait-timeout`, a cap
the user chose. While it waits it prints the box's waiting reason, so a user
who stops at two minutes knows the box is waiting for its snapshot and can
wait longer.

### 5. What still runs under the box's own level

Some provisioning runs inside a running box, under its own policy, and this
decision does not move it:

- a step or feature marked `snapshot: false` (none ships today);
- a reprovision of failed features, by hand (ADR 26-11-11-560) or the box's
  own retries (ADR 26-11-19-797);
- on Docker, a pin move that restarts the box in place (26-10-16-423 §7). Its
  changed steps run inside the box. A machine box whose pins move gets a new
  root through `snapshotFor`, so §2 applies to it.

## Alternatives rejected

- **In-place provisioning gets its own, wider policy.** The agent would fetch
  feature downloads through a provisioning identity under `provisionEgress`.
  But the box's programs run while it provisions (26-10-16-423 §5), and its
  account has passwordless sudo, so whatever credential the agent holds, the
  box's programs can use. The box would reach, from its first second, every
  host its own level was set to refuse. That breaks the restriction #1591
  asked for.
- **Features declare their download hosts, and those join the box's level**
  the way a harness image's declared hosts do (`ImageEgressHosts`). Every
  restricted box would then reach brew's, nix's, Go's and Docker's hosts for
  its whole life, long after provisioning, which is most of what a person
  restricting it means to refuse. The lists would also have to be kept exact
  by hand for every feature and every mirror it tries.
- **The CLI warns at create and names the hosts.** It tells the user why, but
  the box still comes up without its features, and the user must either widen
  the box for its whole life or narrow it after it provisions, which is what
  `live-run.sh` already does by hand. With §2 every pool that ships
  provisions the box properly, and §3 says what still goes wrong on the box,
  where it is true.
- **A per-box build in the box's own machine, for a driver that does not
  commit.** An earlier draft had one. No shipped driver lacks commit, and a
  per-box build needs its own build identity, a durable record and a remake
  of any interrupted machine, or the box can boot holding the build's proxy
  key. Its cost buys nothing today. Revisit if a driver that does not commit
  ships.
- **The create request blocks until the build is done.** A build may take up
  to 45 minutes. Holding a pool create that long holds the reconcile and the
  request over a remote pool's tunnel, and a dropped connection loses the
  answer.
- **A failed build fails the create.** A build commits only a box whose whole
  provisioning succeeded (26-11-03-986 §1), so one flaky feature download
  would leave a restricted box unable to start at all until the next build
  succeeded. Starting from the base (§3) keeps the box usable and says why.
- **The wait has no ceiling.** A build stuck in a queue, or one asked for again
  and again, would hold a box in `starting` indefinitely. §2's ceiling trades
  the strict restriction for a box that starts, as §3 does for a failed build.
- **Wait for the snapshot for every create of a plan with none.** Boxes that
  are not own-restricted lose nothing by provisioning in place, and making
  them wait would make every plan's first box slower for no gain.

## Deferred

- **In-place provisioning of an own-restricted box under `provisionEgress`**
  (§5): a reprovision, a `snapshot: false` step, and a Docker pin move. Each
  needs a way to fetch on the box's behalf that its programs cannot use, which
  the reasoning on sudo rules out inside the box. Revisit when an upgrade of
  an own-restricted Docker box, made through `run` once it takes egress flags
  (#1764), is seen failing its changed steps, or when a shipped feature first
  says `snapshot: false` and fetches something. Rebuilding such a box from the
  new plan's snapshot, rather than restarting it in place, is the first
  option to weigh then.

## Consequences

- A box made with `--egress-deny-by-default` and a narrow allow list comes up
  with its features on every pool that ships, and its own programs never
  reach a host its own level refuses, except through §3's fallback, which the
  box reports.
- The first own-restricted box of a plan with no snapshot starts only once
  the build is done: minutes, not seconds.
- `scripts/live-run.sh` no longer has to narrow a box after it provisions; it
  can create it narrowed.
- The pool gains one create answer (waiting) and the server one condition it
  retries without settling; `startedFrom` gains a reason; a build's timeout
  moves from its request to its start.
- An own-restricted Docker box's pin move still provisions its changed steps
  under its own level (§5, Deferred).

## Open, for implementation

- The waiting answer's shape on the pool API and the server's retry interval.
- Where the create's first waiting answer is recorded for §2's ceiling (the
  box's row or the pool's), so the ceiling survives a server or pool restart.
- The exact wording of §3's `reason`, which names no ADR.
