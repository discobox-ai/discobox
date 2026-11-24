# Provision Design

How a box is provisioned from its features
([ADR 26-10-16-423](../../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
§§3–6). What a feature's `provision.yaml` may say, and the `provision.json`
document, are the root [`provisionspec`](../../pkg/provisionspec) contract; this
package is what is done with them.

## Steps

A feature's steps are the runner's typed kinds: `file` (with `merge: json`, an
RFC 7396 merge patch over the file the box already has, which is refused
rather than replaced when it is not a JSON object, so a provider's
`daemon.json` keeps what ours does not set; its `restart` names the units that
read the file only as they start), `systemd` (enable, mask, drop-in,
through `systemctl`), `group` (asked of `runuser`, then `groupadd`), `env` (a
`/etc/profile.d/zz-discobox-<feature>--<step>.sh` script, named to sort after
the box's own profile scripts so one that sets PATH outright does not drop it,
which also puts its `path` ahead of `/usr/local/bin`'s shims; it reaches login
shells only, never an exec that gets the manifest's env; a feature's scripts
no step selecting the box still writes are removed with their records),
`download` (fetched through the environment's proxy, given up after a minute
without a byte, and moved into place only once its sha256 matches; with
`unpack`, a gzipped tar or a zip, told apart by its first bytes, unpacked
beside its directory and swapped in whole, refusing an entry or link that would
land outside it, and a zip whose entries carry no Unix modes), `packages`
(checks local dpkg status under the apt lock on every run, including matching
records; fully installed packages with matching pinned versions skip apt entirely.
Missing or partial packages use `apt-get`, requiring every repository index
fetch to succeed before installing,
keeping a configuration file already in a package's way rather
than asking; a list per distribution, the box's own os-release `ID`'s, else the
first `ID_LIKE`'s that has one, and a box no list names fails the step), and `run` (whose `inputs` name the files and directories its script reads
beside itself, so the digest covers them), each selected by `os`, `arch` and os-release
`ID`/`ID_LIKE`. On a booted box (`Runner.Booted`, systemd running: a box's
boot and a snapshot's, never an image's build) an enabled unit is started, and
a unit a step places a drop-in for, or a file names in `restart`, is restarted
if it is running (`daemon-reload`, then `systemctl try-restart`), once, after
the feature's steps,
all in one call so systemd orders them (`Step.Restarts`): it read them as it started, and the
box may have started it before the feature was provisioned — containerd and a
socket-activated dockerd are up before the `docker` feature lays their drop-ins
— so it would otherwise run without them until the next boot. Each step is keyed by a digest of its definition and every
file it names, recorded under `/opt/discobox/provision/steps/` on the root
filesystem, never a declared volume; a step whose record matches is skipped
unless its `check` exits non-zero or its package requirements are no longer
satisfied (drift), so a second run with no drift changes nothing. A
box that is not Linux of the Debian family is refused by name before any step
runs, unless it has no features to provision.

## Who runs it

| Caller | Entry | Runs |
|---|---|---|
| The agent, every boot | `Apply(…, wireOnly=false)` → `Runner.Provision` | Everything, with `Background`: the server answers meanwhile |
| `boot.Wire` / `boot.Provision` | `Apply(…, wireOnly=true)` → `Runner.Wire` | Wiring alone, before the account exists |
| `discobox-sandbox-agent snapshot` | `Apply` → `Runner.Provision` with `Snapshot` | Every step blocking, the plan's features off, and what a feature keeps out of a snapshot `Deferred`: a box provisioned as a snapshot is taken ([Snapshots](#snapshots)) |
| A reprovision: the agent's API route or `discobox-provision retry` | `Tracker.Rerun`, then `Apply` with `Retry` → `Runner.Provision` | The features not ready, as at boot ([Reprovision](#reprovision)) |
| `discobox-provision apply`, on a pool | `Apply` → `Runner.Provision` | Every feature of the pool's bundles, every step blocking, nothing off and no placeholders: nothing runs on a pool but what its bundles lay ([ADR 26-10-24-953](../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md) §2) |

At boot the trees are the box's pins' bundles, in the pins' order
(`bundlestore.Trees`, handed to `BootPlan`): a sandbox's sandbox bundle and
then its harness's, or a pool's pool bundle. Each is read at its stable link
in the content store, `agentlayer.BundleTree(name)`, pointed at the pin's
tree before the run starts, so the paths a step or a link names stay the
same across upgrades and follow the trees; a step's record keys its
feature's directory too, so one applied from another path is applied
again. Every feature's directory moved when the trees came to be linked by
name, so the first start of a box made before on a new agent runs every step
once more, which they are idempotent for (ADR 26-10-24-953, Consequences). Nothing says which
tree is which ([ADR 26-10-24-953](../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§1): order is the tie-break of what runs first, a later bundle's blocking
features after an earlier one's, and what blocks is each feature's own
`async`. A step that lays a binary the build made links it from the tree
rather than copying it, so a new agent is a new file and no step applied
again. A box with no trees has no features: `provision.json` lists none, and
its tools are its image's. What is turned off, or on, is the bootstrap's
`features` (`sandbox.json`), which the client read from the repository's
`.discobox/settings.json`.

Core's steps never lay the agent's own units: they boot a box before any
feature is provisioned, so they are root `agentlayer`'s, placed by the pool
with the agent.

## A run

```mermaid
flowchart TD
    plan["plan: order by requires,<br/>probe adopt, decide off"] -->|refused| fail["readiness failed"]
    plan --> wire["wiring of every feature on:<br/>group and env steps"]
    wire --> ph["placeholders for features<br/>left to the background"]
    ph --> block["blocking steps in requires order:<br/>every feature not async, what they require"]
    block --> ready["readiness decided<br/>(Tracker.AwaitReady)"]
    ready --> bg["the rest, in parallel,<br/>each after what it requires"]
    bg --> done["provision.json: ready or failed"]
```

- **Outcome.** A feature turned off, and required by nothing, is `off`: no
  step runs and its env scripts go, but nothing is uninstalled. One requiring
  an `off` feature is off too. A feature that is not `async`, or that one
  requires, is refused when turned off, naming both — unless its `adopt`
  check passes.
  Core (`provisionspec.Core`) is never off: the server refuses it in a
  create's `features`, and a run refuses it outright. A feature whose
  `provision.yaml` says `optIn` (only an `async` one with `snapshot: false`
  may) is off unless the box's `features` turn it on (`BootPlan`).
- **Adopted.** `adopt` is checked by the agent, not a script: each command on
  `SystemPath`, run by every user, never in a home directory, never the
  agent's own personality or a placeholder; the version floor; the writable
  paths. Adopted skips the `install: true` steps and applies the rest, and
  each of its scripts, checks included, is told where the check found each
  command (`AdoptedEnv`: `DISCOBOX_PROVISION_ADOPTED_<COMMAND>`), so it wires
  that copy rather than whatever PATH finds first — which may be one the
  check refused. An installed feature's scripts are told nothing: they know
  where they installed. A feature with a record of an install step is ours
  and is never adopted.
- **How.** Ready is `adopted`, `installed` when this run applied a step, else
  `snapshot`.
- **Blocking.** Every feature that is not `async` — core, a harness's
  features; the platform's optional features are `async` — and *whole*:
  everything a blocking feature requires, every step, its `async` marks
  overridden, since a blocking feature needs all of what it requires. In a
  blocking feature a step marked `async` defers itself and every step after
  it, so steps still run in the order written. Without `Background` every
  step blocks.
- **Failure.** A failed step is not recorded, fails its feature and those
  requiring it, and nothing else. A failure before readiness fails it, and
  its error names each failed feature's log.
- **Locks.** `packages` steps and `run` steps marked `apt` take one lock;
  before apt work for unsatisfied packages or an apt-marked script runs,
  `dpkg --configure -a` finishes any configuration interrupted by a previous
  boot under that lock, noninteractively and keeping existing configuration
  files. Then apt parses its package lists in memory (`apt-cache
  gencaches`, no cache written, no lock taken): a list a machine that died
  mid-update left cut short or empty is kept by apt as current and fails
  every later apt run, so when apt names a file of `/var/lib/apt/lists` as
  what it cannot read, the lists (all but `lock`) and the binary caches
  built from them are removed for the step's own update to fetch whole (an
  apt-marked script runs its own `apt-get update`, as every bundled one
  does). Any other failure is the step's own apt's to report. When `configure
  -a` fails (a stop mid-unpack left a package half-installed or needing
  reinstalling, which only a reinstall repairs), apt repairs it: the lists are
  updated once for the run, `apt-get install --fix-broken --no-remove
  --reinstall` names each package selected `install` or `hold` that
  dpkg-query shows `half-installed` or `reinstreq` (apt asked only to fix
  what is broken fetches such a package but does not reinstall it; one cut
  off mid-removal is not brought back; a repair that would remove a package
  fails rather than lose it), and a second `configure -a` decides. Only its failure fails the
  step; the update's or apt's is logged.
  Recovery failure fails the step without recording it. A
  `file` step with `merge: json` takes another across its read and its write,
  so features merging into one file in parallel keep each other's keys.

## Where a feature installs

A box's image may have put anything at a command's name: a link into one
user's nvm (boxd links `/usr/local/bin/{node,npm,claude}` into `/home/boxd`,
closed to every other user), a dangling link, an older copy. So which copy
*runs* and where Discobox *installs* are separate decisions:

