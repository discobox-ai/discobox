# Sandbox Agent Review Notes

- Give every test policy and router temporary autostop paths, including both
  marker files, sleep requests, leases and wakes. Host power state can change
  confirmation results, and router construction updates the power marker.

- Count DNS fixture connections only after successful mTLS authentication.
  Port discovery opens plaintext and unauthenticated TLS connections to TCP
  listeners outside the ephemeral range and declarations without a stated
  protocol. A silent `tcp` result earns one repeat after three seconds;
  counting accepts inflates reuse and admission checks.

- **An fsnotify loop selects on `Errors` beside `Events`, and never calls
  `Add`/`Remove` itself.** fsnotify sends both from one reader on unbuffered
  channels, so an error nobody reads (an inotify queue overflow) holds back
  every later event, and the loop falls back to its periodic re-check
  without saying so: treat an error as a change (#1305, #1337). On Windows
  `Add`/`Remove` wait on that same reader, so one called from the loop that
  drains it blocks both for good once an error is sent mid-call (#1303).

## The DNS stub's firewall

- **A new way of putting a sandbox on a shared network keeps its interface
  under `dnsstub.pooledInterfaces`.** The stub drops what arrives for its
  address only on `eth+`, the names Docker gives a container sandbox, and
  `en+`, the names systemd gives a provider machine's NICs; anything else is
  let through, because the nested Docker's bridges must reach it. A sandbox
  attached under another name — an endpoint given a
  `com.docker.network.container_iface_prefix`, an interface an image unit
  renames, a provider whose guests keep a kernel name outside both — would
  answer its pool neighbours under its own certificate (ADR 26-10-15-760,
  ADR 26-10-16-423 §9).

## Provisioning

- **`kvm`'s GID is pinned in the sandbox base image; keep it there.** A
  sandbox is privileged and sees the host's `/dev/kvm` with the host's numeric
  owner, so `image.json`'s `kvm` in `additionalGroups` grants access only where
  the image's GID matches the host's. Package installs allocate system GIDs
  in their own order (on Ubuntu 24.04 the same image's `kvm` came out 995), so
  the base image creates it at 992 before any package runs: the GID earlier
  Debian 13 images gave it, and the one the Pop!_OS host these images were
  measured on uses. A change to the base image's distribution or packages, or
  a new group that guards a host device, has to check the GID the same way,
  not assume it.

- **A feature that differs on Debian is checked by its tests.** The sandbox
  base image is Ubuntu resolute, so every box of a Docker pool provisions a
  feature's `ubuntu:` list and its `when: {distro: [ubuntu]}` steps, as
  exe.dev's and boxd's Ubuntu machines do. Nothing this repository builds is
  Debian any more, so a feature's `debian:` list and `distro: [debian]` steps,
  kept for a Debian image a pool is pointed at, run only in their tests;
  check a change to them there.

- **A file a running daemon reads only as it starts names it in `restart`.**
  A booted box may have started the daemon before its feature was provisioned
  — containerd and a socket-activated dockerd were up before the `docker`
  feature laid their proxy and runc drop-ins, and nested containers had no
  way out until the next boot. A drop-in restarts its own unit; a plain
  `file` step (`daemon.json`) has to say which units read it.

- **A feature that `enabled: true` changes stays out of every snapshot.** A
  snapshot is keyed by what a plan turns off, not by what it turns on, so a
  create that asked for the feature and one that did not share one, and `off`
  uninstalls nothing: the second box would run what the first asked for.
  `optIn` is refused without `snapshot: false`; keep that, or put the names
  turned on into `snapshotPlan.Key`.

- **A change to a feature's default changes what two descriptions say.**
  `Settings.Features`' doc (`pkg/sandboxconfig`, which `settings.schema.json`
  is generated from) and the create request's `features` in
  `api/openapi/server.yaml` say what a box gets unasked.

- **A step that must be each box's own says `snapshot: false`.** A snapshot
  is shared by every box of its plan (ADR 26-10-16-423 §8), so a step that
  writes something keyed to one machine — a host key, an ID, a generated
  secret — or that must run fresh on every box is kept out of it, on the step
  or its whole feature; everything after it, and every feature requiring it,
  is left out with it. The snapshot command also empties `machine-id`,
  removes SSH host keys, and untrusts the build's proxy CA itself
  (`cleanMachine`), and a box made from a snapshot gives itself a new
  machine ID and SSH host keys when its bootstrap arrives (`takeIdentity`,
  on `agentlayer.SealedFile`); anything else a package generates per machine
  is the feature's to keep out.

- **The snapshot command never powers the box off, and writes no result
  into it.** It runs as its taker's exec and answers on its exit status and
  stderr; the taker stops the box. On a VM anything it leaves on the disk is
  committed, so it empties `agentlayer.SnapshotDir` before it seals, and it
  seals only a box with every feature done and none failed.

- **A snapshot provisions with none of a sandbox's mounts.** No primary
  volume, no pool cache, no declared volume is bound in a build, as none was
  in an image build: a step that writes under a declared `cache` path, which
  a plain bind hides at each box's boot, ships its content aside instead (as
  `nix` seeds its store), and one under a `data` path relies on the wiring's
  overlay. A step that needs a box's mounts in place says `snapshot: false`.

- **A snapshot is anonymous.** `discobox-sandbox-agent snapshot` runs from an
  `agentlayer.SnapshotPlan`, whose `Validate` refuses a credentials endpoint,
  secrets and sources. Nothing it reads may come from a sandbox's bootstrap,
  and nothing it writes outside the provisioned features may land on the root
  filesystem: its intake's record is `agentlayer.SnapshotStateFile`, under the
  directory it empties before it seals.

- **What a snapshot build's bridge does to the box outside its directory is
  undone before it seals.** The build reaches its pool by its sandboxes' hop,
  so on a machine pool its DNS stub takes over `/etc/resolv.conf` and records
  the provider's resolver in `bridge.ProviderResolverPath`, both on the
  committed disk. `cleanMachine` stops the bridge, then restores both; a step
  that makes the build's bridge write anything else to the root filesystem
  needs the same. Otherwise every box made from the snapshot boots naming the
  build's stub and carrying its resolver record (#1197's review).