- **Which runs is the adopt check's** — the box's own when it passes, the
  feature's own otherwise — and the feature records it rather than leaving
  later steps to find it on PATH again (ADR 26-10-16-423 §4). The node
  feature's `select` step writes `/usr/local/lib/discobox/node.env`
  (`DISCOBOX_NODE`, `DISCOBOX_NPM`, `DISCOBOX_NPM_PREFIX`) from what it was
  told it adopted, or `/usr/bin`'s NodeSource copy it installed; npm-global,
  the agent store and the harnesses' install steps read that. The Docker
  sandbox base builds that same NodeSource package in (ADR 26-11-19-780), so
  there it is adopted and nothing is installed.
- **Where it installs is always a prefix Discobox owns**,
  `/usr/local/lib/discobox/<tool>`, never a tool's default prefix and never
  through what the box has at the name: npm packages (harness CLIs, pnpm)
  into `/usr/local/lib/discobox/npm` with the recorded npm, by the node
  feature's `npm-global`; rustup with `CARGO_HOME` at
  `/usr/local/lib/discobox/rust` (each user's toolchains, registry and
  `cargo install` stay in their own `~/.rustup` and `~/.cargo`); uv into
  `/usr/local/lib/discobox/uv`; bun into `/usr/local/lib/discobox/bun`; the
  downloads `shells-editors` unpacks. Go stays under `/usr/local/go`,
  upstream's layout, which no box's image claims and every PATH puts ahead of
  `/usr/local/bin`; it links nothing.
- **What it installs wins on PATH.** Each command is linked into
  `/usr/local/bin` by core's `link-command`
  (`/usr/local/libexec/discobox/link-command`, so a feature using it requires
  core); the chosen Node's `node`, `npm`, `npx` and `corepack` too, adopted
  or installed, so a bare `node` in a launcher or capture script runs it;
  and every other name a feature puts there: `discobox` and
  `discobox-review` from their bundle trees, and nix's shims. Two lay their
  names otherwise: core's own `link-agent.sh` links with `ln`, since it runs
  before `link-command` is laid, and the runner itself links a feature's
  declared `personalities` (the `docker` personality), replacing what the
  box had at the name rather than moving it aside.
  **The policy** ([ADR 26-11-07-303](../../docs/adr/26-11-07-303-a-command-discobox-puts-on-path-is-linked-in-usr-local-bin-and-what-the-box-had-there-is-moved-aside.md)): a name Discobox links is Discobox's. Whatever the box had
  there — a file, a link anywhere, dangling or not — is moved, never deleted,
  to `/usr/local/lib/discobox/displaced/` under its own path
  (`…/displaced/usr/local/bin/node`, a later one `.1`, `.2`), and the move is
  said in the feature's log; a link already into `/usr/local/lib/discobox/`
  is one a step laid, and is replaced in place. Putting a box's copy back is
  moving it back from there. A name that belongs with a refused copy and has
  no counterpart in the chosen one — boxd's `corepack` beside a Node 25 that
  ships none — is moved aside with nothing in its place (`link-command
  --aside`), rather than left running the refused copy. The adopt check
  passes over a link to the same command in a later system PATH directory,
  so the copy it chose is chosen again once `select` links it into
  `/usr/local/bin`.