- **Work a snapshot build does in its exec must be work systemd sees.** A
  taker's exec need not share systemd's mount namespace (boxd gives each a
  private one), so the snapshot command runs itself again in PID 1's first.
  Any other exec that mounts something a unit then reads has the same trap:
  the unit sees nothing, and a `ConditionPathExists` on it skips the unit
  with `systemctl start` still returning 0 (#1197).

- **An exec run straight after a machine's start waits for systemd's bus
  before its first `systemctl`.** A provider's start can return once the
  machine runs, and `/run/systemd/system` appears before systemd answers on
  its bus: `systemctl` then fails at once or returns while systemd is still
  starting. Call `awaitSystemdBus` first, as `provision apply` does for
  both its paths (a sandbox machine's start, a pool box's provisioning) and
  the snapshot command does (#1240).
  A start can also return before `/run/systemd/system` exists: archil's
  returns once systemd is launched (disco-vm b940c6d6), which can be before
  systemd's early mounts. So decide "systemd runs here" once, from PID 1
  (`systemdIsInit`) as well as that directory, wait for the bus on it, and
  let every later check of the directory (`provision.Apply`'s `booted`)
  follow from that wait, never from a reading taken before it. Place
  nothing under `/run` before systemd answers: systemd mounts a tmpfs over
  it where the base has none. Why: apply read the directory once, found it
  missing, skipped the wait, and seconds later `provision.Apply` found it
  and ran `systemctl` on a bus not yet up, the #1240 failure on an archil
  pool box (#1819).

- **A `merge: json` source that stops setting a member sets it to `null`
  instead of dropping it.** The merge keeps every member the file there has
  and the source does not name, which is what keeps a provider's settings; it
  cannot tell those from one an earlier version of the source wrote, so a
  member simply removed stays on every box provisioned before, for good. The
  box's own value of a member the source overwrote is not kept either.

- **An env step's `path` goes ahead of `/usr/local/bin`.** Its script sorts
  after the box's own profile scripts (`zz-discobox-…`), so every directory
  it lists shadows the `docker` and `nix` shims there (ADR 0044 §8, ADR 0075
  §4). A feature that moves a toolchain onto an env step must not list a
  directory holding a `docker` or `nix` of its own; and since the script
  reaches login shells only, a variable a non-login exec needs still belongs
  in the manifest's env.

- **No bundle script runs a feature's tool by PATH lookup, or installs into
  a tool's default global prefix.** On a box whose image links one user's
  nvm into `/usr/local/bin`, `npm install -g` as root ran that user's npm and
  installed the harness CLI into their home, where the sandbox user could
  not run it, while the node feature had installed a usable Node beside it.
  npm goes through `npm-global` (the node feature's recorded npm, into
  `/usr/local/lib/discobox/npm`); anything else installs into
  `/usr/local/lib/discobox/<tool>` and links its commands with core's
  `link-command`; a guard asks whether the tool is installed by its path in
  that prefix, never `command -v` (rustup's guard took one user's rustup for
  installed). The step gets a `check` that fails when the command left the
  prefix or is shadowed again. A feature *links* a name into
  `/usr/local/bin` only through `link-command`, never `ln -sf`, which
  deletes what the box had there. Two exceptions: core's own
  `link-agent.sh`, which runs before `link-command` is laid, and a feature's
  declared `personalities`, which the runner links itself and which replace
  the box's entry, not yet moved aside. A `file` step
  writes there only a `discobox-*` name, which no box's image ships; the
  browser's `chromium` wrapper is the one that replaces a name a box may
  have, and is not yet moved aside. Both are deferred, each with a condition
  for revisiting, in [ADR 26-11-07-303](../docs/adr/26-11-07-303-a-command-discobox-puts-on-path-is-linked-in-usr-local-bin-and-what-the-box-had-there-is-moved-aside.md). See
  [`provision`](provision/DESIGN.md#where-a-feature-installs).
- **A step fed by the adopt check must not change that check's answer.**
  The node feature's `select` linked `/usr/local/bin/node` to the
  `/usr/bin/node` it was told it adopted; the next boot's check found the
  link first, told the step `/usr/local/bin/node`, and the step's own check
  saw drift on a box that had none, and recorded Discobox's link as the
  box's Node. `systemCommand` passes over a link to the same command later
  on the system PATH; a new adopt probe keeps that property, and a test
  applies twice with the link laid.
- **A runtime integration reads `provision.json`, never the box.** Whether a
  feature is there is decided once, by provisioning (ADR 26-10-16-423 §4); a
  boot step or service that wires one checks `provisionspec.FeatureOff` (or
  the agent's `Tracker`), and treats a feature the box does not report as its
  image's. Probing for a binary instead disagrees with an `off` feature still
  on disk.
- **The exception: a feature a box asks for is absent only once a plan says
  so** (`provision.Tracker.Feature`). Code that decides at boot whether the
  box asked for an opt-in feature (the rex runtime) reads one the plan does
  not name as not wanted, not as the image's; and before any plan, or after a
  run that failed before it had one, the feature reads pending. Reading
  "absent" before a plan as "not wanted" gives up for the agent's whole life,
  as the rex runtime once did on every box.
- **Every string in `provision.json` is the box's.** Feature names, steps,
  errors and logs come from bundle trees and scripts; a reader outside the box
  escapes them as it does all text a discobox wrote (`cli/REVIEW.md`).
- **Never wait on provisioning from the agent's start.** The agent serves
  first; only the readiness gates wait (`Tracker.AwaitReady`).
- **Services wait for their own provisioning dependencies.** An empty
  `features` list waits for the full run, including async features; a stated
  list waits only for those features. Gate all launches in `services.Manager`,
  including API starts and restarts. Boot launches wait independently, so a
  default service cannot hold up one whose stated features are ready. Do not
  put the harness's `AwaitReady` gate in front of service discovery again —
  nor in front of anything else declared that boot starts: monitors wait for
  the full run too (`Tracker.AwaitFeatures(ctx, nil)`), because the image's
  monitors and the `gh` and `jq` they run on come from the async `cli`
  feature. The mistake has been made twice.
- **Wait for provisioning outside service lifecycle locks.** A restart can
  wait minutes under a live service; holding its lock prevents Stop and other
  requests from returning. Recheck live state under the lock before launching.
- **Discover provisioned image services after provisioning too.** Early
  discovery lets repository services launch independently, but a feature can
  install an image declaration later this boot. Revisit newly installed image
  declarations once the run ends, even on failure, without autostarting new
  repository declarations or retrying services already attempted. Recheck a
  builtin's owner after its wait: discovery can precede the plan marking its
  feature off, and that declaration must then stay hidden and never launch.
  A reprovision is a run that can make a feature ready too: after each one,
  start the declarations provisioning refused *this boot*, and the image's
  this boot has not launched (`StartReprovisioned`) — never one that ran or a
  person stopped, and never a repository declaration added mid-session. Decide
  it from this boot's own record, not the exec record: that outlives a
  reboot, so a service that ran before may have been refused this time.
- **Every terminal launch waits for provisioning, not only the primary's,
  and a terminal that needs no launch does not.** `terminal.Service.awaitProvisioned` is called by
  `Create`, the primary's launch, and `Revive` — an attach by a terminal's own
  id revives it without the primary's launch. A new launch path calls it too,
  on the caller's context before the detached single-flight launch, or a
  harness starts after a reboot before what it requires is back. A terminal
  still running, or a launch already in flight (which the caller joins), skips
  the wait: an agent restart provisions again under a live harness, and an
  attach to it must not wait on that run or fail with it. The rex feature,
  when the box asked for it, is part of this wait (the server composes
  `rexexec.Runtime.AwaitFeature` into `AwaitProvision`), never a wait inside
  `execs`' placement: placement runs under the launch's detached context,
  where nobody can cut a stalled install short. That wait is bounded
  (`rexexec.featureWait`), by one deadline for every call, since a launch waits
  more than once: a download that stalls never fails, so an unbounded
  wait is a box with no primary terminal. Keep it under `terminalReadyTimeout`,
  or an attach made during a stall fails before the shim terminal starts.
- **A step keeps what a later step reads.** Each step is skipped or run again
  on its own record and check, so a file a `download` leaves for the next step
  is not fetched again just because that step runs again: deleting it there
  fails the feature.
- **A step that reads what it then writes takes a lock.** Background
  features run in parallel, so a read-modify-write of a file two features
  touch — a `merge: json` file step into `daemon.json` — loses one's change
  unless it holds a lock across both (`Runner.merge`, as `Runner.apt` for apt
  and dpkg). Both steps are then recorded as applied, and the loss is never
  repaired.
- **A blocking feature needs all of what it requires.** Everything a
  feature that is not `async` requires blocks readiness whole, its `async`
  marks overridden (`featurePlan.whole`); an `async` step in a blocking
  feature defers itself and every step after it. Whether a feature blocks is
  its own `async`, never which bundle it came in: a platform feature that
  must not hold up readiness says `async: true`. Readiness reported while a requirement is in the background runs
  core's steps without it.
- **The content store trusts a digest, never a response.** `bundlestore`
  checks a manifest's bytes and a blob's against the digest that named them
  before it parses or extracts either; a layer counts as present only with
  its `.complete` marker, and a tree only with its `.json`. Each marker is
  written durably, and only after what it vouches for is synced and renamed
  into place (`fsdurable.SyncTree` for a layer, `SyncDirs` for a tree of
  links): a durable marker over a layer a hard stop lost is trusted for good,
  which is worse than no marker. Never read a
  pin from anything but `agentlayer.PinsFile`, which the pool places: what
  the box may fetch is the pool's record, and a pin the box chose would
  only be refused there.
- **The agent bundle is one layer, the agent alone.** Whoever makes a box
  places it from the `agent` stage's one layer (`agentlayer.ExtractAgent`,
  ADR 26-10-24-953 §2); a second `COPY` there stops every box booting. The
  platform carries no agent: core links the placed one
  (`/opt/discobox/current`), never a copy in a tree.
- **Every `COPY` into the platform stages (`platform-features`, `platform-linux`) is `--link`.** Without it each
  layer carries `/features/` as the stage last left it, so an edit to one
  feature moved every layer after it, and every box fetched them all again: a
  comment in `go`'s provision.yaml moved eleven layers. A layer added there
  without `--link` brings that back silently.
- **A delivered box's first boot has no trees when wiring runs.**
  `discobox-wire.service` and the account step run before the agent fetches
  its bundles, so a feature's groups do not exist for the account to join and
  its env is not wired then. What a feature makes before the account must be
  made again once the store is filled and before readiness
  (`boot.JoinFeatureGroups`): a first cut left the account without `brew`
  until the box's next boot.
- **A unit the intake starts that a feature lays must be started by that
  feature.** The intake skips a `proxyUnits` unit systemd has no file for,
  because a delivered box's first delivery lands before its features and
  failing it would hold the fetch that lays them. So on that boot nothing
  but the feature starts it: an `enable` entry in its `systemd` step (which
  runs `--now` on a running box), as the BuildKit bridge has, or a unit that
  pulls it up, as `docker.service`'s `Upholds=` does the nested-Docker
  bridge. A unit laid with neither never starts on that boot.
- **A step that works only before the box boots fails on every delivered
  box.** Those provision at first boot, with the pool's mounts in place
  (`/nix` is the shared cache). `install-nix.sh` installs into a private
  mount namespace for this reason; a step that refuses a mount, or writes
  where a volume will be bound, needs the same.
- **A box whose store holds its pins fetches nothing.** `state.json` maps
  each kept pin to its tree, and `Apply` takes that tree without asking the
  asset host; a boot that needs the network for what it already holds fails
  readiness whenever the pool's asset route is down.
- **A fetch one `Apply` shares runs under `Apply`'s ctx, never one caller's
  narrower one.** Pins share layers, and a shared fetch is made once for all
  of them. If it runs under one tree's own cancelling group, that tree's
  transient failure cancels it, and the other pin gets `context.Canceled`,
  which `provisionBox` reads as the box shutting down: no retry, no failure
  recorded, where the transient error is retried. A tree's group waits for
  its layers and cancels nothing; only `Apply`'s cancels, after it holds the
  first real error.

- **A machine's name is its agent's to keep, at every wiring, and never
  fails it.** The pool places no name: `nameMachine` writes `/etc/hostname`
  where it differs, replaces `/etc/hosts`' `127.0.1.1` line, and names the
  running kernel. Never append the name to `/etc/hosts`: a machine made from
  another's snapshot carries the other's name line, and an append leaves it
  resolving both. Never rewrite the rest of the file either: a provider or
  base may resolve its own hosts there. And never return a naming failure
  from the wiring: a failed wiring powers the machine off at every boot,
  while a misnamed one works.

## Run identity

Getting "which user does this run as" wrong is the most repeated mistake in this
module. It fails quietly — the process starts, and only some capability is
missing — so it survives review easily. Rules, and why each exists:

- **Resolve through [`runuser`](runuser/DESIGN.md), never by hand.** One call:
  `runuser.Resolve(layers, need)`, with the image, manifest and request layers
  and the fields the caller needs. Precedence and completion belong to it and
  to `sandboxuser.Merge`. The bootstrap's `user` (boot's `Wire` and
  `Provision`), `DISCOBOX_USER_*` (boot's `manifestUser`, in the export
  container) and `config.ExecDefaults` (the server's `execDefaultUser`) are read once
  each, as the manifest layer. Treating either as the resolved user is a second
  construction of the same identity, and the two always drift. That drift is
  exactly how terminals came to run without the sandbox's supplementary groups
  while plain execs kept them.
- **Outside boot, ask the exec manager.** `execs.Manager.ResolveUser(req)`
  supplies the three layers and does no merging of its own. `terminal`, the
  server and `ports` all go through it. Do not assemble layers yourself, and do
  not rebuild the default user.
- **Never invent an id.** No `uid = 0`, no `gid = uid`, no `uid = 1000` for a
  bare name. UIDs and GIDs are separate namespaces; `uid == gid` is a `useradd`
  default, not a rule. A missing id is read from the passwd entry, and a uid with
  no entry is an error.
- **Never fall back after a failed resolve.** Returning the error is the point;
  substituting a default reintroduces the guess.
- **Groups are all-or-nothing.** A request naming none inherits the sandbox's; a
  request naming any uses exactly those. Never union the two — merging makes the
  manifest a floor no caller can get under, so nothing can ever run with fewer
  groups than its sandbox.
- **A request chooses identity and membership independently.** Naming a user
  must not change groups, and naming groups must not change the user.
- **Group names resolve only in the sandbox.** `/etc/group` lives in the image.
  Code running on the pool host or in the control plane cannot resolve a name and
  must not guess a number for it; it leaves the value unset (`-1` for a chown)
  and lets the sandbox decide.
- **Provisioning asks `runuser` too.** A step that makes a group
  (`provision`) decides whether it is already there with
  `runuser.LookupGroupID`, not by reading `/etc/group` itself: one reader
  means its rules (a numeric entry is a gid) hold for every caller,
  `runuser.FixedDatabase()` fakes the database for every test, and two parsers
  of one file drift.
- **Boot never changes an account in place, and deletes before it resolves
  the group.** An account holding the sandbox's uid or name that is not
  exactly the sandbox's is deleted and the account made fresh (ADR
  26-10-16-423 §14); a `usermod --login`, `--uid`, `--gid` or `--home` on it
  is the rename that failed on a logged-in provider user (PR #180). The
  deletion comes before `ensureGroup`: `userdel` takes the account's own group
  with it, so a group resolved first can be gone by `useradd`.
- **A group the image never created is skipped, not fatal.** `runuser.Groups`
  drops it from the credential, the same way boot's `ensureAdditionalGroups`
  skips it, so the two cannot disagree about the same image. A harness Dockerfile
  that forgot to install a package must not break every process in the sandbox.
  Boot logs each group it skipped, so a user missing one says why: a warning
  when nothing will try again (`JoinFeatureGroups`, or provision on a box with
  no pins), info only from provision on a box with pins, whose later
  `JoinFeatureGroups` joins a group a fetched feature makes. That call runs
  only when `fetchBundles` fetched, so never log at info on the assumption
  that it follows.

Decision records: [ADR 0025](../docs/adr/0025-the-sandbox-user-is-one-contract-resolved-inside-the-sandbox.md),
[ADR 0033](../docs/adr/0033-user-resolution-is-one-layered-resolver-with-declared-gaps.md).

## Who started an exec

- **An operation on an exec names its caller.** Pass the request's caller, or
  `execcaller.Agent` with a reason for what the agent does on its own account.
  Never record the agent for a request that named nobody: that is unknown
  (ADR 26-12-21-903 §7).
- **A Rex method that ends a run is recorded before it is forwarded**
  (`routeControl.recordClose`). Adding a method to `rexrelay`'s forwarded list
  means reading whether it closes a block.
- **A metadata key the agent reads back is refused from a request.** The agent
  knows its primary terminal, its services and its monitors by exec metadata,
  and records itself and its reason from them. A client that could write such a
  key would have the agent recorded for its own exec. A new key goes in
  `agentMetadata` (`server/handler.go`).

## What travels with a discobox

- **Never resolve a harness, secret or config by an ID the agent stored in
  its own state; resolve the sandbox's own.** `/var/lib/discobox` — the
  agent's database, its exec records with their `harnessId` among them —
  travels with an export (ADR 0129), and a config ID is local to the server
  that minted it (ADR 0123). The control plane resolves what its manifest
  names by name on import, but nothing rewrites what the box wrote down, so
  an ID read back from a record names the source server's config. Revive did
  exactly that, and a transferred discobox could not be attached (#356). A stored ID is
  what something was created for, which is history; what runs now is the
  bootstrap's.

## Testing identity

- Use `runuser.FixedDatabase()` with `t.Cleanup`. Never resolve against the
  machine's real accounts — `osuser.Current()` makes a test pass or fail on
  whoever runs it, and hides id assumptions behind whatever the host happens to
  use.
- Do not write fixtures where `uid == gid` — boot's passwd and group fakes
  included. That coincidence is what the rules must not rely on, so
  reproducing it hides the bug.
- **A helper that an untagged test file uses lives in an untagged file.** One
  in a `//go:build !windows` file, such as `execs/supervision_test.go`, leaves
  the package's tests uncompilable on Windows, and a Linux run passes. `go
  tool task check:windows` shows it.

## Testing a terminal wait

- **A test of what `discobox wait` sees goes through the wait route with the
  point the CLI sends** (`fromLastInput`, `TestWaitFromLastInputFindsAHarnessThatEndedBeforeIt`
  in `server/terminal_io_test.go`), not only through the shim with a `Since`
  set before the exec started. The route chooses the point; a shim test that
  picks an earlier one passes while the CLI's wait, counting from later, holds
  forever on a report made before it (#1889).

## Testing a resumable attach

- **A test that waits on `Delivery.Positions` keeps the attach drained the
  whole time** (`drainFrames` in `execs/shim_resume_test.go`), not only until
  the output it expects. `resume.Conn` takes an `Ack` in only inside
  `ReadFrame`, and the host may send the output an action caused before that
  action's `Ack`, so a test that stops reading at that output and then polls
  can wait forever for an `Ack` sitting unread (#417).
- **A test that waits for a socket peer's half-close sets a deadline on its
  reads and skips on Windows** (`requireUnixHalfClose` in
  `shimproxy/shimproxy_test.go`). On Windows a read pending while its peer
  shuts the socket down can stall instead of returning EOF
  (go.dev/issue/49352), and with no deadline that holds the whole `windows`
  job until go test's 10-minute timeout (#473). The skip says the path is
  untested there, not out of scope: a Windows Supervisor runs the same shim on
  a Unix socket.
- **A Unix-socket protocol frames its reply; a client never reads it to EOF.**
  The same Windows stall (go.dev/issue/49352) hits a read pending when the
  peer closes, so `io.ReadAll` of a reply the server ends by closing times out
  with the reply already sent (#475, `hooks.Publish`). End the reply with a
  newline (or a self-delimiting encoding such as one JSON value) and read
  exactly that.

## Testing a program's signals

- **A test program that must see every signal, or the last of a burst, is not
  a shell trap.** Use the test binary itself, as a `TestMain` mode
  (`runSizeRecorder` in `execs/sizerecorder_test.go`). Under `nix develop`,
  which is how CI runs tests, `sh` is bash, and bash drops a signal that
  arrives while it is still running the trap for the same signal. A trap's
  output is on disk before the trap returns, so a test that answers each
  record with its next resize sends that resize into the dropped window. The
  repaint's shrink-and-restore nudge is such a burst (#468).

## Testing a program's output

- **A test that collects a multi-process program's output sets
  `cmd.WaitDelay`.** With `Stdout` or `Stderr` set to anything but a file,
  `Wait` returns only once every process holding the pipe has closed it, not
  when the program exits. A browser's renderers inherit its stderr, so a stuck
  child turns a fast failure, and the `Kill` then `Wait` of a cleanup, into a
  hang until go test's timeout (`browserRun.open` in
  `desktop/capture_e2e_test.go`, #508).

## The desktop's X server

- **Nothing but `x11-display.socket` may remove, replace or listen on
  `/tmp/.X11-unix/X0`.** It is how a stopped X starts again; once the file is
  gone the socket unit still reports itself listening and `:0` is dead until
  it is restarted. Lost twice: an `ExecStartPre` that swept it as stale state,
  then Xorg's own `unix` transport, which `-nolisten local` does not turn off
  on Linux (#1252). Check any change to `xvfb.service`'s flags or cleanup
  against it, on a box: stop X and see that the file's inode survives.
- **A running X is reached over a unix socket, not the TCP proxy.** Over TCP
  Xorg refuses MIT-SHM attaches and x11vnc exits on the refusal, so a change
  that sends every client through `x11-display.service` breaks the VNC
  desktop. Keep Xorg's abstract socket (`-listen local`).
- **Code that asks whether X is running must not ask through `:0`.** Any
  client connection there may start it. Dial Xorg's own `127.0.0.1:6000`
  (`desktop.Display.serverRunning`), and ask each time rather than remember.

## Processes

- Credentials must set supplementary groups explicitly. `NoSetGroups` leaves the
  child holding the *agent's* groups — the agent is root — so a process dropped
  to the sandbox user silently inherits root's groups and none of its own.
- Identity resolution is per platform only behind `runuser`'s seam
  (`platform_linux.go`, `platform_other.go`), and both resolvers build
  everywhere so the one-account one is tested on Linux; keep identity logic out
  of `_unix.go` files, because darwin is unix and has no POSIX ids here. Only
  the credential and `SysProcAttr` construction are otherwise per platform
  (`execs/credential_linux.go`, `execs/credential_darwin.go`,
  `execs/process_unix.go`, `execs/process_windows.go`). Run
  `go tool task check:windows` before relying on that split.
- Off Linux, a request naming another user, a uid or a group set is refused
  with `sandboxuser.OneAccountError`, never dropped. Do not "tolerate" one by
  clearing the fields: that runs the exec as the one account while its record
  says it asked for someone else (ADR 0145 §5).
- A signal a platform cannot deliver as asked is mapped to its nearest real
  mechanism and recorded as an exec event. A new mapping goes in `procio`'s
  delivery tables with a `Reason`; one with no reason is a signal delivered as
  itself.
- **On a PTY, only a signal that ends a program goes to the terminal's
  foreground group (`procio.ForegroundGroup`); suspend and resume stay on the
  exec's own.** A primary terminal is a shell running the harness as a job, so
  a terminating signal sent to the exec's own group reaches only the shell,
  which ignores it (#1217). Stopping that job instead hands the terminal back
  to the shell, and a `SIGCONT` from outside resumes it in the background,
  where its next terminal read stops it again: only the shell's `fg` puts it
  back in front. A test of a suspend that reaches a job uses a job that reads
  its terminal; a `sleep` reads `S` whether it is in front or not.
- **A process that starts another catches the signals it must outlive,
  never ignores them.** An ignored signal stays ignored across `exec` in the
  program it starts; a caught one is reset. The harness runner script traps
  with handlers that do nothing, never `trap ''`, for this reason.

## Supervision

- **The supervisor's lifetime lock is `flock`, never `fcntl`.** A flock
  belongs to the open file description, so it travels to the shim with the
  descriptor and outlives the supervisor closing its own copy; a POSIX record
  lock belongs to the process and would be released the moment it did.
- **Only the shim takes the lock exclusively.** Every probe and wait in the
  agent takes it shared. An agent-side exclusive lock, however brief, reads
  as a live shim to a concurrent probe, and `Stop` then signals a pid that
  may already be someone else's.
- **The shim marks the lifetime descriptor close-on-exec before it starts
  anything** (`execs.HoldLifetime`). A command that inherited it would hold
  the lock past the shim's exit, and the exec would read as running for as
  long as anything it started did.
- **A terminal's stop hangup is a close of a blocking PTY master.** The pty
  package's ioctls go through `Fd()`, which puts the master in blocking mode,
  and Go closes a blocking descriptor only once the read pending on it
  (`copyOutput`'s) returns. So `procio.Process.Hangup` takes effect with the
  program's next output, not at once: a starting shell's prompt is what lands
  it (#1142). Do not move the hangup later in the stop (after a delay, or
  after the grace's first part) on the belief that it is immediate: a shell
  that has already drawn its prompt writes nothing more, and the close would
  then wait out the grace with it.
- **A stop ends the command's session, not its process group.** An
  interactive shell gives every job its own group; a group kill leaves a
  terminal's background jobs running after the exec reads stopped.
- **Never signal a session without asking whether it is still the
  command's** (`signalSession`, `endSession`). Every exec command leads a
  session, so "leads a session" does not identify one: a live leader must
  have the kernel identity the shim recorded (`Exec.ProcessIdentity`), and
  compared exactly. A wall-clock start within a tolerance is not an identity:
  a process that reused the number within it passes.
- **A session the shim signals after its linger needs a live member it
  already knew** (`endWhatTheCommandLeft`, `sessionMembersProvenBy`). By then
  the leader is long gone, so `sessionStillOurs`'s "leader gone, the rest is
  ours" no longer holds: the number may lead another exec's or a service's
  session, and only a member still alive keeps it reserved. A listing counts
  only if a known member is still in the session once it is done; once none
  is, nothing is listed or signalled again, however much the session holds.
- **The command's identity is read even if it has already exited**
  (`childIdentity`, not `processIdentity`, in `start`). A command that forks
  a job and returns often exits before the shim reads it. It is still the
  shim's unreaped child, so its zombie is still it. An empty identity lists
  nothing at the exit, and everything the command left escapes the exec.
  Under load this failed the leftover contract subtests one run in three.
  `shim.go` builds on every platform, so a per-platform helper it calls has a
  Windows definition beside it (`supervisor_windows.go`).
- **What a command left is listed from its exit on, and one listing at a
  time** (`keepLeftKnown`, `refreshLeft`). The exit is published only once
  the output drains, and a job holding the output can start a server first,
  so re-listing that waits for the linger misses it. The list has more than
  one writer, so the read, the listing and the write go under one lock: a
  slower listing stored last would drop what a newer one found.
- **A test of what a leftover starts later says which listing it relies on.**
  One whose starter stays alive past the shim's next listing proves the
  re-listing, not the case where the starter exits right after the fork,
  which the Supervisor does not catch (#3142). Don't present the first as
  covering the second.
- **A change to what an exec's lifetime covers is a change to every recipe
  that runs a background job through exec.** Search the skills and docs
  (`.agents/skills`, `sandbox-agent/features/core/skills`, `docs`) for
  `nohup`, `setsid` and `&` run through `discobox exec`/`d exec`, and move
  them to `exec -d` (#1579).
- **An error reaching a run's own process is not its end.** A lock that
  cannot be waited on is not a shim that ended, and a rex run's keeper
  whose watch stream cannot be dialed or broke off has not exited: only a
  socket that is gone or refuses (`rexexec.launcherGone`), or the stream's
  own `Exited`, says so. Reading an error as "gone" demotes the exec to lost,
  or ends its waits and refuses its input, and the terminal layer relaunches
  a lost terminal over the run still going.
- **Write a runtime file only through `writeRuntime`/`writeRuntimeIfChanged`,
  and read it only through `readRuntime`/`readRuntimeFile`, never
  `os.ReadFile`.** Readers take no lock, so
  anything that writes it in place (`os.WriteFile`, `O_TRUNC`) can leave it
  torn, and a torn file silently loses the shim's exit (#203). On Windows a
  plain read racing the replace can fail for an instant too, which loses the
  exit the same way; `readRuntimeFile` waits it out. Anything staged in the
  runtime directory must not end in `.json`, or the watcher takes it for an
  exec.
- **Every writer of a runtime record holds `lockRuntime` for its write, and
  across its read when it writes back what it read, in whichever process.** A
  write that follows a call to the run's process (a shim's answer to a start)
  re-reads under the lock and leaves an ended record alone
  (`writeStartAnswer`). The agent takes the lock through `lockRecord`, and
  takes `lockExec`, the mutex alone, where it leaves the file as it is;
  the shim and the rex keeper take it themselves. An in-process mutex alone
  let an agent's observation write a run back over the exit its launcher had
  just recorded, which then read `lost`. The lock file is never removed, and
  ends in neither `.json` nor `.lock` (the supervisor's units).
- **A quiet output stream says nothing of whether the output is all in.** A
  rex run's keeper reads back a mark it wrote to the program's terminal
  after the program exited; a wait timed from the last output returned before
  output that rex was slow to bring round. An attach's drain
  (`rexAttach.drain`) is still timed: it starts once the keeper has read the
  mark, so rex holds all the output, and only its delivery on the attach's own
  connection is left.
- **Two stops of one systemd unit are one job; only one of them may listen
  for it.** systemd merges a stop into the one already queued and answers
  with that job's path, and go-systemd keeps a single listener per path, so
  a second `StopUnit` takes the result from the first, which then waits out
  its context. `SystemdRunner.Stop` joins a stop in flight instead; any new
  call that starts a job on a unit something else may also act on goes
  through the same kind of join. A rex run's end (`retireRex`) and a
  caller's stop or delete meet on one scope every time a stop ends a run.
- **A rex data stream lives only as long as the client that opened it.**
  rex cancels a stream ("data provider canceled") when the control client
  that took its ticket leaves the server, or detaches from the block's
  session. A run's transcript stream is therefore opened on a client the
  keeper holds itself (`rexexec.OpenRunData`), never on a ticket from the
  agent's client, which leaves with every agent restart; on the agent's, the
  transcript would stop at the restart, leaving a hole. rex keeps a client
  whose connection merely dropped for about a minute, so a test of this has
  to make the client leave with a close frame (`control.close`).
- **rex refuses a client a second data connection to one block.** Every
  data connection (a keeper's transcript, each attach) is opened on a rex
  client of its own (`rexexec.OpenRunData`, `Runtime.OpenData`). On the
  agent's one client, the first attach works and the second never does.
- **A failed write to rex is a transport error, never an acknowledgement.**
  Return `host.ErrRetry` from `OnFrame`: the client keeps the input and sends
  it again, as over any lost connection. Acknowledging and dropping it loses
  keystrokes, and an `Error` frame stops a resumable client for good. A write
  rex refused (`rexexec.IsRefused`) is the exception: it would be refused
  again, so it is a plain error. A fault of rex's own (a 500) is not a refusal.
- **Only a send is timed short.** A request that cannot be sent holds the
  control connection's write lock, and every other call in the box with it, so
  `control.call` bounds the send by `callTimeout` however long the caller
  waits for the answer.
- **A write rex has been sent is not timed out short.** Waiting for its answer
  is not the send. A timeout leaves
  unknown whether it arrived, and every resend behind a slow rex is queued too,
  so the program reads it many times.
- **What an attach acknowledges must outlive the agent.** A rex run lives
  through an agent restart, and the agent is its resume host: anything a
  client was told arrived, or that resuming needs, goes in the run's kept
  state (`rexRunState`) before the acknowledgement. State held only in memory
  drops a client's buffered input at every restart. Kept state that has fallen
  behind is worse than none, because the host rejects its clients for good, so
  a failed save removes it.
- **What rex does with a terminal's output, a client must not do again.**
  rex answers terminal queries and still sends them on. Every byte an attach
  sends a client, the rendered snapshot and its continuation included, goes
  through `rexexec.QueryFilter`. A query rex starts answering in a new
  release is added there, with a case in its test.
- **An attach opens no second connection for output it already has.** One
  made before the start is fed by the connection `Launch` opened. Opening
  another once the run is recorded drops what the program wrote meanwhile,
  which for a short command is all of it.
- **Nothing that says a client has gone may wait for `host.Attach` to
  return.** `Attach` returns after its reader, and a frame still being applied
  can hold that for minutes: a shim's write to a program that is not reading,
  or a write rex has been sent, which no cancel releases. The attach count,
  the access stamp, the autostop hold and the closed event run from
  `AttachOptions.Ended`; only what `OnFrame` writes into waits for the return.
  A fake `Write` that returns on its context tests the wrong case.
- **A rex run's signal goes to the terminal's foreground group, read from
  the program's `/proc` stat** (`procio.SignalProgram`). The agent does not
  hold the terminal. Signaling the program alone reaches the shell and not
  what it runs.
- **"No output yet" is not "output has gone quiet".** A rex data connection
  says nothing until it is past its snapshot, which for long scrollback takes
  longer than the pause taken for the end of an ended run's output. A wait for
  quiet starts counting only once the connection has got that far.
- **A repaint says every mode off before any on, and says off as well as on.**
  A reattaching client may still hold what the program has since turned off.
  A terminal keeps one mouse tracking mode and one encoding, so turning any of
  them off after another is on turns that one off.
- **Every buffer `QueryFilter` or `apcFilter` holds a program's output in is
  bounded.** A program that never ends a sequence must not grow the agent.
- **Every writer of a run's record (a start, a stop, a relaunch) writes
  over the record as it is, under its lock, never over what it read before
  a slow step.** A rex
  launch runs for up to half a minute (the line-editor wait). A stop in
  that time finds no program, records the end and retires the unit, and the
  launch wrote `running` over it, leaving a program no stop would end; so a
  start records itself only over a record still `starting`, and otherwise
  ends what it made. A stop whose scope stop outlasted the launch wrote its
  earlier read over the recorded run, dropping the block it had to close;
  so a stop re-reads the record before writing. A relaunch onto the shim
  wrote `starting` back after starting its unit, over a stop that landed
  meanwhile, and a stop that a relaunch outlasted marked the new unit's run
  stopped without stopping it; each now yields to, or stops, what the other
  made.
- **A record that is `failed` with no `startedAt` is launched again.**
  `Exec.NeverRan` reads it as a run in which nothing happened, and the boot
  relaunches the primary on it, stopping the unit first. Write that
  combination only when nothing the run was asked to do has run. A failed rex
  launch closes its block before the startup command is typed, so at most a
  login shell ran there. A start whose answer was lost after the
  shim ran the command recorded itself that way, and the retry would have run
  the command twice.
- **Choose between the run and resume commands with `Exec.HasRun`, not
  `NeverRan`.** A relaunch clears `startedAt`, so after a failed relaunch
  `NeverRan` is true for a terminal with a session. The run command would send
  its prompt again.
- **A rex run's startup command failing to be typed never fails the run.**
  The shim fails such a start, but a rex run's start is already recorded by
  then: ending it reads as the program's own end, which powers a primary's
  box down, and can overwrite a stop. Typing is bounded, so a rex that never
  comes back cannot hold the run's end or its terminal's next launch.
- **Whether rex went away is asked of rex, never read from how the program
  exited or from what happened to be seen.** The keeper, once the program
  has exited, asks rex on its own client (`RunData.Answers`): an exit status
  of 129 misses a shell that exits cleanly on the hangup, recording `exited`
  and powering the box down; a data stream's end is not rex's end; and
  anything "not seen yet" is a race a loaded box or a crashed rex loses. A
  rex that does not answer within `rexAnswerWait` reads as gone on purpose:
  a terminal wrongly lost revives, one wrongly exited powers the box down.
  Do not make an unanswered call fall back to `exited`.
- **An end a run's own process wrote is never overwritten by its unit's
  state.** `settled` covers every ended status, `lost` included: a rex run's
  keeper writes `lost` while the run's scope may still stand, and an
  observation that then read the live scope rewrote it as `running`, over a
  dead launcher, or as `exited` once the scope went inactive. `lost` is the
  end of the run's keeper, not of its command: anything that ends a command
  its keeper left (the Supervisor's `endOrphanedCommand`) skips only
  `exited` and `failed`. Skipping every `settled` record left a shim killed
  outright with its command running, and the terminal layer's revive started
  a second one beside it.
- **An observation's write-back yields to any record that moved on since it
  was read** (`supersedes`): a relaunch, an end, or a start recorded since.
  A rex run's start is recorded by the agent after `Adopt` makes the scope
  appear, and that appearance is what wakes the Watcher, so an observation
  of the still-starting record routinely lands after the start; writing it
  back pinned the primary at `starting` with no block, for good.
- **A unit manager is required and complete.** Add behavior to `UnitManager`
  and to every implementation, including the test fakes; run the shared
  contract (`testUnitManagerContract`) against each.

## Where execs start

- **`DefaultWorkdir` is where execs start; `SourceRoot` is the repository.**
  A create may name a directory inside the primary source to start in (ADR
  26-10-15-664 §3), so the two differ. Anything that reads what the
  repository declares (services, tools, `.discobox/skills`) asks
  `SourceRoot`. Read from the start directory, a sandbox started in a
  subdirectory would lose its services.
- **A default workdir must exist when an exec starts.** systemd refuses a unit
  whose `WorkingDirectory` is missing, so a default that is not there fails
  every terminal and shell, not one exec. A start directory can be
  missing: never committed, gitignored, or removed since. It falls back to
  `SourceRoot` (`resolveWorkdir`). A new default must have a fallback that
  always exists.
- A raw secret's value (ADR 26-10-27-840) is read from its file under
  `/run/discobox/raw-secrets` by whatever starts the process, into that
  process's environment and nothing else. A new start path passes
  `RawEnv` through rather than putting the value in `Env`: `Env` is recorded
  in the exec's runtime file and answered by the exec API.
- **Nothing of an exec's environment goes on the shim's command line, in its
  unit's properties, or in the shim's own environment** (#1076). Every user in
  the sandbox reads the first two (`/proc/<pid>/cmdline`, `systemctl show`),
  and the command line is reported outside the sandbox as process telemetry;
  the environment holds sentinels and whatever a caller passed. The shim reads
  it from the exec's runtime record (`--runtime`, owner-only, written by the
  `Manager` before every start) and gives it to the command alone, so the
  command is looked up on the command's PATH (`lookPath`), not the shim's.
- **Nor does an exec's command or startup command** (ADR 26-12-01-209 §4).
  The shim reads both from the same runtime record. A command is whatever a
  caller typed, and one argument over the kernel's 128 KiB cap fails the
  shim's own `execve` with `E2BIG` before it can say why: the start then
  reports only that its socket is missing.
- A new way to start a process goes through `execs.Manager` (or calls its
  `awaitRawSecrets` first). The hold for raw secrets lives there, so a start
  path of its own would launch before the pool has answered for the raw
  secrets the applied document names, and run without them for good.

## Reading the working tree at boot

- **Anything at boot that reads the sandbox's sources goes behind
  `agentRuntime.awaitSources`.** A sandbox's container can be running before
  its client has delivered its source, and so before its working tree exists
  (ADR 0001), so boot code that reads it
  is racing the delivery — and the race is silent, because an empty tree is
  indistinguishable from a repository that declares nothing. That is exactly how
  `.discobox/services` came to start on no sandbox at all: discovery ran ~3
  seconds early, found no directory, returned no error, logged nothing, and
  never looked again.
- **One gate, shared.** Take the field; do not call `sourcesready.Gate` a second
  time. Two constructions of the same wait is how one of them ends up gating
  nothing.
- **A one-shot at boot needs a reason it will not be re-run.** `EnsureStarted`
  runs once. Anything else with that shape has to be either gated or repeated —
  "it will be picked up later" is only true if something looks later.

## Materializing sources

- **Materialize once, then only assert the origin.** A pass that resets, cleans
  or checks out a source carrying `SourceMaterializedMarker` discards the
  sandbox's work. Anything a later pass must repair belongs in
  `ensureOrigin`, which touches only configuration.
- **Never reset a `.git` this agent did not move into place.** One with neither
  marker is the sandbox's own repository or a pool-made checkout; refusing it is
  correct, adopting it is data loss.
- **Nothing half-made at the target, nothing of the target's removed.** A clone
  that can be interrupted lands in the scratch directory; only a whole `.git`
  is renamed in, and a step that writes the target directly reintroduces #30.
  After the rename, write the tracked tree whole (`checkout --force`,
  `restore`) — never `clean`, which deletes what the target held before the
  clone, nested source targets included.
- **A target below home is made as root in a tree the user writes.** Boot's
  `wireSources` and `ensureHomeTarget` create a skills source's target under
  the user's home (ADR 26-11-01-692), and a link the user plants on the way
  can steer where root makes a directory. A machine's `wireMachineSources`,
  and `wireMachineBoot`'s `wireVolumes`, do the same in the data root the
  user writes, at every boot and onto a fresh root too, and `moveIn` renames
  what a path held into a directory there. The autostop wake hand-over
  (`TakeDueWakes`, `Resumed`, `Woken`) renames, as root, out of
  `~/.discobox/wake/` and its `.next/` into `.done/`, and `Woken` on out of
  `.done/` into `.next/` (ADR 26-12-05-903 §3), and a blocked power-down's note
  (`writeBlockedNote`) makes the wake directory and writes into `.next/` as
  root (through an `os.Root`, which still follows a link planted at the wake
  directory itself), every one a path the user can make a link.
  That crosses nothing
  only because boot gives the sandbox user passwordless sudo. A change that
  offers a box without it must make all of them refuse links race-free first
  (`os.Root`, or `openat` with `O_NOFOLLOW` per component). Why: security
  review of ADR 26-11-01-692 found `ensureHomeTarget` checks each component
  before it makes the next, and `wireSources` follows links; the machine's
  wiring replays a link planted on its volume at every boot.
- **A submodule's `.git` file is written last.** `UninitializedSubmodules`
  drops any path whose `.git` exists, so one written before its fetch or
  checkout succeeds turns a failed submodule into one that reads as brought
  in. Fetch and configure through `--git-dir`, write the file, and remove it
  if the checkout fails. Paths and names come from the tree and
  `.gitmodules`, anyone's: write under the checkout only through `os.Root`.
- **The token stays out of the checkout.** No `extraHeader`, no tokenized URL,
  no `-c` carrying it on a command line; git reads it through the helper only.
- **A path test for a route whose path carries a slug comes first** in
  `requiredRequestScope`: the slug is caller-chosen and can spell any test
  after it.

## Boot cost

Boot runs before anything in the sandbox is usable, so work here is latency the
user waits on every single start.

- **Boot never walks `$HOME`; it chowns only what it creates.** The shared
  pool cache and the source trees are mounted *under* home (`~/.cache`,
  `~/go/pkg/mod`, `~/.local/share/pnpm`, the source targets). They are
  unbounded -- ~1.3*10^6 inodes in one user's cache partition -- and already
  have their owners. A device check cannot fence them off: on a Docker pool
  the home volume and every cache volume are binds from one host filesystem
  and share a device, which is how a `st_dev`-bounded walk came to cost
  20-35s of every boot (#234). GNU `chown -R` is the same bug.
- **Decide ownership as a directory is made.** The directories boot invents
  on the way to a mountpoint -- `~/go/pkg` above `~/go/pkg/mod`, the path
  from home to a working root inside it -- go to the user through
  `mkdirAllOwned`, scoped to home so `/home` stays root's. That holds only
  while nothing makes them before boot: the pool sets no container
  `WorkingDir` for exactly this reason (`pool-agent/REVIEW.md`). `applyOwnership`
  speaks for each mountpoint, `seedHome` for the skeleton it copies into an
  empty home and nothing else. Anything new boot writes under home names its
  owner itself; nothing fixes it up later.
- **Removing a repair walk removes every repair it made**, not only the one
  it was written for. The walk this replaced also handed the user content an
  image shipped under home (through an overlayed home, or on a VM guest) and
  any path declared under `%HOME%` without a `uid`. Those now keep the image's
  ownership, which is the image's statement (see `mkdirAllOwned`); a path
  under home the user must write declares `%UID%`/`%GID%`.
- **A mount test of this uses a bind from the same filesystem**, never a
  tmpfs: a tmpfs has its own device, which is the case that was never the
  problem.
- **A data volume's layout is decided once and recorded, never re-judged.**
  (The working root's record is dropped and written again when a boot moves
  carried work in, still as a bind: ADR 26-11-14-302 §2, and the note below.)
  `wireVolume` takes bind or overlay from `decideLayout`, which keeps the
  layout in `/.discobox/data/.layouts`; `useOverlay`'s look at the target is
  only for a volume with no record. Choosing from the target on every boot is
  what made a re-pinned box's home show up as `~/upper` and `~/work`. Never
  convert a volume between layouts by moving files: an upper is a diff over
  the image, not a tree. Never put the record in or beside a volume directory
  — a bind's directory is the target, and a nested volume's is inside its
  parent's. Write it the way `provision/records.go` writes a record (temp
  file synced, renamed, directory synced): boot refuses a record it cannot
  read rather than guess, so an empty one left by a crash fails every boot.
  Text that says how a data volume is wired must name the box's first boot, not
  the image the current container started from. A recreated container can start
  from a different image, and it keeps the recorded layout.
- **A machine's path is bound, never overlaid, and what it held is moved in
  first** (`moveIn`, ADR 26-11-02-023 §2). A machine's declared path (the home,
  `/var/lib/discobox`) can hold content by its first mount, and a bind over
  content not moved hides it. Move an entry at a time
  and record the layout only after the last, so a boot cut short resumes; a
  copy across filesystems goes through names of its own (`finishCopy`),
  never `mv`, whose cut-short copy is a partial entry every later boot
  refuses;
  refuse a name the volume has rather than overwrite it; and keep a layout
  already recorded, a data-volume machine's overlay among them. The working
  root is the one exception (`wireWorkingRoot`, ADR 26-11-14-302 §2): every
  boot moves in what is at it, recorded or not, and sets a clashing name
  aside as `<name>.carried` instead of refusing it, because what the pool
  carries from a removed container reaches it after its first boot and a
  refused name fails the boot over the user's own files. Don't "fix" it back
  to moving once and refusing. Parents go
  first (`sortVolumesByDepth`), so a cache path in the home moves out of the
  home's volume at its own turn; a path that is its volume directory
  already, reached through a parent's bind, moves nothing.
- **No container runtime's state directory is a declared volume**
  (`/var/lib/docker`, `/var/lib/containerd`, `/var/lib/kubelet`,
  `/var/lib/etcd`, `/var/lib/rancher`; ADR 26-11-23-993 §1). A machine's data
  root can be FUSE (an archil machine's is), where the kernel refuses an
  overlayfs upper directory, so every nested `docker run` fails. They stay on
  the box's root: a machine's root disk, or a container's anonymous volume
  from the sandbox base image's `VOLUME`. One list names them,
  `harness.ContainerRuntimeStatePaths`. A box made before keeps an orphaned
  tree and layout record for them under the data root; boot reads a record
  only for a declared volume, so leave that alone rather than reclaiming it.
  An export still leaves it out (`runtimeStateExportExclusions`): undeclared,
  nothing else excludes it, and an export that judges only what is declared
  now carries every tree an older declaration left behind.
- **An older agent's unrecorded paths are adopted once, before anything
  moves; and only a boot or the wiring in place moves.** An agent from before ADR 26-11-02-023
  bound a data volume's cache paths and sources every boot without
  recording a layout. `adoptLegacyLayouts` records each whose volume
  directory is there as bound, and runs only on a volume
  `sandboxconfig.MachineDataWiredFile` names this sandbox on and no agent
  marked adopted (`adoptedFile`). Moving into such a path would merge the
  stale disk under the old bind into the live volume, or refuse a shared
  name and, through the drop-in's `FailureAction=poweroff-force`, power the
  machine off at every boot. Do not key it on the wired line alone: this
  agent writes that line too, and a path a later pin declares would then be
  bound over the machine's content instead of moved in. A non-empty volume
  directory is no signal either: a cut-short move leaves one. Only a
  wiring that moves in (`wireMachine`: a boot's, or `WireInPlace`'s on the
  running machine, ADR 26-11-23-458) marks a volume adopted; the agent's
  start records no layout for a cache path or a source. And `moveIn` runs
  only there: the agent's start (`wireMachineStarted`), where an older pool
  placed no drop-in, moves nothing and records no mounts. The wiring in
  place may move under running services only because none runs on a
  declared path: container-runtime state is no declared volume (ADR
  26-11-23-993), and `machineVolumes` drops it from a bootstrap that still
  names it. Do not let a machine's wiring mount
  `harness.ContainerRuntimeStatePaths`, and do not move in a path that
  holds one already mounted this start (`wireMachineLacking` leaves it to
  the next boot): renaming a mount point fails. Why: both were missed once,
  in the review of #775, and the second and third in the review of #1602.
- **A test of guest-path code hands it slash paths**
  (`filepath.ToSlash(t.TempDir())`, joined with `path`). `boot` splits
  paths with `path`, which finds no directory in a `filepath.Join` result on
  the Windows CI runner, so a test built on `filepath` fails only there.
- **A sandbox path is judged through `pkg/sandboxpath`, never `filepath` and
  never a helper of one package's own.** Containment is
  `sandboxPaths.Within`, which the pool agent shares. `within`
  (`filepath.Rel` and a `"../"` check) reads a guest path by the host's rules:
  on the Windows runner `/srv/code` and `/workspace` are relatives by `..\`,
  so `/workspace` counted as under `/srv/code`. Production code did this
  after the note above warned about tests (#1156's `workingRootDurable`).
- **An overlay's upperdir adopts the target's identity before
  `applyOwnership`, never after.** overlayfs presents the upperdir's owner and
  mode as the merged root's, so `wireVolume` runs `adoptDirIdentity` (setgid
  included) before mounting. Then `applyOwnership` applies only what the path
  declares (ADR 0107 §3). Reverse the order and a declared uid/gid/mode is
  overwritten. Drop the adopt and every overlayed path shows up as root:root
  0755, which refuses writes at its top level only.
- **Ownership has one owner per path.** If the pool agent already owns a tree,
  boot must not assert it again. Both sides asserting produced two full walks of
  the same inodes, in opposite directions, on every start.

- **A scan the store runs at open over a table with no retention is stamped
  in `agent_state`.** The agent opens its store on every boot and wake, and
  `harness_hook_logs` only grows. `backfillCanonicalHookEvents`,
  `purgeDeletedExecRecords` and `rewriteTimesUTC` each run until their stamp is
  written, then cost one indexed read. A stamp means a row an older agent
  writes after it, on a rollback, is not reached; say so where the stamp is
  set, as `rewriteTimesUTC` does.
- **Opening a migrated store takes no write lock.** Every exec's shim and rex
  launcher opens the store before the exec can start. A shim that waits for the
  lock exits after SQLite's 5 s `busy_timeout` without binding its socket
  (#2672). Read a migration's stamp outside a transaction, because the write
  pool's transactions take the lock when they begin.
  `TestOpenMigratedStoreDoesNotWaitForTheWriteLock` covers every step of `Open`.

## Personalities

- **Every package init the agent links is paid by every `runc` and `docker`
  call.** Those are personalities of this binary (`cmd/discobox-sandbox-agent`),
  and a nested container start runs `runc` four times. A dependency that builds
  a table in `init` multiplies: `go-runewidth` before v0.0.31 cost 21ms of a
  ~40ms call. Check a new dependency with
  `GODEBUG=inittrace=1 /opt/discobox/bin/runc --version`.
- **A personality is a `personalities` entry and a link a feature lays**,
  core's `link-agent.sh` or docker's `link-personalities.sh`; a test holds the
  two together. A link with no entry starts the agent's server under that
  name.
- **A file the image installs is a step of the feature it belongs to**
  (`features/<name>/provision.yaml`), never a Dockerfile `COPY` or `RUN`: the
  Dockerfile copies feature directories in and provisions them. A new
  directory under `features` is copied and provisioned in its own layer, after
  what it requires, and copied into the platform bundle under `/features/`
  from the same source: into `platform-features`, which every OS's entry is
  built FROM, or into an OS's own `platform-<os>` stage for a feature only
  that OS has (the desktop and nested Docker are `platform-linux`'s).
  `provision/platform_tree_test.go` replays each OS's copies, holds its list
  to the features less what that OS declares absent, and fails otherwise; a
  feature a shared one requires must therefore be shared too. A script a step runs is committed executable, and is
  idempotent: a step is applied again whenever its digest changes, which on a
  booted box is with its volumes wired over what it installed — a script
  that rebuilds a tree a volume now holds (`/nix`, Homebrew's prefix) must
  refuse or touch only what it wrote.
- **A `run` step names in `inputs` every file of its feature its script
  reads**, or editing one changes nothing on a box that has the step
  recorded. A pinned release file of a third-party tool, with a known
  sha256, is a `download` step (`unpack` for an archive) rather than a
  script's own curl: the step checks the sha256 and puts the file or tree in
  place whole, where a script's fetch does neither unless it says so. An
  unpinned installer (go, uv, bun, rustup) stays a `run` script.
- **Anything recorded in an exec that names this binary uses its stable
  path** (`stableAgentPath` in `server`): `agentlayer.AgentPath` wherever
  the box runs its agent from the bundle store, never `os.Executable()`
  there. An exec record outlives the box's stop and is run again by its
  relaunch, and `os.Executable` resolves to the agent's layer under the
  store, which is swept once a new agent is pinned: a monitor's runner
  recorded that way exits 127 at every relaunch after an upgrade, and
  nothing says so. Only where there is no store — no layers to sweep — is
  the executable's own path the stable one.
- **A file shared between processes by renaming it into place goes through
  `sharedfile.Retry`**, never a retry of its own. On Windows a handle another
  process holds refuses an open, a rename or a remove for a moment, and only
  that — `ERROR_SHARING_VIOLATION`, `ERROR_ACCESS_DENIED` — is waited out; a
  loop retrying every error reports a full disk as a busy file. The exec
  runtime records and the monitors' queue each had their own once, and the
  primary's prompt file (`terminal/prompt.go`) was first written without
  one: any file a harness or another process may hold open while the agent
  replaces it counts, not only the ones that look like records. Tests too: a
  read on a rename's notification can land before `MoveFileEx` lets go of
  the file, the likely way a watch test lost a notification
  (#2297). Both sides, every time: giving a reader the retry
  does not spare its writer, which is refused while the reader holds the
  file (the intake's replacements of the secrets files were, once
  `secretswatch` read them through it, #2369), and the reverse. A read goes
  through `sharedfile.ReadFile`.
- **An in-box command that prints text a third party wrote escapes its
  control characters**, as `cli/REVIEW.md` requires of text a discobox wrote.
  A monitor's events carry issue titles, comments and fetched pages verbatim,
  and `discobox-monitor pop`, `read`, `status` and `logs` print them into a
  terminal the console relays: an unescaped OSC 52 reaches the user's
  clipboard, an OSC 7501 fakes the terminal's status. A monitor declaration
  is third-party text too — a repository's or a skills source's author's — so
  `list`, `show` and `enable`'s output escape its id, name, description,
  path and problem, and `discobox-monitor` escapes every error where it
  prints it, so a path a third party named cannot slip through an error made
  far from the CLI. `--json` output needs nothing;
  `encoding/json` escapes them.
- **Each batch `discobox-monitor pop` takes reaches `os.Stdout` before it
  waits for the next; nothing holds output past the batch.** The batch's
  own tabwriter, flushed at its end, is fine; a buffer over `os.Stdout` is
  not. A popped event is off the queue before it is printed, and nothing
  re-delivers it, so a `pop --follow` killed (the Monitor tool's expiry)
  while an event sat in a buffer loses it. The unit test pins only
  `monitorPop`'s writer, not the command's handoff of `os.Stdout`, so check
  any change to how the command builds its output. #2075 lost events this
  way, in a `grep` piped after it.
- **A monitor's runner removes its enabled file only if the file still holds
  what that run acted on** (`finishIf`). `enable --update` rewrites the file
  under a running instance, so a run that started with the old options and
  ends with a final event must not remove the file the update wrote. The
  CLI's `enable --update` and `disable` record the user's intent and write
  without such a check.
- **A directory named `build` is ignored by the root `.gitignore`**; the
  `build` feature is kept by a negation there. A feature or test directory
  of that name elsewhere needs one too, or a clean checkout lacks it while
  the author's tree builds.

## Terminal waits

- **A wait's "last input" is the input route's stamp (`sentAt`), never
  `inputAt`.** An attach's frames carry what the person's own terminal sends
  unasked — focus-in/out reports, answers to the program's queries — beside
  their keys, and the shim cannot tell them apart. Counting from `inputAt`, a
  focus report landing after the agent's report put the point past it, and a
  wait with no limit hung (ADR 26-11-04-204 §4, amended for this). `inputAt`
  stays what quiet measures: any byte in is activity.
- **A program-status wait matches only a report after the point it counts
  from.** The effective status is sticky — an `idle` from before the input is
  still the status after it — so matching the status without `ReportedAt`
  ends a `finished` wait at once on the previous turn.
- **A derived status's `reportedAt` is when that state began, not when an
  input to it last changed.** A clock that moves for unrelated reasons ends a
  wait again on a state that held before its point: `inputAt` did, with focus
  reports, and the meta file's modification time would, with any edit of a
  box's name or a tag's value, so a waiting tag's time is the file's
  modification time when `meta.File` first read the tag, kept until the tag
  goes or changes kind — never the time of the read, which is a poll later
  (ADR 26-12-04-064 §2).
- **A value added to a response's enum fails every older generated client.**
  An ogen client validates what it decodes, so a kind it does not know fails
  the call instead of reading as none. `PrimaryPosted`'s lenience covers only
  what is read through a local struct (the posted sessions), not a route
  decoded through the generated types such as a terminal wait: answer an
  added value only to a request that named it (ADR 26-12-04-064 §3).
- **Exit ends every wait, on every path, and only an exit does.** A
  terminal whose program has exited never goes quiet, reports or runs a hook
  again, so the shim answers exit ahead of quiet, every wait asks the shim
  (hook-only ones too), and the agent answers exit once the shim is gone,
  the `fromLastInput` screen read included (`programExited`). A path that
  skips any of those leaves a wait spinning on a dead terminal (#1547). A
  missing socket is not an exit by itself: a terminal not up yet has none
  either, and a primary lost with an earlier boot is revived in place, so
  only an exited or failed status answers exit (`liveSocket`).
- **What a rex run's live state held outlives it for its ended screen.**
  The `fromLastInput` wait reads the screen's `SentAt` to choose its point,
  and an ended run's screen is read through the block's linger. A screen
  served without the input time a shim's would have counts from the run's
  start, and the wait answers a hook from a turn before the last input. So
  `CloseBlock` keeps the title, output and input times (`retiredRun`), and a
  run the agent holds nothing of is refused its ended screen, not served
  without them. Change what `Manager.Screen` returns for an ended exec and
  the wait route's point changes with it.
- **A rex wait ends on the run's end however the agent hears it, and a lost
  run's never as an exit.** Anything that forgets a rex run's live state
  (`Run.close`, from `CloseBlock`) ends the waits on it, since the
  keeper's last watch line can be lost; and a wait whose run ended lost is
  refused as lost (`awaitRex`), as a shim's lost meanwhile fails. A review
  found a rex wait outliving its run's end twice.
- **A kept rex run is two units, its scope and its keeper.** End it with
  `Manager.stopRun` and read its state with `observedUnit`, never
  `units.Stop` or `Status` of `unitName(exec)` alone, except where the keeper
  is meant to outlive the scope and record the exit.
- **The run user owns the rex socket's directory, so whatever rex says is the
  run user speaking.** Take a caller's PID from `SO_PEERCRED` and who it
  runs as from `/proc`. A root process that opens a path under
  `/proc/<pid>` of a run-user process checks what it opened before it writes:
  the keeper once opened any file the program had put on fd 0.
- **Every hold that waits on rex or its feature ends within a bound.** A
  stalled rex install, a unit that never starts, and a hung rex after an agent
  restart each left every start on the box waiting for good. A new way to
  wait on either gets its own timer, with a `synctest` case
  (`rexexec/bounds_test.go`). The one unbounded wait under the hold is
  `Prepare`'s, on the box being ready, which every terminal start waits on
  anyway.
- **A kept run's end is classified the way its parent would have read it.**
  The keeper is not the program's parent, so rex's report is all it has:
  a non-zero exit or a signal is `failed` with rex's error text
  (`exit status 7`), as a shim records one, and only a clean exit is
  `exited`. Keeping the code and dropping the text made `exit 7` read as
  `exited`, which the `ci:rex` `rexlive` suite caught as root.
- **A restored shell that fails after it was confirmed is a failed start.**
  Whoever records it (`failTakeover`, the keeper's exit 119) clears
  `StartedAt` and `PID`: a failed run that had started reads as the primary
  exiting, and the idle stop powers the box off. The keeper's last watch line
  says it was a takeover, and the agent revives the terminal
  (`Manager.TakeoverFailed`).
- **A run is not taken up before it has started.** `track` dials the run's
  launcher socket, and nothing listening there is recorded as the program's
  exit for good. A shell being taken back has its block ID in the record before
  its keeper listens, so a read of the record must wait for `StartedAt`, as
  `rexTerminal` and `rexLive` do.
- **A block passes from one claim to the next with no gap.** The sweep runs
  every few seconds and kills what no claim holds. A launch keeps its claim
  until the run's record holds the block (`Launched.Recorded`).
- **A takeover that is refused is not one that failed.** A refusal
  (`rexexec.ErrNotRestorable`) means the run was stopped or relaunched: only
  the restored block goes. Treating it as a failure revived a terminal the
  user had stopped.

## The watch

- **`ExecSignal` is closed only by a change to what is stored.**
  `ObserveExec` compares the observation with the stored row
  (`sameExecState`) before it signals, because every `Manager.List`
  observes each exec again: an unconditional signal wakes the watch into
  the listing that signals it, a listing every 250 ms for as long as anyone
  watches. A field added to `ExecState` is added to the comparison, or a
  change to it alone is neither sent nor stored.

- **The watch's live tick reads, never records.** `Manager.Live` asks a
  shim's status socket or the rex run's state and nothing else: no
  systemd query, no observation, no runtime file written. Reading through
  `List` or `Get` on the tick would write SQLite and ask D-Bus for every
  exec twice a second per watcher. The tick is the watch's own, so no
  watcher is no tick.
- **The watch compares what it sends by its encoding, so the encoding is
  canonical.** `watchedExec` re-encodes the generated JSON with
  `encoding/json`, which sorts keys: the generated encoder writes `env` and
  `metadata` in Go's map order, and a list compared by those bytes differed
  on every tick and was sent twice a second unchanged. Its tests had execs
  with no env. A watch test's exec carries maps.

## Listing cost

- **A listing costs what runs, never the box's history.** An observation
  that matches the stored row writes nothing, a settled durable record is
  listed as it is, and the store reads `exec_records` and `exec_states`
  from its in-memory copy. A box with 1,500 execs once spent more than 5 s
  in one status poll, a write transaction per exec, and stayed degraded
  with a 22 GB WAL (#2650). A change that writes, scans a table, or starts
  a goroutine per exec on `List` or `Get` brings that back.
- **The store's copy of the exec tables is current only because every
  write goes through the store's own methods.** A new writer of
  `exec_records` or `exec_states`, in this process or another, updates the
  copy too, or reads go stale.
- **An exec something can run again under its ID is named in `keepExec`**
  (`server`). The prune deletes every other exec 14 days after it ends. A new
  layer that finds its exec by metadata and relaunches it, as services and
  monitors do, adds its key there, or its exec disappears.
- **What an exec holds outside its record and files is let go of in
  `Manager.release`.** `Delete` and the prune both remove an exec through
  `release` and `discard`. A new unit, row or block that a run holds goes in
  `release`, or one of the two leaves it behind. The prune once kept a kept
  rex run's keeper and its `rex_runs` row after `Delete` learned to remove
  them, and nothing failed. The hold a unit's start takes is not let go of
  there: `Manager.Start` and the reconcile give it back through
  `UnitManager.Release` once the run answers or its failure is recorded.
- **Status polls share one computation.** `GetSandboxAgentStatus` runs
  through `sharedrun.Group` (`github.com/discobox-ai/x/pkg/sharedrun`): one
  computation at a time, shared by the polls that overlap it and canceled
  when they have all gone. Work it does takes the computation's context,
  never `context.Background()`, so an abandoned poll stops. The computation
  runs on a goroutine of its own, so a panic in it comes back as a
  `*sharedrun.PanicError`, which the handler logs with its stack; nothing
  else would.
- **A refresh whose context has ended records nothing.** `List` and `Get`
  take the caller's context, and a status poll gives up at its deadline.
  The unit's answer replaces the command's PID and start time with the
  shim's, and only the shim's answer restores them. A refresh that went on
  to write after the shim probe failed on a canceled context put the
  shim's PID in the runtime file, where `endOrphanedCommand` looks for the
  command's (#2658's review). A new write on the refresh path checks
  `ctx.Err()` before it takes the record lock.
- **An observation that changes nothing takes no write lock.**
  `ObserveExec` compares with the in-memory copy before it takes
  `execWriteMu`, which other writes hold across their SQL. Every listing
  observes every exec that has a runtime file, so a listing that waited on
  that mutex waited on whichever write was stalled on SQLite.

## Platform observation

- **Ports, resource counters and power-off go through their seam**
  (`ports.Scanner`, `resources.Sampler`, `autostop`'s `platformPowerOff`). A
  new `/proc`, cgroup or `systemctl` read outside the Linux implementation is
  a Linux-only answer that breaks on darwin without failing a Linux test.
- **Keep the tagged files to the system calls.** Parse what a platform's tool
  prints in an untagged file, so the parser is tested in every CI lane rather
  than only on a Mac.
- **A `sock_diag` field is read in its own byte order, and the comparison
  test is what proves it.** In `inet_diag_msg` the port and address are
  network order and uid and inode are host order; `x/sys/unix` has no struct,
  so the offsets are ours. A change to `parseInetDiagMsg` or the request keeps
  `TestSockDiagListsWhatProcfsLists` passing on a kernel with both. Only a
  refusal (`errSockDiagUnsupported`) turns `sock_diag` off for good; any other
  error falls back for one scan, so a transient `EAGAIN` does not put a host
  back on the costly read for the agent's life.
- **A path compared with one whose links are resolved is resolved too.**
  On macOS `/var` is `/private/var`, and every test's temporary directory is
  under it, so `filepath.EvalSymlinks` of a file there no longer starts with
  the root it was named under. `provision`'s adoption check read every copy
  as outside the box until it resolved the root as well; only the darwin lane
  saw it. Prove such a check on Linux with a root reached through a link
  (`adopt_linkedroot_test.go`). It has happened three times: the adoption
  check, the boot test's bootstrap, and the drop's no-link walk.
- **A test puts a unix socket in `shorttmp.Dir(t)`, never `t.TempDir()`.**
  macOS rejects a socket path of 104 bytes or more, and `t.TempDir()` there is
  long enough with a descriptive test name to pass that limit. Linux CI does
  not catch it, because the Linux path is shorter.
- **A test that names a uid, a home or another account is Linux's.** Off
  Linux, `runuser` resolves the sandbox's one account by name and refuses a
  manifest naming a uid, a group or a home (`resolveOneAccount`): skip such a
  test with `skipWithoutPOSIXIDs`, and give a darwin bootstrap the account's
  name and nothing more.
- **A root step that runs again after the agent drops to the account reads
  and changes nothing the account owns.** launchd starts the agent as root
  at every restart, and the account can end it whenever it likes. So the
  launch daemon's root steps make only directories whose parents are root's
  and remove files by name; the drop reads only a bootstrap that is root's
  alone (`bootstrapIsRoots`) and hands over directories alone (`handOver`),
  never a tree walked, which a hard link the account made would turn onto a
  root file; a file it does hand over has one name and is in a directory
  root alone holds while it does, since in one the account holds the account
  can remove a second name between root's check and its change. On macOS
  the mode does not say who may write a directory: an ACL survives a change
  of owner or mode, so a directory the account once held is cleared of one
  (`clearACL`, `chmod -N`) before its mode is believed. Its walk
  follows a link only where root alone can have made it (`rootsLink`):
  refusing every link
  fails on macOS, where `/etc`, `/var` and the template's `/run` are links,
  and following any reopens the attack. Anything under a handed-over
  directory the agent makes after it drops.
- **Who the agent is, it reads from its uid each time, never from
  `os/user.Current`.** That caches its first answer for the life of the
  process, and the agent asks before it drops (`boot.Provision`) and after:
  a macOS guest's dropped agent read itself as root, refused its own
  account, and looped. CI's boot test runs as the account and never drops,
  so `TestTheImageAccountFollowsAChangeOfUID` is what holds it.

## Idle stop

- **Every client connection this process serves must hold `autostop`** —
  exec attach, one-shot attach, `tcp/attach` and `udp/attach` today — for as
  long as the client is connected. A files API write holds it too; a files
  API read does not, since a hold's release is activity and reading is never
  activity (below): an editor listing a discobox must not keep it up. The shims' attacher counts are not enough: a tunnel has
  no shim at all, and a shim's record of access ends with its exec, so a client
  that just finished a long command would count for nothing. Forgetting is
  silent until the sandbox powers off under someone (ADR 0108 §2).
- **Report idle, sleep and wake only once the pool has handed the power
  over** (`ControlPlanePower`). Before that the sandbox powers itself off, and
  a status reporting `idle` to a server that does not act on it describes a
  stop that is not coming; `controlPlanePower: true` is the one field always
  reported, because it is how the pool knows it may hand the power over
  (ADR 26-10-16-337 §8).
- **A boot hands its due wakes over once, and a replaced container loses
  them.** The pool replacing the container right after the wake's boot (an
  upgrade, a changed project configuration) kills the harness that took them,
  and the next boot finds nothing due (ADR 26-10-16-337, Consequences). A
  change that makes replacement after boot more common makes this worse.
- **A time another component starts the sandbox at must not be earlier than
  the one the sandbox compares it to.** `Confirm` rounds its wake up to the whole
  second, the precision every hop to the control plane keeps; a body
  `date-time` is truncated to whole seconds by ogen, and a start a fraction
  before a wake file's mtime leaves that wake pending, so the next
  confirmation hands it over as due and the next sleep is undone at once.
  Neither end's tests see it: check any new time the pool or control plane
  acts on against the nanosecond comparison it meets back here, and compare
  a wake file against a time the control plane sent at whole-second
  precision (`startDueBy`), never by `After` on the raw mtime: the first cut
  of ADR 26-12-05-903's `Resumed`/`Woken` did, and set aside only
  `--at HH:MM` wakes. Due-ness is also judged on two clocks (the control
  plane's when it starts, the sandbox's when it sets wakes aside): a start
  made for a wake names it (`wakeAt`, ADR 26-12-05-903), and the sandbox
  sets aside what is due by it, so a change to one hop's timing says what
  skew it tolerates.
- **A confirmed sleep consumes its requests before anything powers down.** A
  frozen sandbox keeps `/run`, and an unconsumed request would put it straight
  back to sleep when it resumes.
- **A thaw is a start for the idle clock.** `Resumed` records activity as the
  agent's own start does for a boot: the wall clock runs on while the cgroup is
  frozen, so a sandbox frozen past its idle timeout is otherwise reported idle
  and stopped within a poll of thawing, losing the memory the freeze kept
  (ADR 26-10-16-420 §4).
- **Reading is never activity.** A status poll, a listing, a title re-sent
  unchanged: none of them may move the idle clock. The pool agent polls every
  sandbox's status every 15 seconds and holds a wait on its ports open
  around the clock (ADR 26-11-03-815), so anything a read counts as activity
  keeps every sandbox up forever.
- **Add a field or enum value to the git status only with its cost named.**
  `SandboxAgentGitSourceStatus` is strict (`additionalProperties: false`, ADR
  0118), and CLIs from before the summary listing decoded it with that type
  and treat a failure as no report: every such CLI shows that box's git
  columns as `-`, with no error — `explainUndecodable` never runs, so nobody
  is told to upgrade. Name that skew in the change's ADR or `DESIGN.md` and
  weigh it while those CLIs are in use (`uninitializedSubmodules` did, in ADR
  26-12-01-215 §6). The server's summary listing and current CLIs read it
  through `pkg/agentsummary`, which tolerates a new field.
- **A status read never takes a git lock.** Every git command `agentstatus`
  runs goes through `gitCommand`, which passes `--no-optional-locks`. The poll
  is SIGKILLed at its deadline, and a killed `git status` leaves
  `.git/index.lock` behind, failing the harness's next commit with "File
  exists". A git command built with `exec.Command` directly loses that, and
  the `WaitDelay` `gitCommand` sets: a child git or filter holds the output
  pipes open past the kill, so without it the poll outlasts its deadline.
- **The status wait holds only on the current version.** `GET .../status/wait`
  answers at once unless the caller named the version it has now — one
  opaque token joining provisioning's signal and the out-of-memory kills'
  (`statuswait.Wait`, ADR 26-11-11-560 §6, ADR 26-12-01-242 §3). Only what the
  pool reports moves it, so neither a harness change (ADR 26-12-18-506 §1) nor a
  port (ADR 26-12-31-025 §6) does. The hold is the agent's (`statuswait.Hold`),
  never a parameter. A change to either must move the version, and a check that
  changed nothing must not, or the pool polls the whole status for nothing.
- **Moving the version is not free.** Each move the pool sees is a status
  computation here (git status for every source) and may be a control-plane
  write. The pool's wake spacing for each sandbox bounds them. Weigh a change
  that makes the version move more often, such as a finer progress step, against
  that cost.
- **Output is not activity; a changed screen is.** `screenBuffer.sumText`
  hashes cell content only. Adding styles, the cursor, the scrollback (filled
  on every `CSI 2J`), or raw byte counts to it makes a self-drawn blinking
  cursor or an idle TUI's redraw hold the sandbox up forever. So does
  comparing on a write rather than when a burst ends: a frame split across PTY
  reads is a different screen part-way through. A burst settled by a
  `/status` read is dated to its last write, never to the read (ADR 0124).
- **A live reported status replaces the screen, and only `working` is
  activity.** For an exec whose program reports `working`, `blocked` or
  `idle` over OSC 7501, `autostop` reads that status instead of its screen
  changes: a blocked agent animating a prompt is still a box waiting on a
  person, and counting its screen holds the sandbox up for nobody (ADR
  26-10-16-424 §4). A `done` or `error` record does not replace the screen:
  it is a result the shim keeps after the program that reported it is gone,
  so whatever runs in that terminal next — a build started from the shell —
  reports nothing, and gating on any record would power the box off under
  it. Dropping a record is not activity either.
- **The OSC 7501 probe is answered whatever is attached, in query order.**
  The reply goes into the emulator's response pipe (`SendText` from the
  handler) so it reaches the program before the DA1 answer that follows it —
  Claude Code reads DA1 arriving first as "unsupported" and never reports —
  and `pumpScreenResponses` lets it through while a client is attached, when
  it drops the emulator's other answers, by matching the chunk to
  `programstatus.ReplySequence`. That match holds only while each read of the
  pipe returns exactly one write: a pump that buffers, coalesces, or reads
  less than a whole reply drops it while attached. A second path for the
  reply (a channel beside the pipe) reorders it against DA1.

## The discobox-review skill

- **Every path through the skill that changes the tree ends by writing a new
  review card or clearing the one signed `card`.** discobox-review does not
  carry a card's places when the tree moves (discobox-ai/review ADR
  26-10-21-407, Deferred): the window marks whatever hunks now sit at the old
  line numbers as the core, without saying so. A run that stops at the round
  cap or on a question has edited the tree since an earlier run's card, and is
  exactly when the user is handed the change to judge.

## Routes told by their path

- To match a route to its scope, normalize the path the way ogen's
  `uri.NormalizeEscapedPath` does, and keep encoded slashes encoded. A
  comparison of raw escaped literals misses a route spelled with an escaped
  letter, which ogen still dispatches to that route. The same applies to
  every route whose scope is chosen by its whole path (`routedPath`). The
  autostop and cache-clear routes were matched on the raw escaped path, so
  `cache/%63lear` reached the handler with no scope required at all. When
  changing these scopes, exercise the authenticator and the generated router
  together. Tests of the helper alone cannot detect a disagreement between
  the two.

## Harness credential documents

- **A delivered login wins over the box's, and nothing else is touched**
  (ADR 26-12-23-117). Only a sentinel the box has now makes a login
  delivered. A change that reads a file in the home to decide what is
  delivered puts an unbound login back. A change that removes anything but a
  delivered entry, a declared competing field, or an entry holding only
  earlier sentinels destroys a login the person made for a provider Discobox
  delivers nothing for.
- **A link inside the home, on a credential document's path, is the box's own
  arrangement.** Follow it, an absolute one included, through `resolveInHome`. `os.Root` alone refuses
  every absolute target, so a home with `~/.claude` linked into its own
  dotfiles directory would stop launching terminals.
- **Nothing a restore reads may be logged or put on a command line.** A
  credential file, or a CLI's export, can hold a real token.
- **The sentinel history belongs to the agent, never to the run user.** The
  history lives beside the agent's database (`config.SentinelHistoryPath`),
  never under the home. If the user could add a value to the history, the
  restore loop would remove the login that holds that value. The
  `harness-sentinels.json` that the agent publishes in the home is the
  launchers' copy, and nothing in the agent reads it back.
- **`harness-capture.lock` keeps its path.** Every bundle's launcher takes
  the lock at that path, an older bundle's launcher too. The agent takes the
  lock around both the install and the restore, and holds none while the
  bundle's restore command runs, which takes it itself. A new writer of a
  credential file in the home must take the lock too.

## fsnotify watchers

- **Never call an fsnotify watcher's `Add` or `Remove` on the goroutine that
  drains its `Events` and `Errors`.** fsnotify's Windows backend handles
  `Add` and `Remove` on the same thread that sends those events. `Errors` is
  unbuffered, and a `Remove` sends while the backend handles it. The
  draining loop then waits for the `Remove` to return, the thread waits for
  its send to be received, and the watch stops for good.
  Linux's inotify can't hit it, so only the `windows` job shows it, as a
  flake (#1303).
- **Drop fsnotify watches by path only for a directory renamed away.** A
  removed directory's watches go with it in every backend, and `Remove`
  resolves a path to whatever directory is there now: handling a late
  `Remove` event that way after the directory was recreated drops the
  replacement's watches (#1810).

## Clearing caches

- `boot.ClearCaches` empties declared cache paths, and a data volume may be
  declared inside one: `/nix` is a cache whose profiles, gcroots and daemon
  socket are data. Keep every non-cache volume path, and what leads to it,
  when emptying a cache. Why: the Docker clear empties `/.discobox/cache`,
  where no data lives, so a machine's clear is the first to walk a cache that
  holds data.

## Bridge configs

- A bridge config (`bridge.json` and its siblings in the proxy material
  directory) is rendered and decoded as `proxy/bridge.File`, and a reader
  dials the pool through `File.Dial`, whose `bridge.DialConfig` it holds
  whole — the forwarder's `bridge.Config.Pool`, the DNS stub's
  `dnsstub.Config.Pool` — never a struct of its own, nor the dial's fields
  copied out one by one. Why: four
  hand-written copies once each had to learn `address`, and a reader that
  missed it would decode the file without error and dial
  `discobox-pool-proxy`, which nothing on a machine resolves — a bridge that
  fails on machine pools alone.

- **Pending sleep gates both sleep and idle power-down.** Recheck minimum grace,
  effective primary OSC 7501 working, and status-read failure at confirmation
  and on the local fallback. Preserve request timestamps across restart; only
  the two-minute ceiling bypasses working/read failure. Display-oriented exec
  lists can hide shim errors, so use the error-preserving status read for this
  decision (ADR 26-11-04-746).

- **Only the primary's shell ending is an exit.** The harness ending leaves
  the shell running and must not power anything down; a primary that never
  ran a shell (no `StartedAt`, `lost`) or whose run belongs to an earlier boot
  (not `execs.Exec.CurrentBoot`) must not either, or a broken launch or the
  boot's own revive would stop the box at every start. Confirm `exit` fresh
  and against nothing else: clients, leases and a sleep's grace do not hold
  it (ADR 26-11-16-372).

- Bound the entire shim status exchange, not only the dial. An accepting but
  unresponsive shim must fail status reads so sleep can reach its ceiling.

- **A primary read can precede its record and its shim.** Provision readiness
  precedes source waiting and first record creation; that record precedes
  installation and shim launch. Return preparation guidance in both windows,
  keeping concrete unknown IDs as 404 and real ended sessions as ended.

- Cancel an in-flight files upload by closing the helper's framed stdin before
  a bounded kill fallback. Killing it immediately skips the atomic writer's
  cleanup defers and leaves temporary siblings after child access is revoked.

- Source pre-harness execution tests use Linux executables and must skip other
  platforms. The shared command still compiles everywhere; Windows CI runs
  the whole module test suite and cannot execute a POSIX shebang fixture.

- Recognize a registered login-shell harness by its empty command, not its ID.
  Registration assigns a generated config ID; only the no-harness fallback
  uses the literal `shell`. Keep its startup argv empty, including after a
  pre-harness gate, or it nests a second shell and can consume prompts.

- Daemon prerequisites select configuration without the full feature planner:
  adoption probes can execute managed commands and wait on feature completion,
  while off-feature profile pruning is outside a configuration-only entry point.
  Preserve snapshot flags in the boot-local plan even though step digests exclude
  them. A pre-core wrapper link targets the placed agent, never a link core has
  yet to install.

- A failed daemon prerequisite can exhaust a socket's trigger limit. A later
  successful feature application checks that the socket is listening and reopens
  it when needed, even when its persisted setup step digest still matches.

- A test synchronizing on a program report passes a `Since` captured before
  triggering that report. A wait with no boundary starts counting at the call
  and can miss output already consumed; fixed sleeps race delayed output too.

- A successful TLS handshake is not an application reply for the port probe's
  silent retry. Count decrypted reply bytes after it succeeds; failed-handshake
  bytes (including alerts) still rule out silence. Otherwise a TLS dev server
  whose handler is not ready stays `tcp` for its socket's lifetime.

- Homebrew recovery repairs shared prefix metadata before invoking brew, including
  persisted locks and kegs with an obsolete group ID. Change only mismatched
  metadata so healthy kegs stay in an overlay's lower layer. Preserve owners,
  never follow symlinks, and exclude formula service data under `var` except
  `var/homebrew`: a database can require private ownership and modes.

## Provider resolver takeover

- After yielding `resolv.conf` to its provider, keep observing and persisting
  provider DNS changes. Bridges continue using the saved resolver independently
  of the stub; stopping that watcher strands them after a DHCP renewal.

## Feature apt keys

- A feature never trusts an apt key fetched beside the packages it signs: it
  ships its own copy (`features/core/git-core-ppa.asc`,
  `features/cli/githubcli-archive-keyring.asc`,
  `features/node/nodesource-repo.gpg.key`), and never runs a vendor's setup
  script that fetches one (`curl … | bash`). The GitHub CLI copy holds the same
  keys as the sandbox base image's `GH_APT_KEY_FINGERPRINTS`, and NodeSource's
  the key its `NODESOURCE_APT_KEY_FINGERPRINT` pins; a change to one moves the
  other. Why: #1168 pinned the image's key while this feature still downloaded
  it unchecked.

## File watches

- **Whatever serves a file the intake delivers from memory is re-read by the
  intake before readiness is published** (`Config.ReloadSecrets`). The first
  harness launch starts the moment the marker appears, before a watch or a
  poll of the delivered file has run (#2885).
- **An fsnotify watcher's `Errors` is read wherever its `Events` is.**
  fsnotify creates `Errors` unbuffered and sends events and errors from one
  reader, so one error left unread (an inotify overflow) holds back every
  later event until `Close`, and the watch quietly falls back to its resync
  ticker. Treat an error as a wake: look again. `monitors.Queue.Wait` and
  `monitors.Reconciler.Run` both missed it; `execs/watch.go` reads it.

## The kernel log

- **In a container, `/dev/kmsg` is not the box's: any line in it may have
  been written, or caused, by another box.** It is the pool VM's (or the
  Docker host's) log, every box's root can write to it, and another box can
  name a cgroup of its own after this box's exec unit (`oomwatch`). Take only
  facility-0 records, which userspace cannot write, and attribute a line only
  with a fact the kernel keeps in this box's own cgroup tree, as a unit's
  `oom_kill` rising with it; never on what the line's text names alone (ADR
  26-12-01-242 §2).
- **Never compare a `/dev/kmsg` timestamp with `/proc` times.** The log's
  clock stops while the host is suspended and `/proc/<pid>/stat`'s start time
  does not, so a box on a laptop that has slept reads every line as older
  than itself. Read the log from where it stands (`Seek` to its end) instead
  of filtering its backlog by time.

- **Never let the box's SSH config decide whether the pool spends a key.**
  `-J`/`ProxyJump`, a `ProxyCommand` from the user's own config or `-o`,
  and an alias's `HostName` each change where the stream goes, a nested
  container included, before or around `ssh-proxy.conf`. Three rounds of
  scoping a proof there (a `Match exec`, `%j`) each left a relay. The proof
  is the SOCKS credential `discobox-ssh-proxy` presents on its own connect;
  never put it, or anything else the pool trusts, in the SSH stream (ADR
  26-12-12-398 §5).
- **Send the SOCKS credential only over the egress bridge's SSH socket**
  (`sandboxconfig.SSHEgressSocket`), never to `127.0.0.1:17008` or any
  other TCP address. A nested container started with `--network host`
  shares the box's loopback, and with Docker's default `CAP_NET_RAW` it can
  capture a fixed credential there and replay it for as long as the box
  lives; a Unix socket in a directory only the box's user enters is out of
  its reach (#2158 review).
## The workload's cap

- **What the agent starts that runs the box's code goes through
  `workload.Start`.** A command a repository, a feature, a harness or the
  person wrote, started as the agent's child, is otherwise in
  `discobox.slice`: outside the cap, using the reserve the agent needs to
  answer its pool (ADR 26-12-12-200 §2). An exec, which systemd starts, is
  already in the workload. Only the agent's own short tool calls stay its
  children.
- **Put a process in a scope before its program runs, never after.** A
  transient scope's `PIDs=` moves only the process named: whatever it forked
  before the scope's job finished stays in the agent's group for good, and
  the D-Bus round trip is slowest under the memory pressure the cap is for.
  `workload.Start` holds the program behind a stub until the scope has it, as
  rex's launcher is adopted before its program starts. The first version
  contained the process after `cmd.Start`.
- **The hold changes nothing the program is given.** Its argv (argv[0]
  included), environment, directory, credentials and descriptors are what
  `cmd.Start` would give it, and a failed exec is `Start`'s error. A shell
  stub broke all of it: dash drops environment names that are not
  identifiers, sets `PWD`, runs a file with no interpreter line as a script,
  and turns an exec error into exit 127.
- **Report the limit the kernel holds, not the one systemd accepted.**
  systemd accepts `MemoryMax` on a slice whose group has no memory
  controller, and writes nothing; and a limit set by an earlier start of the
  agent stays until reboot. `workload.Apply` reads `memory.max` back.
- **A unit that serves the agent names `discobox.slice`; one that serves
  terminals, `discobox-terminals.slice`; anything else names no slice.** A
  unit that names another slice is outside the cap, and one of a person's
  runs (an exec unit or a run scope) never does (§6).
- **No unit or drop-in discobox ships sets `OOMScoreAdjust` below 0, the
  agent's included.** What a protected unit starts inherits its score, so
  the global out-of-memory killer would never choose it. The agent sets its
  own -1000 (`workload.Protect`) and takes it off its children
  (`workload.Unprotect`, `workload.Start`). A unit is placed beside whichever
  agent the box is pinned to, and an older agent takes nothing off.
  `dbus.service` (-900) and `systemd-journald.service` (-250) keep their
  distribution units' own scores, and start no one's code.
- **A slice that holds journald or dbus has `DefaultDependencies=no` and
  `IgnoreOnIsolate=yes`.** A service requires its slice, so a slice stopped
  at shutdown or on an isolate stops them early, and the rest of the
  shutdown's log is lost.

- **A block a client closes ends its run as a hangup, not as lost.** The
  keeper reads a program's exit from rex after it ends. Rex answering "not
  found" for the block means a client closed it (a window or layer close, or
  `block.close`), so the run is recorded as ended by SIGHUP. Only rex not
  answering reads as rex gone, which is lost and revives. Reading "not found"
  as lost made every client close revive the terminal it had closed
  (`execs/rexlive` `TestRexRoute`). The exit code 129 and its text are the
  keeper's, since rex keeps no status for a closed block. A client closing
  the primary's block ends the primary, so the box powers off as it does when
  the shell exits.