- **Each such step has a `check`** (`link-command --check`, `npm-global
  check`, the select step's `check-node.sh`, each linking step's own) that fails when the command left
  the prefix or the link was shadowed again, so the step is applied again at
  the box's next boot; a box provisioned by the old scripts, whose CLIs went
  to npm's default prefix, is repaired that way.

npm-global installs with a private temporary cache and removes only that cache.
It runs while a box provisions, at its boot or as a snapshot is taken, when the user's npm cache can be
a mounted, pool-shared volume; provisioning must not clear or remove it.
`sandbox-agent/featurescripts` runs these scripts against a fake box.

The Go installer retries download and validation up to three times within its
install step. Each attempt extracts into a private sibling of `/usr/local/go`
and runs the staged toolchain's version command before replacing the installed
tree. Exhaustion preserves the prior installation and fails the feature with
the attempts in its log; a later provisioning pass can run the unrecorded step
again. Other run steps are not automatically retried.

## Snapshots

A snapshot is a box provisioned for no sandbox, and kept so a box of the same
plan starts from it (ADR 26-10-16-423 §8). The run that takes one
(`Options.Snapshot`) leaves out every step its feature keeps out of a
snapshot — the step's `snapshot: false`, or the feature's, which is every
step of it — as `Deferred`, with every step written after it and every
feature requiring its feature, so nothing runs before what it follows. It
records none of them, so each box made from the snapshot applies exactly
those at its own boot, in order, and skips the rest on their records.
Mark what must be each box's own: anything keyed to the machine, or
provisioned fresh on purpose. `snapshot` is not part of a step's digest
(`StepDigest`): it says when the step runs, not what it does.

## Its state

`Tracker` holds the document, replaces `provision.json` whole on each change,
and is what the agent's gates and status report read. Terminals use
`AwaitReady`; declared services use `AwaitFeatures`, waiting for either their
named features or, by default, the full run, including async features. Status
updates wake feature waiters without polling. A required feature's failure or
explicit opt-out prevents launch; the default ignores opt-outs.
`Tracker.Changes` moves when the
document's state, its readiness or a feature's state does, never a step, and
with a step's progress at most once per `ProgressSpacing` ([Progress](#progress)),
and is what the agent's status wait holds the pool on. `Tracker.Observe`
hands a copy of the document to one observer after every change, a step's
name included but not its coalesced progress: the snapshot command streams
it to its taker (ADR 26-11-23-004 §1).

Each run is numbered (`Records.NextRun`, a counter beside the records), and
the document carries the run and when it started. A boot is one run: its
first wiring (`Runner.Wire`, which a boot runs more than once: its wire unit,
the agent's start, the pass once its bundles are here) takes the number and
marks it with the boot (`Records.markWired`); its later wirings and its
provisioning go on in that run (`Records.takeWired`), while the mark's run is
still the latest. A run taken since — a reprovision — leaves the mark stale,
and the next pass takes a number of its own; where the boot cannot be named,
each pass does. A feature carries its run, when it started and ended, and
when its current step started
([ADR 26-11-25-752](../../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md) §§2, 6).
A configuration does not start a run: it writes under the current one.

## The log

Each feature writes `/var/log/discobox/provision/<feature>.log`
([ADR 26-11-25-752](../../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md)).

- **Stamped.** Every line is `TIME RUN STEP MARK text`: UTC to the
  millisecond, the run, the step (`-` for none), and `|` stdout, `!` stderr
  or `#` the agent's own line (`featurelog.go`). The prefix is written by the
  agent, before the line's text, so a script cannot forge another step's,
  run's or the agent's line. A feature's first line of a run is a `#` marker
  saying why it ran (boot, reprovision, retry k/n, snapshot) and the boot.
- **Where a step writes** is an `Output`: stdout, stderr and notes, kept
  apart. A command's streams come through pipes of the agent's own
  (`commandOutput`), so a daemon a script leaves holding its stdout does not
  hold the step up: its output is waited for `drainWait` after the command
  exits. Each command's streams are pinned to its step, so what such a
  daemon writes later is still that step's line, while the log is open. The
  agent is the pipe's reader: a daemon still writing to it when the agent
  exits gets SIGPIPE ([REVIEW.md](REVIEW.md)). A partial line (a progress meter's
  `\r`) is written after `partialWait` without more; a line past
  `maxLogLine` is split (`lineCut`): after a space in its second half if it
  has one, so a URL keeps to one piece for redaction where it fits, never
  inside a UTF-8 character. Without a log directory a step's stdout and stderr
  go to the agent's stderr, and its notes nowhere.
- **Rotated between runs, never in one.** A log past `maxLogSize` (4 MiB), or
  one written before lines were stamped, becomes `<feature>.log.1` as the run
  opens it, replacing the older; a log the run has already written in (its
  last line is the run's) is neither rotated nor marked again.
- **Read back** by `LogReader` (`logread.go`): the older log then the
  current, each item's last lines, merged in time order (ties by item), its
  rotation followed by file identity, and only whole lines. Its memory is
  bounded by the tail (at most `provisionspec.MaxLogTail`) and a chunk per
  item: every line (tail 0) is merged as it is read, and one follow poll
  (`Next`) reads at most `maxFollowRead` of each log. `Add` joins an item
  to a follow, read from its run on. It redacts what it serves
  (`RedactLine`: a URL's credential-like query and fragment values, its
  password, and a token given as its user name), so a reader's copy can
  differ from the file in the box. The
  sandbox agent serves it on `GET …/provision/logs`
  ([sandbox-agent/server](../server)).

## Progress

A provisioning feature's line carries `progress`, how far the step named by
`step` has got
([ADR 26-11-24-336](../../docs/adr/26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md)).
It is shown, never acted on: readiness, a reprovision and the server read
states alone.

- **Per step.** `runSteps` starts a `stepProgress` for each step it applies,
  with a `Runner.ProgressDir` or `Runner.NetDev` (`Apply` sets `ProgressDir`, and `NetDev` on Linux), and
  ends it with the step: the tracker drops the step's progress as the next
  starts or the feature finishes, and progress for a step the feature has
  left is dropped.
- **Said by the step.** Each step gets a file in `ProgressDir`
  (`<feature>--<step>`, root's, truncated at the start, removed at the end),
  named to its `run` and `check` scripts in `DISCOBOX_PROVISION_PROGRESS`.
  The last whole line counts, in `provisionspec.ParseProgressLine`'s format:
  a detail after optional `bytes=` and `percent=` words, or apt's
  `APT::Status-Fd` lines as they are. core's `apt-get` helper
  (`/usr/local/libexec/discobox/apt-get`) points apt at it; the node
  feature's install uses it, and npm-global writes what it installs. The
  agent's own `download` reports the bytes it copied of the response's
  length, with the file's name and host, never the query; `packages` says
  it updates the lists, then runs `apt-get install` with its status on the
  file.
- **Counted by the agent.** On Linux (`Apply` sets `NetDev` there alone),
  every sample, once a second, also reads `/proc/net/dev`: the box's received
  bytes since the step started, every interface but loopback, and when that
  count last moved. A box of another OS, or one whose count cannot be read,
  reports neither, never a count that does not move. It is the box's count,
  not the step's: parallel features and the user's programs add to it. It
  moves only once the box has received `receivedFloor` (32 KiB) within
  `receivedWindow` (10 s), and reports the count as of that move: the pool's
  own calls into the box cross the same interfaces, and counted they would
  show a hung step as receiving, and wake the pool on each publish to call
  again; whichever way a runtime brings the pool's calls in, over an
  interface or not, they stay under the floor. An interface that goes keeps
  what it had received.
- **Coalesced.** `Tracker.progress` folds a sample into the document, which
  `Status` reads at once, and writes `provision.json` and moves `Changes` at
  most once per `ProgressSpacing` (5 s), the rest held for a timer. A step's
  state and name still change the document at once.

## Reprovision

A second run of the box's own plan, in the agent's process, on its tracker
([ADR 26-11-11-560](../../docs/adr/26-11-11-560-reprovision-reruns-a-running-boxs-failed-features-in-place.md)).
Nothing about the box changes; it is not a repair.

- **Start.** `Tracker.Rerun` starts one only when no run is in progress (a
  caller then joins it) and something failed: every failed feature is
  `pending` again, and readiness is reopened when one blocks it or it failed.
  A run that failed naming no feature (no plan, no bundles) reopens readiness
  with nothing pending; the agent then runs the boot's path whole.
- **Scope.** `Options.Retry`: a feature the tracker reports ready is
  `satisfied` — done before the run starts, with no wiring, step, check,
  restart or placeholder — and its line is kept. Off stays off. The rest
  plan and run as at boot, records skipping what a half-run left applied.
- **Readiness.** Reopened, it is decided again by the run, and `AwaitReady`
  joins it. A run of async features only leaves it as it was.
- **Asked in the box.** `discobox-provision retry` writes a file in `RetryDir`
  (sticky, writable by all), which the agent takes once it has started or
  joined the run (`WatchRetries`), then waits on `provision.json`.
- **Automatic retries.** The sandbox agent enables the tracker's three retries
  for failed runs (ADR 26-11-19-797). The tracker publishes the next attempt
  and its deadline in `provision.json` when the run ends. Starting a manual
  run cancels the timer and resets the count under the same lock as the run
  transition. Automatic attempts use the same reprovision path.
- **A run that cannot start** (`Fail`) fails every feature it made pending, so
  nothing waits forever.
- **After it.** `Tracker.Reprovisioned` fires when its run ends, and the
  agent then starts the declared services a failed feature kept down, or the
  run installed (`services.Manager.StartReprovisioned`).

## Placeholders

A feature left to the background has each of its `commands` written to
`PlaceholderDir`, last on every PATH (the image's PATH, and a profile script
the run writes when it writes one). A placeholder execs `discobox-provision
run FEATURE COMMAND`, which says on stderr that it waits, waits on
`provision.json`, then finds the real command past the placeholders and execs
it. A feature's placeholders go when it is ready, and every boot replaces the
set. A placeholder for a failed async feature waits through the next
scheduled retry and reports that attempt's outcome. `discobox-provision wait
FEATURE...` waits for the current attempt.

## Applying contents

`discobox-provision apply` selects local delivery when its maker supplied the
placed bundle directory. That bootstrap work runs in the foreground. Otherwise
it starts the delivered agent, preserving sandbox pulls through the pool cache
after runtime-config intake. `--wait` additionally waits for background features
to finish and reports failure; it does not choose the delivery source. No new
job service or bundle transfer mechanism is involved.

Boot, snapshot and placed-content callers use the same `Apply` function and
runner, with feature opt-outs, `Background`, `Snapshot`, and wiring-only options.
The sandbox agent clears prior provisioning status before each process starts;
a waiting caller checks that installed bundle pins match those it requested.

## Readiness waits

`Tracker.AwaitReady` joins blocking readiness until success, failure, or caller
cancellation; a caller leaving does not cancel provisioning. Boot, terminal
launches and command creation share this gate. A terminal startup deadline begins
only after blocking provisioning is ready. Services use `AwaitFeatures` for their
declared dependencies or the complete run.

## Daemon configuration

Steps marked `configuration` form the daemon startup prerequisite: files,
drop-ins and checked scripts that only lay configuration. They never enable,
start, restart or wait on a daemon. The runner and `provision configure docker`
apply the same selected steps and records under a process-safe feature lock.
Every activation validates files and script checks, including snapshot records;
required reload failure fails the prerequisite. Pending restarts of inherited
running daemons are journaled before writes, and run only in ordinary feature
provisioning after releasing the lock and joining the prerequisite.

`Apply` publishes a boot-local configuration plan after bundle intake and
proxy/trust preparation, independently of general readiness and feature
completion. Wiring-only boot does not publish one. A missing plan waits and
fails closed on the unit's startup deadline; explicit off and absent features
come from the resolved plan. The agent layer places required, ordered Docker
and containerd dependencies before boot, including on socket-enabled images.
The prerequisite validates on every activation and never waits for readiness.

A feature's `personalities` are linked during pre-readiness wiring, including
when off to retain the managed command's diagnostic. Docker's personality waits
for its feature before dispatching the native CLI or the pool builder rewrite.
Native clients are protected by the daemon prerequisite. Docker remains async
and socket activated; unchanged configuration does not restart active daemons.

The socket setup step checks that the enabled socket is listening. On recovery
from configuration failure it resets the socket's trigger limit and starts the
socket, without eagerly starting Docker or disturbing an existing listener.
