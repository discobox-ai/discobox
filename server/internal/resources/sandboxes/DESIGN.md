# Sandboxes Design

`internal/resources/sandboxes` owns sandbox API behavior, sandbox lifecycle
reconciliation, and sandbox provider catalog access.

## Boundaries

```mermaid
flowchart LR
    api[internal/handlers] --> service[Service]
    service -->|"existence & spec intent"| store[internal/store]
    service -->|"start/stop/restart"| providers[sandbox.ProviderManager]
    engine[internal/reconcile] --> reconciler[SandboxReconciler]
    reconciler --> store
    reconciler --> providers
    agent[pool agent] -->|"observed state"| service
    hc[resources/harnessconfigs] -->|"bundle digest moved"| service
```

- `Service` exposes sandbox API use cases and may call store directly for simple
  reads or non-orchestrated updates.
- Every sandbox carries a harness config (ADR 0032, as amended by ADR 0048).
  `resolveHarnessConfigID` resolves it at create: an explicit
  `harnessConfigId`, or a `--harness` selector (slug first, then display name,
  then ID) →
  the project default → 409. A deleted default counts as no default. A
  sandbox is pinned to its harness config's `Bundle`/`BundleDigest`
  (`createHarnessPins`, `services.HarnessConfigPins`) and to the platform
  the release names. No harness is an image and there is no default image
  (ADR 26-10-16-423 §10): a config registered before bundles, which has no
  bundle, is refused with 409, and one whose bundle has no content digest — a
  development bundle no pool has built yet — with 503.
- A sandbox's platform (`os/arch`, the root `platform` package) and the kind
  of box it is (`platform.ImageKind`) are its pool's. A harness names neither
  — its bundle's steps select the platform they run on (ADR 26-10-16-423 §2,
  ADR 26-11-01-122) — so it rules no pool out: the same harness runs in a
  Docker pool's container and on a boxd pool's machine. A pool whose agent has
  not declared a platform yet is an ordinary target, and the sandbox is
  created without one: it takes the pool's when the provider places it
  (`store.SchedulablePoolForSandbox`, `CreateOptions.Platform`). A sandbox from
  before platforms takes its pool's the same way. A pool whose agent never
  declares one — an agent from before platforms — places as before them, and
  its sandboxes have no platform. The platform is never changed
  once set. It is a column beside `PoolID`, not a `SandboxManifest` field: it is
  not a spec that can drift, and adding it to the manifest would have moved
  every sandbox's fingerprint. The kind is not recorded on the sandbox: it is
  its pool's.
- Import takes a tree onto a pool of either kind: an archive holds a
  container discobox's tree, and a machine pool stages it and places it in the
  machine its create makes (ADR 26-12-08-382 §§1–2; `pool-agent/DESIGN.md`).
  Only a pool that has not said what it runs is refused, by
  `poolruntime.Provider.ImportTree`, which waits for a schedulable one first.
  Machine export stays deferred, so a box moved onto a machine pool moves no
  further.
- The account a create names is checked by the ids its pool's guest gives
  accounts (`sandboxuser.ValidateAccount`, ADR 0141, ADR 26-11-12-060), and,
  before the pool declares a platform, as Linux, unlike a source's placement
  below. Every guest that might be would refuse nearly every account: a
  Windows sandbox's has no ids, so judging by each would refuse a Linux
  client's 1000 on a new machine's pool, the common case; and Linux is what
  such a pool has always meant and what the CLI judges it as. Its uids are
  narrower than macOS's; its gids are not quite (root's 0, which macOS
  refuses), so root in group 0 passes here and is refused on a macOS guest. An account that lands on a guest whose rule it breaks is
  refused inside the sandbox as it resolves (ADR 0145 §5), never ignored. Its
  home must be one the pool places (`sandboxpath.Paths.Rooted`). If the
  pool omitted the supplied home, the sandbox would resolve it itself.
- A create that names no account, or an empty one, is given its guest's
  default (`sandboxuser.DefaultAccount`, ADR 26-11-19-859): on Linux the
  ordinary `discobox` account, recorded like a client's and provisioned by
  boot under the same rules, never the image's own user (root on the built-in
  image); on macOS and Windows nothing, so the template's one account. Which
  default is the guest's, so here a pool that has not declared its platform is
  not judged as Linux: the create is refused with a retryable 503 until it has.
  Only fresh creates default; import, rebuild and exec keep their accounts.
- A source's placement is checked at create and at import, by the sandbox's
  platform's path rules or, before its pool declares one, by each it may be
  (`sandboxPathRules`): a working directory is an absolute path inside its
  source (`validateSourceWorkingDirectory`, ADR 26-10-15-417), and only a
  skills source may be placed below home, `~/...`, which the sandbox expands
  (`validateSourceDirectories`, ADR 26-11-01-692). Any other source directory
  must be one the pool places by `sandboxpath.Paths.Rooted`: create rejects a
  directory that names no place below the root, such as the root itself or a
  path containing a control character. The pool would use a fallback target
  silently. This check covers both a reference's key and its destination
  directory, since the pool reads both.
- Sandboxes that have no harness config converge by *upgrade*, not by
  migration. The target comes from the reserved `shell` built-in
  (`fallbackHarnessConfig`). Such a sandbox reports `available` regardless of
  its digest, because what the upgrade changes for it is adopting the config.
  Taking the upgrade writes the config as well as re-pinning its bundles, and
  until it does, the sandbox says so in its own listing.
- The upgrade rule has exactly one implementation,
  `services.SandboxUpgradeTarget`. Two callers use it: the read path that
  reports an available upgrade, and `Service.currentRepin`, which resolves
  the change that `UpgradeSandbox`, `RepairSandbox`,
  `UpgradeHarnessConfigSandboxes` and `UpgradeReleaseSandboxes` apply. The
  change is all of a sandbox's pins: harness bundle, the
  harness manifest composed from it (`HarnessManifestDigest`), and the
  release's platform and agent bundles (ADR 26-10-16-423 §7, ADR 26-10-24-953
  §2). The read path is handed the release's bundles last resolved
  (`UpgradeBasis`) so it never waits on a registry; the re-pin resolves them,
  at most a minute stale. Sharing it means a sandbox cannot
  accept an upgrade its listing says it does not have.
- **A sandbox pins the manifest its container is built with.** The harness's
  env, files and volumes are its config's snapshot of the bundle's labels
  composed on the platform's layer, and a platform-layer edit moves no bundle
  digest, so the config's `ManifestDigest` is pinned beside the bundle as
  `HarnessManifestDigest`. It is in both fingerprints: a moved one rebuilds
  the container as a moved bundle does, and is an upgrade of its own
  (`manifestDigestChanged`) when nothing else moved.
- **Pins are one ordered list, in two forms.** A sandbox is pinned to the
  platform and then its harness's bundle, and to the agent its pool places
  it with (ADR 26-10-24-953 §§1–2). One pinned since that ADR keeps them in
  `Bundles`, the list, and the agent in `AgentBundle`; one pinned before
  keeps its `PlatformBundle` and `Bundle` columns, and is re-pinned in them,
  so its fingerprint changes only as its pins do and nothing about the list
  rebuilds it. Everything reads and writes pins through
  `SandboxManifest.PlatformPin`, `HarnessPin`, `BundlePins` and `SetPins`,
  never by form; the list's order is the server's composition, platform
  first, and nothing past the server names which pin is which.
- **A sandbox is not rebuilt by a moved pin.** A sandbox whose every bundle
  pin is a content digest is delivered: it runs the provider's sandbox base
  image, and its pool places the agent and its pins before every start
  (`pool-agent/DESIGN.md`). Its fingerprint is
  `SandboxManifest.DeliveredFingerprint`, which leaves out the image, the
  platform, the list and the agent, so a moved one restarts a running sandbox
  into it and leaves its store and its provisioning in place.
  `HarnessManifestDigest` stays in: the harness's manifest is what its
  container is built with, so a moved one rebuilds it. A sandbox pinned before
  the list keeps its harness `Bundle` in too, as it was. The agent is in
  neither fingerprint, and which one applies turns on the bundles alone
  (`specFingerprint`), so pinning an agent changes neither. A sandbox with a
  bundle pin that is not a content digest — one from before bundles, until
  `PinUndeliveredSandboxes` reaches it — keeps `SandboxManifest.Fingerprint`.
  One with no agent is sent nothing (`sandboxDelivery`): its pool keeps the
  container it has while its fingerprint does not move, and builds it no
  other. `PinUndeliveredSandboxes` pins such a sandbox to the release's agent
  and, with it, the release's platform, in place: the one pin moved with no
  upgrade asked for, since an agent provisions the platform it ships with
  (ADR 26-10-24-953 §1, as amended).
- A sandbox name is unique within its project (`idx_sandbox_project_name`),
  like a pool's or a harness config's. It is an addressable handle, not a
  label: the CLI takes it wherever it takes a discobox, so a second sandbox
  answering to the same name would make that name mean either. (It is not an
  `ssh_config` `Host` alias: stanzas are keyed by the ID.) A create that gives
  a name keeps it verbatim. `CreateSandbox`, and `UpdateSandbox` when the name
  changes, check it (`checkSandboxName`): blank is a 400, a control or invisible
  character (`services.CheckName`) a 400, taken a 409, so the common case is a
  readable error. `ImportSandbox` holds the name it is given, or the archive's
  own, to the same character check. An archive of a sandbox named before the
  check imports under a new name. The index closes the race between two
  concurrent creates and answers its loser with the same 409
  (`store.ErrSandboxNameTaken`). A create that gives none is given a
  `randomname` draw, never pre-checked: the index refuses a taken one, and the
  create draws again in a new transaction (the refused one is rolled back, and
  spent on Postgres) up to `generatedNameAttempts` times, then answers 503
  (ADR 26-11-19-859).
  Names free up on delete, since deletes are hard deletes (ADR 0010).
- Existence and spec intent goes through `recordSandboxIntent`: generation bump,
  desired state, and dirty mark in one transaction.
- `SandboxReconciler` converges existence and spec, and nothing else.
- Provider runtime operations belong in reconciliation or in an explicit
  instruction, never in handlers or raw stores.

A person below `project_admin` cannot give a sandbox more access, even their
own ([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §2).
`person.go` refuses secrets, bindings, discobox API access, egress, and
passthrough in a create or update, and import drops bindings with a warning.
Their sources get a cache key of their own (`sourcecache.CreatorKey`).

## Power is not orchestrated

`start`, `stop`, and `restart` are instructions forwarded to the pool agent
(`power.go`). They write no lifecycle state and bump no generation. Their
responses carry the sandbox as it read *before* the instruction took effect, so
a caller learns the outcome by re-reading the sandbox once the agent's report
has landed. `DesiredState` answers existence only: `present`,
`archived`, or `deleted`. Start, stop, and restart are refused with 409 on an
archived sandbox — it has no container to power. One refused for want of a
runtime is also a 409 (`runtimeRefusal`) saying why and what to do, since
the row is here and none of these is a missing sandbox: no container on the
pool (`ErrNoContainer`) is repaired; still archived on the pool
(`ErrArchived`) is an unarchive the pool has not caught up with, waited out,
or one that failed, repaired; no runtime at all (`ErrNotFound`, which is also a create not yet placed
on a pool) is waited out while it is being created and repaired otherwise.
A not-found on a row that failed and settled is answered with the row's
recorded failure, most often a create that failed before the pool held
anything.

A `start` or `restart` is a use of the sandbox, so one refused with
`ErrNoContainer` goes the way an action does (below): the sandbox is repaired
once, or the rebuild already coming is waited for, and the instruction is sent
again — including through the window in which the repair's teardown has the
pool calling the sandbox archived, which is read as the same answer. Restart waits for nothing else. Explicit start additionally waits for a
pool-unreachable refusal (ADR 26-11-04-167); initial provisioning and owed
source still refuse immediately. A `stop` is not a use. This is the one place an instruction leads to
recorded intent, and what it records is existence, not power. A stop of a
sandbox that has yet to run is recorded too, but not as a power state to
converge on: it only withholds the start that the first create would ask for
([Existence is three-valued](#existence-is-three-valued)).

An explicit start cancels the wake once at admission and retains that
`WakeEpoch` for all retries. Typed repair admits in its intent transaction and
retains that epoch through rebuilding and its final start. New outside power
instructions, repair, archive and delete supersede older starts; a refused
suspend changes nothing. Per-sandbox service serialization covers admission,
dispatch and successful suspend, and is released between attempts. Each
attempt reads from the primary database.

The API serves the epoch as the opaque `runtime.powerRevision`, and a start can
carry it back as `ifPowerRevision`
([ADR 26-12-22-301](../../../../docs/adr/26-12-22-301-a-start-that-delivers-a-stopped-boxs-source-also-starts-the-box.md) §3).
Admission then compares and moves the epoch in one `UPDATE`
(`CancelSandboxWakeTx` with `expected`), so an instruction taken by another
server cannot land between the two. If the epoch has moved, the start is a 409
and changes nothing. This 409 carries the problem type
`apimodel.ErrorTypeStartSuperseded`, so a client can tell it from the 409 of a start
that was accepted and is no longer waited for (`waitEnded`). The pool checks the epoch
again before it runs a start, and gives one refusal for a stale start and for a
check that failed (`ErrStartNotAuthorized`). The server then reads the row again,
and answers with the type only if the epoch has moved. `GetSandbox` reads through `store.SandboxFromCurrentRead`, because a value
from a lagging replica would have a valid start refused, and clients poll this
read too often for SQLite's one write connection. A repair that leaves
the sandbox waiting for its source answers with the epoch that the repair
itself set. A stop taken during the rebuild has a newer epoch, so it wins over
the start that follows the delivery.

A fenced start carries its epoch to the pool. Under its runtime power lock,
after any queues, the pool asks `authorize-pool-sandbox-start` whether that
epoch is still current and the sandbox still present on this pool. This closes
the unanswered-dispatch race even when a newer stop never reaches the pool.
The callback reads primary state without taking the service admission lock;
no database transaction spans network I/O. A scheduled wake's start is fenced
the same way, on the wake epoch it was read with (see
[the scheduled start](#sleep-idle-and-the-scheduled-start)). So is a create that
asks for a start, on the epoch the server decided that start on. Action starts
keep their existing single-send policy.

Successful explicit suspend is completed at the execution boundary too: while
still holding the pool power lock, the pool calls `sandbox-suspend-completion`.
The sandbox service cancels the wake and advances its epoch transactionally,
once per request ID. `SandboxSuspendReceipt` makes lost callback responses
idempotent across service instances and later completions; purge removes the
receipts. Service return records the same receipt, covering providers that
complete synchronously without an HTTP callback. A refused freeze records no
completion. A pool's pending completion file prevents an agent restart from
losing the fence; the next explicit start completes it before authorization.

The wait uses the attach stall budget and caller context. Its first pool
refusal starts a five-minute ceiling retained through subsequent rebuilds;
attempt RPCs and sleeps fit within the remaining bounds. The last refusal
survives deadline expiry as a conflict explaining that waiting ended.
`requestprogress` emits phase changes, including the pool wait, through HTTP
102 responses while the final JSON response retains its existing contract.
Repair's inline rebuild and purge's inline removal are each reported as a
phase for as long as their reconcile runs. The middleware repeats a phase that
lasts, as a keepalive for the request's transport (a relay that bounds a call
by its silence, such as the pool agent's gate) and nothing more: the repeat
says only that the request is still being served, not that the work moved.
This is request progress, never observed state or a provisioning heartbeat:
it renews no stall budget of the wait.

## Sleep, idle, and the scheduled start

A sandbox asks for its own power-down, and the control plane carries it out
([ADR 26-10-16-337](../../../../docs/adr/26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)).
Its status reports `autostop.idle`, a pending `autostop.sleep`, or
`autostop.primaryExitedAt` (its primary terminal's shell has exited,
[ADR 26-11-16-372](../../../../docs/adr/26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md))
once its pool has handed its power over; recording such a status
(`SandboxAgentStatusReported`, from the pools service's status ingest) marks
the sandbox's **power reconcile** (`SandboxPowerResourceType`,
`power_reconcile.go`) — a resource of its own, like egress, so the sandbox
reconcile's ensure is not run on every idle report, and the wake timer lives on
a dirty row no other reconcile returns over.

- **Power-down.** The reconcile sends the provider `PowerDown` with the reason —
  `exit` wins over `sleep`, which wins over `blocked` (`autostop.blocked`: idle
  while waiting on a person,
  [ADR 26-12-02-054](../../../../docs/adr/26-12-02-054-a-box-idle-while-waiting-on-a-person-powers-down-as-blocked-and-the-answer-wakes-it.md)),
  which wins over `idle` — for a sandbox observed
  running, and only on a status from its current run: one sampled before it
  last left `running` (`AgentStatusEarlierRun`) asks for nothing. The stored status
  is corroborated at the pool: the runtime asks the sandbox to confirm under
  its power lock, and `ErrPowerDownRefused` is the instruction having nothing
  to do. So is `ErrNotFound`: no pool holds anything by the sandbox's id to
  power down (its pool answered so, or the row is bound to none yet), and the
  reconcile ends rather than retrying for as long as the stored status reads
  idle. The runtime state is corrected only by the pool's next complete sync,
  which omits a sandbox it does not hold. Exit and idle always stop the sandbox.
  A pool whose status poll has found the agent unreachable for long enough
  can complete any of the four without a confirmation (`Wake.Unconfirmed`);
  that is always a stop, and the recorded wake is the earliest of the one
  held and the stored status's `autostop.wakeAt`. A report that the agent is
  unreachable marks the reconcile again for what the stored status asks, as a
  good status does, since a request refused before the agent died has nothing
  else to retry it
  ([ADR 26-12-09-943](../../../../docs/adr/26-12-09-943-a-box-that-asked-to-power-down-is-put-down-without-its-agent.md)). A confirmed sleep or
  blocked power-down can freeze the sandbox on a Docker pool or on a machine
  driver that supports freezing
  ([ADR 26-11-21-395](../../../../docs/adr/26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md)).
  The frozen sandbox reports `suspended` and is not asked again on the status
  that froze it. The completed power-down's reason and time are recorded on
  the row (`PowerDown`) with the
  wake, on the same epoch, so the API (`runtime.powerDown`), the event stream
  (`powerDownReason`) and `discobox ls` can tell an idle stop from a person's
  stop or a crash. They are read through `Sandbox.CurrentPowerDown`, which
  answers only while the sandbox is down; an outside instruction or the pool
  seeing it start again clears them.
- **An answer wakes a blocked sandbox** (ADR 26-12-02-054 §4). Answering
  a request a sandbox made — a credential or trust request approved or
  denied (the secrets service, through `SecretHolders.MarkRequestAnsweredTx`),
  an adoption or API-access request decided — marks that sandbox's power
  reconcile in the answer's own transaction (`MarkRequestAnsweredTx`), so no
  crash loses it. The reconcile (`wakeAnswered`), on every run and again right
  after it records a power-down, wakes a sandbox whose recorded power-down is
  `blocked` when any of its requests was answered since
  `blockedAnswerLookback` before that power-down: the sandbox confirmed on a
  wait it last saw up to a minute before, and a reconcile an answer marked may
  have read the row before the power-down was recorded. The wake is written
  through `RecordSandboxPowerDownIfEpoch` on the epoch the reconcile read, so
  the reconcile stays the one writer of `WakeAt`, and the sandbox starts (a
  frozen one thaws) as any due wake does. An answer the sandbox had already
  seen costs one thaw.
- **Suspend.** `SuspendSandbox` is a power instruction beside stop
  ([ADR 26-10-16-420](../../../../docs/adr/26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md)):
  provider `Suspend`, never a use, never a stop in its place — a pool that
  cannot freeze refuses it (`ErrPoolAgentUnsupported`, `ErrNotRunning`, each a
  409 that says why). Every start and every use's `ensureRunning` thaws a
  suspended sandbox; `SandboxIsLive` counts it, so nothing rebuilds under it.
- **The scheduled start.** The confirmation carries the sandbox's earliest
  pending wake, recorded as `WakeAt` and armed as `RequeueAt`; both the column
  and the dirty row are in the database, so a server restart before the wake
  is due loses nothing. At that time the reconcile sends a start whatever the
  row says the sandbox is doing: the row lags the power-down this reconcile
  just sent, so a sandbox reported running may be on its way down, and a start
  on one that really is running is a no-op at the pool.
- **The wake is published as the server will run it.** The API's
  `runtime.wake` is `WakeAt` and `inSeconds`, the distance to it by the
  server's clock when it answers (`sandboxWakeToAPI`), present from the
  power-down (or, for a box down waiting on a person, from its request being
  answered) until the pool takes the start and 0 while it is due and unsent.
  A time the API's four-digit year cannot hold reports none.
  The sandbox's own account of when it asked to wake (its clock, its time zone)
  is never what is shown, so a wake set hours off reads as hours when a person
  looks. It reaches clients only: nothing carries it into a running sandbox,
  whose `discobox-power` prints its own estimate and says where the server's is.
- **The wake is kept until its pool takes the start**
  ([ADR 26-11-15-829](../../../../docs/adr/26-11-15-829-a-scheduled-wake-is-kept-until-its-pool-takes-the-start.md)).
  - *Not sent to a pool that is not active and ready* (`poolTakesWakes`):
    every pool reads `unknown` after a server start until it reports again,
    and a VM pool's agent is away while its machine boots. The wake waits on a
    `RequeueAt` backstop (`wakePoolWait`), which is no failure and holds no
    slot. The write that turns the pool active and ready marks its due wakes
    (`MarkPoolDueWakesTx`, handed the pool before and after) as intent, so it
    cuts a failing wake's backoff too; a pool turns once per return, so this
    is no retry at every poll. Both writers hand it over: the pools service's
    status write (a report turning it ready) and the pool reconcile's settle
    (a pool back from `offline` turned active after its report). The reconcile reads from the
    primary, so it sees the report that marked it.
  - *Fenced*: the start carries the `WakeEpoch` read with the wake
    (`SandboxRef.StartEpoch`), so the pool refuses it once an outside
    instruction has moved the epoch, a lost attempt replayed included.
  - *Named*: the start carries the `WakeAt` it was read with
    (`SandboxRef.WakeAt`), which the pool passes to the sandbox it thaws or
    boots, so a sandbox whose clock runs behind the server's sets that wake
    aside rather than handing it back to undo its next sleep
    ([ADR 26-12-05-903](../../../../docs/adr/26-12-05-903-a-start-made-for-a-wake-names-it-and-the-sandbox-sets-it-aside-whatever-its-clock-says.md)).
    Only a pool whose agent declared `wakeStarts` is sent it
    (`Pool.WakeStarts`).
  - *Spent once the pool answered*: accepted, or refused with an answer of its
    own, which is never retried (ADR 26-10-12-711).
    `SpendSandboxWake` clears it on the epoch and the `WakeAt` read, so neither
    a cancellation nor a later wake is cleared. `ErrPoolNotReachable`,
    `ErrPoolOperationRunning` (the pool goes on with the start; the next
    attempt joins it or reads its outcome), a
    canceled context, anything failing before the send
    (`errInstructionNotSent`) and a fence refusal (`ErrStartNotAuthorized`)
    keep it and fail the reconcile, so the engine's backoff sends it again;
    there is no limit while the pool stays active. A fence refusal is kept
    because a real supersession cleared the wake in the same write as it moved
    the epoch, so a refusal that finds it still recorded is the pool's
    authorization callback failing.
  - *Not holding the sandbox up*: a reconcile whose wake was kept still powers
    down a running sandbox that asks for it, so a sandbox started by use on a
    pool that cannot take the start yet still sleeps and idles out.
  - *The confirmation is the sandbox's word on its wakes*: a power-down
    records the wake its confirmation carried, or clears `WakeAt` when it
    carried none (on the epoch read). A wake a use-started boot already
    handed over, or one the agent removed, is then not sent again.
- **Outside instructions win.** Every start, stop or restart from a caller
  (`instructSandboxOnce`, which repair goes through) and every archive or delete
  (`recordSandboxIntent`) cancels the wake and moves `WakeEpoch`, wake or no
  wake, in one transaction with the power reconcile's mark — before the
  instruction is sent, so a power-down in flight cannot write its wake back.
  A suspend cancels it too, but after the pool accepted it, since a refused
  suspend changes nothing; a power-down reading the epoch once the sandbox is
  frozen is refused by the pool. `WakeAt` and `WakeEpoch` have two writers, so `UpdateSandbox` never writes
  them (`sandboxWakeColumns`).

## A sandbox that is not running is not read

`AcquireRunningSandboxHTTPClient` (`running.go`) is the acquire for a request
that only a running sandbox answers, whose use is an inspect or, for a
terminal's screen and the status, an observe
([ADR 26-12-31-025](../../../../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §6). It leases as
`AcquireSandboxHTTPClient` does, since the pool agent, not the row, says whether
the sandbox is running. It refuses with `sandbox.ErrNotRunning` only a sandbox
recorded as stopped or suspended whose pool is not reachable.

`SandboxNotRunning` is the 409 that the caller gets in either case. It names
`discobox start`, or says that a start or repair is under way.

## What a request is for

`AcquireSandboxHTTPClient` is the choke point every route onto a sandbox goes
through, and it takes the request's **use** (`services.SandboxUse`,
[ADR 26-10-12-711](../../../../docs/adr/26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)).
The callers are the whole table of which route does what; the lease marks every
pool token with the use, and the pool agent starts a sandbox, or refuses to, by
that mark.

| Use | Routes | Stopped sandbox | Not usable yet | Failed, no container |
| --- | --- | --- | --- | --- |
| action | exec attach, create, input, start, delete; service start, stop, restart; HTTP, tcp and udp; ssh; the worktree's git; save harness configuration; meta write | the pool is asked to start it before the lease is handed out | waited for | repaired, once |
| read | exec logs, events, resources; service logs; a source's origin, and what the pool's cache holds of it | started by the pool agent when the request arrives | answered at once | answered at once |
| inspect | exec list and get; service list and get; tools; reprovision; the provisioning log | never started: the pool agent waits out a boot under way and refuses it otherwise, with a 409 ([below](#a-sandbox-that-is-not-running-is-not-read); for reprovision and the provisioning log see [ADR 26-11-11-560](../../../../docs/adr/26-11-11-560-reprovision-reruns-a-running-boxs-failed-features-in-place.md) §5, [ADR 26-11-25-752](../../../../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md) §5) | answered at once | answered at once |
| observe | the status, terminal screen, exec wait, exec-events, harness-hooks, the watch ([ADR 26-12-15-192](../../../../docs/adr/26-12-15-192-a-box-streams-its-execs-and-hooks-to-a-watcher.md)) | refused by the pool agent, a boot under way included | answered at once | answered at once |

A sandbox principal may acquire exec and files scopes only for a current direct
child in its project, with API access enabled. Attach and write scopes also
require effective egress coverage. The service rechecks the same boundary as
the HTTP authorizer; waiting acquire never grants user scopes (ADR 26-11-04-684).
Every sandbox-authenticated lease wraps its transport with `childTransport`.
Before forwarding it reads the durable authority versions on the current-read
handle, never a replica, validates live authority, registers cancellation, and
rechecks the versions.
The registry is an `auth.Holds` (`childHolds`), so one poll per server makes the
recheck for all its open child requests: at once when a request registers, and
every 100ms until the last one ends. Requests to the same child by the same
caller share one authority, and one recheck makes two queries for up to 500
authorities. A request whose versions changed ends. A failed or timed-out read
ends every open child request on the server, where a peer's or a person's holds
would stay open. Notifications commit with
authority changes through database triggers (see database/store design docs),
so other server instances and release followed immediately by readoption are
covered. For writes and execs, a relevant egress edit conservatively ends the stream
even if coverage would still hold. File reads omit the separate egress versions
and remain open on policy-only edits. Completed writes and already launched processes are not undone.

### An action waits

`acquireForAction` (`attach_wait.go`) returns a lease only onto a sandbox that
can take the request. It waits for a sandbox that is still being provisioned
instead of refusing it, which is what lets a client create a sandbox and use it
in the next call rather than polling for readiness (ADR 0039 tier 1, widened
from attach to every action).

- The wait polls, because what it waits on is a row (ADR 0081). Every pass
  re-reads authoritative state and asks again, so the transition that opens the
  gate has no window to land in unseen.
- Outside eligible initial bootstrap, its stall budget is restarted by `provisioningMark`: the gate (the sandbox's
  lifecycle state and convergence, its runtime state, the pool's state and
  readiness) plus the counters that tick while a long provision proceeds (the
  sandbox's pull progress, the pool's own provisioning and image staging). It is
  deliberately not the rows' `updated_at` — the pool's status heartbeat and the
  complete sync's restamp move that on a timer, and a budget they refreshed
  could never expire.
- Three refusals are "not yet": no runtime state naming a pool, a pool that is
  not taking traffic (`sandbox.ErrPoolNotReachable`), and a sandbox that is
  reachable but not usable yet. The pool refusal comes from either side of the
  acquire: the gate reads the pool row, and the provider's driver refuses a
  host whose container is being replaced or whose healthcheck has not passed,
  a host it cannot find, and a VM still booting,
  which the row cannot see because it reads ready until the agent is noticed
  gone. The service answers both with 409, begun with the same words
  (`poolNotReachableRefusal`, "sandbox pool is not reachable"), which a
  client that waits out a pool (`discobox wait`, ADR 26-12-02-200 §6) matches
  since the pool may read ready. The host refusal carries its own
  recovery ceiling (`sandboxPoolHostWaitCeiling`), except for an eligible initial
  bootstrap governed by durable work evidence, because the stall budget cannot bound
  it: a failed acquire marks the pool for reconcile, and every reconcile stamps
  the pool progress the budget reads as movement, so the wait would renew
  itself for as long as the pool kept reconciling. Every
  other refusal is an answer and is returned immediately, as is any refusal for
  a sandbox that is archived, on its way out, or failed and settled — no write
  will clear those. A failed sandbox whose generation is unobserved is a retry
  in flight (an upgrade or repair recorded new intent), and is waited for.
- Reachable is not usable, and the gap is a source its client has not delivered. Such a sandbox
  has a container — and so a runtime state naming its pool — from the moment it
  parks at `awaiting_source`, so the acquire succeeds while its workspace is
  still empty; using it then would start it and launch the harness against
  an unmaterialized workspace. So the wait also holds while the sandbox is
  parked, and while its generation is unobserved — the window after
  complete-source-push in which the reconciler materializes what was pushed.
  The push itself goes to the source's origin, which is a read and does *not*
  wait, so the delivery a wait is waiting on can never be blocked by it.
- **A sandbox owed its delivery and not parked for it** — failed, by the
  source-await timeout or a create that failed after it parked — **is refused,
  never started** (`owedSourceRefusal`, ADR 26-11-03-618 §2). A 409 names the
  way out: `discobox start` or an attach from its origin host, which repairs it,
  delivers, and starts it, or `discobox push` there, which repairs it and
  delivers but sends no start. It is refused before the ensure, and before
  `rebuildOnUse` would repair it automatically, since a repair only parks it
  again and its source would still be missing. An action reaches
  the refusal only once the wait above has let it through, so a parked or
  converging one is waited on. A start or restart instruction never waits for source delivery and is refused for any owed sandbox, parked included.
- A caller's deadline also ends the wait, and is answered like the stall
  budget and the host ceiling: with the last refusal, which names what never
  became true. A cancel is the caller leaving, and gets the context's error.
  Wherever in a pass the context ends, nothing a read it cut short returned is
  classified: such a read says "sandbox not found", or returns no row, and that
  is the context's answer, not the sandbox's.
- Ordinary readiness uses a stall timeout, not a duration cap. Progress restarts it, so an
  image pull that keeps reporting takes as long as it takes while a sandbox that
  has gone silent gives up. Tiers below take budgets that fit inside it, so the
  innermost stage to stall is the one that reports.

Only this tier waits on control-plane facts; what the sandbox agent is doing is
waited on by the tiers that can see it (`pool-agent/DESIGN.md`,
`sandbox-agent/DESIGN.md`).

### An action starts the sandbox, and repairs it once

Once the sandbox is usable, `ensureRunning` (`use.go`) has the pool start it and
returns when the agent inside answers (`Provider.EnsureRunning`). It is asked
before the lease is handed out so that "no container" is learned while nothing
has been forwarded: the request, with its body, is still the caller's.

- A `ready` sandbox the row reads as `running` is not asked about. The HTTP
  port proxy acquires per request, and the pool agent starts the sandbox again
  by the lease's mark if a stop landed after the look. A failed sandbox is
  always asked: its last observation may be a complete sync old.
- A pool agent from before the operation (`ErrPoolAgentUnsupported`) is not an
  error: that agent starts sandboxes by its own table, and nothing is repaired
  on its pool until it moves onto the current agent.
- A sandbox archived by intent is refused before the pool is asked. A pool
  that holds nothing of a settled sandbox, and a failed start, are answered at
  once, with what to do. A failed start names `discobox admin box repair` for
  when it persists, except a lost root (`sandbox.ErrRootLost`, the pool's
  `ErrorTypeSandboxRootLost`): its machine boots without the service that
  runs its init, and a repair starts the same disk.

`ErrNoContainer` — from the ensure, or from a `start` or `restart` — goes to
`rebuildOnUse`. So does the pool's `ErrArchived` for a row that is `present`
(`runtimeHasNoContainer`): a repair's teardown leaves the archive marker until
its create clears it, so that is a rebuild between its halves or one whose
create failed, which is exactly what a failed automatic repair leaves.

```mermaid
flowchart TD
    nc[pool: no container] --> present{desired present?}
    present -- no --> refuse[answer the refusal]
    present -- yes --> conv{generation observed?}
    conv -- no --> wait[a rebuild is in flight: wait]
    conv -- yes --> failed{failed?}
    failed -- "no, ready" --> dirty[mark dirty] --> wait
    failed -- yes --> owed{owed its delivery?}
    owed -- yes --> owedRefuse[refuse: attach or push delivers it]
    owed -- no --> auto{the failure an automatic repair's own?}
    auto -- no --> record[record automatic repair intent] --> wait
    auto -- "yes, and it did not land" --> both[refuse with both failures and the repair command]
```

- **The automatic repair is ADR 0035's repair with another author**
  (`recordAutomaticRepair`): the same generation bump, `RepairGeneration`, and
  dirty mark, so the reconciler tears down and rebuilds as for a typed one.
  It is not driven inline and sends no start; the action that caused it is
  waiting, and starts the sandbox itself when the reconcile lands.
- **One, bounded by the generation.** The intent records itself on the row
  (`Sandbox.AutomaticRepair`: generation, when, the trigger, the failure it
  answers, and when it landed), and is never recorded for a failure that is
  that record's own (`AutomaticRepairAllowed`): one on the record's generation
  with the repair not landed. A repair that fails settles the sandbox there;
  any explicit intent moves it on. The reconciler stamps `LandedAt` when the
  repair converges, so a sandbox that fails again later on the same
  generation — its container lost, the rebuild failing — is a new failure and
  gets its own. No timers, no counts.
- **Concurrent actions collapse to one.** Whether the repair is still due is
  re-read in the transaction that records it, against the generation the pool
  answered for. A loser finds a generation not yet observed, and waits.
- **It re-pins only under an `automatic` upgrade policy.** Under `manual` it
  rebuilds on the pin the sandbox has, unless the box was built before
  save-back was removed (below).
- **Reports never trigger it.** "Container gone" arrives on every complete
  sync; acting on it there is the loop a settled failure exists to prevent
  (ADR 0017 §4). Only a use of the sandbox does.
- The record stays after the repair lands, because landing clears the failure
  it answered, and the server logs who caused it.

## Existence is three-valued

`archived` is not a power state but a third form of existence: as data, with no
container (ADR 0022 §1). See [ADR 0022](../../../../docs/adr/0022-sandbox-deletion-is-archive-then-confirmed-purge.md).

| API call | Desired state | Shape |
| --- | --- | --- |
| `DELETE /sandboxes/{id}` | `archived` | orchestrated, 202 + the retention and purge time |
| `POST .../unarchive` | `present` | orchestrated, 202 |
| `POST .../purge` | `deleted` | **converges in the request**, 204 |
| `POST .../protect`, `POST .../unprotect` | unchanged | 204; archive and purge of a protected sandbox answer 409 |
| `POST .../repair` | `present` | **converges in the request**, 200 + start instruction — none for a sandbox the rebuild leaves owed its delivery, which stays parked (ADR 26-11-03-618 §2); 409 while its pool has not answered, which goes on (below) |
| an action on a failed sandbox with no container | `present` | the same repair intent, recorded once and waited for by the action ([above](#an-action-starts-the-sandbox-and-repairs-it-once)) |

Delete archives, because getting a sandbox out of the way is the common request
and the recoverable one. `recordSandboxIntent` records no intent but a delete
on a sandbox already being deleted, so no archive, upgrade or other `present`
takes back a purge or a retention expiry still converging: an archive of one is
accepted and records nothing, and the rest are refused (409); discoboxes
reach those routes for the discoboxes they lead
([ADR 26-11-03-724](../../../../docs/adr/26-11-03-724-a-discobox-archives-the-discoboxes-it-created.md)
§2). `archive.go` holds the archive branch and retention; `reconciler.go` holds
the rest.

A protected sandbox is never archived or deleted, whoever asks
([ADR 26-12-21-993](../../../../docs/adr/26-12-21-993-a-protected-box-is-archived-by-no-one-until-a-person-clears-it.md)).
`writeSandboxIntent` refuses an `archived` or `deleted` intent on one with a
409 that names `discobox unprotect`. The check reads the row under the lock
the archive or delete transaction took first, which is the lock
`store.SetSandboxProtected` takes too. Protecting an archived sandbox, or one
being deleted, is refused, so a protected sandbox is always present and the
retention purge never reaches one. `ProtectSandbox` leaves who may protect to
the role tables, which give it to whoever may archive the sandbox.
`UnprotectSandbox` refuses any caller that is not a person
(`auth.Principal.Person`), on top of the role tables, which keep the route
from discoboxes and workloads. Repair, upgrade, power and adoption are not
affected by protection.

An archive or delete intent also closes the sandbox's open secret, host trust,
API access and adoption requests as denied by system, first in its transaction
(`store.DenySandboxOpenRequestsTx`, which locks the project, then the sandbox,
before any request row): the agent that asked goes with the runtime, so a
person is not left an answer nothing reads, and unarchiving does not reopen
them.

An archive or a repair's teardown the pool did not answer —
`ErrPoolNotReachable`, an agent older than the server
(`ErrPoolAgentUnsupported`), the reconcile's context ended, or a stop the pool
answered stalled, until it has stalled for two hours
([below](#a-stall-is-not-a-failure)) — is not finished, so it never settles as a failure (ADR 0017 §3,
`teardownNotAnswered`): the sandbox stays `archiving` or `repairing` and the
engine retries with backoff. The latest retry error is published for that
generation in the runtime status and event stream. A pool is unreachable for a while after every
server restart, which is when an archive accepted just before a shutdown is
retried. The pool's own refusal settles, as any failure does, and
`ErrNotFound` from the pool counts as done. A delete never settles at all
(below).

An archive or a repair's teardown is retried with no time limit while its pool
cannot be reached (#2704). If the pool never comes back, the sandbox stays
`archiving` or `repairing`. There is no limit because the retry finishes the
work without anyone's help once the pool is back. A sandbox settled `failed`
would stay failed until someone ran the archive or repair again (#1043). The
published retry error tells a person what the sandbox is waiting for.

Whether a purge ends the wait depends on the sandbox's provider state. A
sandbox with provider state reads `deleting`, and its purge waits for the same
pool. A sandbox with none, such as one whose first create failed, is purged
without waiting for a pool that cannot be reached
([providers](../../../providers/DESIGN.md)).

`createPoolWaitCap` ([below](#creation-while-pool-health-is-unknown)) does not
limit a repair that has a teardown to run. Until that repair settles, each
retry runs the teardown again before the create. While the pool cannot be
reached, the retry stops at the teardown and never gets to the create, where
the cap is checked. A sandbox that has never run (`pending` or
`awaiting_source`) has no teardown. Its repair goes straight to the create, so
the create's own limits apply.

A repair runs its reconcile in the request, so a pool that did not answer it
reaches the caller: a teardown it left unanswered, or a create waiting on an
older agent, answers a 409 naming the pool and saying the repair goes on in
the background once the pool is back or its agent upgraded (`waitingOnPool`),
not a 500. So does a create whose pool, one that has served before, is coming
back, which the engine retries ([below](#creation-while-pool-health-is-unknown)),
and a create on an unreachable pool that has never registered. A create whose
pool is still away past that retry's cap settles the sandbox failed instead; the
reconcile returns no error for a settled failure (`reconcileLoaded`), so that
is answered as the failed repair it is. An ended context is the caller gone,
with no one to answer.

Purge is the one existence change that is not fire-and-forget. Its whole content
is a destructive side effect on a machine the control plane does not own, and a
202 would be a promise the server could not later verify — the row it would check
against is the thing being deleted. So `PurgeSandbox` records intent through the
ordinary `recordSandboxIntent` and then drives that sandbox's reconcile inline,
returning the provider's answer. It is not a second deletion path: the intent and
its dirty mark are durable before the inline attempt starts, so a purge that
fails or loses its client still converges in the background. The row is deleted
only after the provider confirms the data is gone. A removal that fails is never
settled, whatever failed it, the pool's own refusal included: the purge stays
unobserved and records no failure, so it reads `deleting` (even from `failed`:
`DisplayState` answers an unfinished archive or purge before the state it
tears down, so an archive waiting on its pool reads `archiving` too), the
engine retries it with its backoff, and the request answers 409, saying it
will be retried, with the cause (ADR 0022 §3). The scan also re-drives every
row asking for deletion whatever its generations say
(`ListSandboxRefsBeingDeleted`), so a purge an earlier server settled as
failed is retried too: `delete` starts it over as fresh delete intent, which
clears the old failure and puts it back on the engine's backoff. Why it is
still `deleting` is kept apart from any failure: each failed removal writes its
error and time to the sandbox's `DeleteError`/`DeleteErrorAt`
(`store.RecordSandboxDeleteError`, a column write outside the generation
contract that no whole-row save touches), served as `runtime.deleteError` and
shown in the CLI's `ERROR` column, so a purge nobody is waiting on still says
why (ADR 26-12-05-146). Nothing clears them: the row goes with the purge.

A sandbox on a pool whose provider type this server cannot build
(`ProviderManager.Buildable`: a removed provider's rows, or a `vz` row on
Linux) is the one purge that asks no provider: its row is deleted alone, as
its pool's is, since nothing this server could build reaches what it ran,
and logged as such (ADR 26-12-03-800 §4). `CreateSandbox` refuses such a
pool (409): a sandbox placed there would never be built (§3).

Repair (ADR 0035) is archive, unarchive, and start as one operation, for a
sandbox that is wedged — typically a settled failure whose container or
disposable pool-host state is broken while its durable tree is fine. It is one
present-intent whose generation is named by `Sandbox.RepairGeneration`; for
exactly that generation, and only until it converges, `ensure` runs the
provider's `Archive` teardown before the ordinary create, so the rebuild starts
from the retained tree. Recording the intent is what clears a latched
`ErrorMessage`.

The teardown is gated on the repair not having landed yet, not on the
generation alone. `ensure` also runs on observation — "your container is gone"
arrives with the generations already in agreement — so a converged repair
generation would otherwise re-archive a healthy sandbox on every attach, and
leave it settled as archived while its row still read `ready`. Like purge, the request
drives the reconcile inline so the caller gets the verdict; unlike everything
else here, a clean converge is followed by the same start instruction an
explicit start sends — still an instruction, never stored intent. The one
exception is a sandbox the rebuild leaves owed its client's delivery: it is
parked again at `awaiting_source`, with a fresh deadline, and no start is sent,
since its source must be delivered first (ADR 26-11-03-618 §2). The create that
follows the delivery starts a container or machine that has never run, unless
the sandbox was stopped before then (`StoppedBeforeRun`). A sandbox
that is still down after that create needs a start (ADR 26-12-22-301).

That same intent carries the re-pin an upgrade would (ADR 0064): repair always
rebuilds on the harness config's current bundle. `currentRepin` is the one
resolver both operations write through, so they cannot pin differently, and
`sandboxRepin.apply` is what each hands `recordSandboxIntent`. The two differ only
in what an unavailable target means — upgrade 409s, because the re-pin is what
it was asked for; repair proceeds on the pin it has, because the re-pin is a
rider on a rebuild that is happening anyway.

### Automatic bundle upgrades

`UpgradeHarnessConfigSandboxes` and `UpgradeReleaseSandboxes` handle changes
to the target digests. `Store.ListStoppedSandboxes` finds the eligible
settled sandboxes. `SandboxUpgradeTarget` determines whether their pins
differ from the target. A healthy stopped sandbox gets a stale marker
without changing its generation or dirtying any reconciler.

An explicit start under the automatic policy uses the authoritative harness
config and the last resolved release pins to record a re-pin before entering
the ordinary pending-upgrade wait. Starts on
use and scheduled wakes can use the delivered pins. A state report that takes a healthy sandbox from live to stopped makes an
upgrade check due, including for boxes that were running during the digest
sweep. The sandbox reconcile job checks the current state and project policy
before admitting that intent. It requeues its active claim to deliver the
new generation. If another wake has already been observed, it defers until
the next stop. Both Docker and machine pools use this policy.

Failed sandboxes observed stopped or never observed retain the immediate
retry on a digest change (ADR 0121). A sandbox owed a client push is skipped.
Manual projects do not take automatic re-pins.

**A box built before save-back was removed** is the exception
([ADR 26-12-18-506](../../../../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
§6, on older pools, agents, and boxes). The server re-pins such a box before
it builds it, in a manual project too. When `Sandbox.SetAgentPin` pins an agent digest, it also records that
digest in `NoSaveBackAgentDigest`, outside the manifest. A box whose agent pin
differs from `NoSaveBackAgentDigest` was built before save-back was removed
(`BuiltBeforeSaveBackRemoval`). A box built before the removal is either a row
created before the column existed, or a box that an older server re-pinned
during a rolling upgrade, because the older server does not know the column.
A box pinned to no agent does not count as built before the removal.

- The server never builds a box built before the removal on its older agent,
  under any upgrade policy. The older agent cannot start on the config that a
  build delivers. `ensure` enforces the rule for every build, whatever asked
  for it: a start, a rebuild of a lost container, a stop's reconcile, a
  harness change, or an unarchive. `ensure` re-pins the box onto the current
  release, agent included (`repinBuiltBeforeForRebuild`), and builds the new
  generation. While the release's agent cannot be resolved, the build is
  blocked and the engine retries it. A box whose failure has settled is not
  built, as for any box, and a use repairs it. A converged box that is live
  (`model.SandboxIsLive`: starting, running, stopping, suspended, or awaiting
  its source) is not built either. `ensure` returns before its create for
  such a box. A forced reconcile can reach a live box. So can the retry of a
  build that `ensure` refused while the box was stopped, if a start has run
  the box since. Neither re-pins nor builds it, so the person's session keeps
  running. A re-pin onto the current release can restart a running box. A
  Docker pool restarts a running container whose bundle pins moved, and
  rebuilds one whose new agent can't read its `sandbox.json`. A machine pool
  restarts a running machine whose delivered pins moved, its agent included.
  The box's next stop marks it again, and that reconcile re-pins it. A box
  parked for its client's source push keeps its give-up timer. At the push's
  deadline, `ensure` fails the box with the timeout, as the create would
  have, without building it. If a repair, asked
  for or automatic, or an upgrade is pending, the re-pin's new generation
  carries it along. A repair or upgrade that has already landed stays where
  it was. As a result, a box built before the removal is rebuilt at its first
  build after the upgrade, a stop's reconcile included, and in a manual
  project too. A box that was pinned before the column existed but is already
  on the release's agent gets that pin recorded and is built as it is.
- The actions that record a rebuild also check the rule first. The check
  tells a person why the action is blocked, and records nothing while the
  release's agent cannot be resolved. The actions are a start or use, an
  automatic repair, an asked repair, upgrade, or harness change
  (`refuseOlderAgentRebuild`), and each automatic re-pin
  (`automaticRepinTrigger.admits`).
- Every read of a running box built before the removal carries a warning
  (`services.SandboxSignInWarning`, in `Sandbox.warnings`) when its agent's
  status does not report `signIns`, its config's credential declaration
  names files, and its config holds a sign-in. The warning names the harness
  and says to stop the box and start it again. The start rebuilds the box
  on the current release whatever its project's upgrade policy, and a
  restart, which the pool makes in place, keeps its agent. The CLI prints a
  box's warnings with the box, and the console shows them as a box's message
  when the box has no error. `UpgradeBasis` reads the
  signed-in configs once per project.

`PinUndeliveredSandboxes` runs on every start, each time the platform moves,
and every ten minutes (`KeepPinningUndelivered`), so one that was running
at the start is pinned soon after it stops. A sandbox created before bundles is pinned to the runnable harness image
it ran and to no platform, and no release builds that image any more (ADR
26-10-16-423 §10), so every such sandbox settled with no container running
(`Store.ListUndeliveredSandboxes`) is pinned to its config's bundle and the
current platform whatever the project's upgrade policy. A stopped or failed one
is recorded intent like a re-pin, so the pool is sent the create that rebuilds
its container onto the sandbox base image; an archived one is pinned in place,
for the unarchive that builds one. A running one is left: its pool keeps its
container while its spec does not move, and it reports its upgrade until it
stops, is upgraded or repaired. One whose config has no bundle to pin, or whose platform
cannot be resolved yet, waits for a later pass.

Automatic and typed upgrades share `sandboxRepin` and transactional intent
admission. The
re-pin moves the pins the create carries, the pool agent rebuilds a container
that no longer matches its fingerprint or restarts a delivered one into its
pins, and because it found that container stopped it leaves it stopped (ADR
0021 §3). Nothing here starts anything.

The reconciler still never moves a pin (ADR 0021 §2's rule as narrowed by 0082):
the pin moves only in a recorded intent, and this adds an author of that intent
rather than a new place it moves. `Project.SandboxUpgradePolicy` (`manual`) opts
a project out; empty means the server default, which is `automatic`.

Retention: an archived sandbox is purged once it has been archived longer than
`Project.ArchiveRetentionSeconds`. A project that has not set one follows the
server-wide default as it changes, rather than being frozen to whatever it was
at creation. That default is the server config's `archiveRetention`
(`DISCOBOX_ARCHIVE_RETENTION` takes precedence), else `DefaultArchiveRetention`
(24h), and it reaches the reconciler through `WithArchiveRetention`.
`task dev` sets that variable to 15m, because a development tree costs as much
disk as a production one and is discarded many times a day; the setting is a
default and not a ceiling, so a project that chose its own keeps it. The
deadline derives from `StateChangedAt` and is never stored — the same reason the
source-push timeout derives its own — and is armed by returning it as
`reconcile.Result.RequeueAt`. `ScanDirty` also returns expired archives, because an archived
sandbox has converged and the generation comparison is blind to it by design, so
a lost mark would otherwise mean data kept forever.

The archive answers with that retention and the purge time it gives the
sandbox (`Service.DeleteSandbox`), so whoever archived it learns how long it can
be unarchived. Both come from `projectArchiveRetention`, the reconciler's own
resolution, so the answer and the purge cannot disagree. A sandbox already
archived answers its existing deadline, which archiving again does not extend;
any other answers a retention from now, the earliest its deadline can be once
the archive completes and stamps `StateChangedAt` (`archivePurgeAt`). A sandbox
already being purged answers no purge time.

Two rules keep archived sandboxes inert:

- The pool agent's complete sync omits them, exactly as it omits a sandbox whose
  container was lost. `ApplySandboxStateReports` hands them nothing — recording
  `stopped` would hand the reconciler drift to repair, and `ensure` would rebuild
  the container the archive just removed. All it records of one is the
  omission: its runtime state goes back to empty, unobserved, with nothing
  marked ([Two state fields](#two-state-fields-one-writer-each)).
- The pool agent refuses to start them on demand, so an exec cannot quietly
  undo an archive.

Observed state arrives on the agent's reporting channel and lands in
`observations.go`. Two rules there are load-bearing:

- A report never writes intent. Not desired state, not a generation — including
  the report that a sandbox's container is gone, which is news about the world
  rather than a change to what was asked for.
- A complete sync distinguishes "stopped" from "no container", which record the
  same runtime state. Only the second needs a rebuild, and it gets one through a
  dirty mark plus the reconciler's idempotent ensure. A sandbox the sync names
  `unread` is held by the pool, which could not read its state: it is not
  omitted, so it is not "no container", and nothing of it is written (runtime
  state, `startedFrom` and watermark stand; ADR 26-12-05-569 §2).

## A create the pool is not making yet

A pool answers a create `ErrSnapshotPending` when the box's own egress alone
restricts it and the snapshot of its plan, which holds the features it must
not provision under that restriction, is not built (ADR 26-11-25-133). It is
a wait, not a failure: `ensure` records the pool's reason as the sandbox's
provisioning progress (`waiting_for_snapshot`, `RecordSandboxProvisionProgress`,
outside the generation contract like any observation), settles nothing, keeps
the state and the generation unobserved, and requeues the create every
`snapshotPendingRetry`. The progress stamp restarts an attach's stall budget,
so the wait is bounded by the pool's ceiling and not by that budget. The
ceiling is the pool agent's, kept in its durable state, so it survives a
restart of the pool agent or the server. The stamp is written only for a sandbox still wanted at the
generation reconciled, and a pool's own progress report may replace it, as it
replaces any progress; the next retry stamps it again. This is
unlike `ErrPoolAgentUnsupported`, which records an error and retries with the
engine's backoff.

## A create on a signed-out harness warns

`CreateSandbox` and `ImportSandbox` add one warning to their answer when the new
box's harness needs a login that nothing delivers (`signedOutWarnings`, ADR
26-12-22-640 §5). A transfer imports, so it warns too. The warning names the
command that signs the harness in. It counts the box's own bindings and
environment, as well as its harness config's and its project's bindings.

- **It never refuses.** Every harness runs signed out, and the box exists before
  the check. A check that fails is logged and adds nothing.
- **It is not stored.** A later read of the box doesn't carry it, because a
  sign-in made since would make it false.
- **A harness change doesn't warn.** The console's settings card marks a
  signed-out harness in its harness row instead.

The rule itself is in
[harness configs](../harnessconfigs/DESIGN.md#whether-a-harness-is-signed-in).

## A stall is not a failure

A pool answers a power operation it lost sight of `ErrPoolOperationStalled`
(ADR 26-12-12-853): the box may come up, or go down, after all. Nothing
settles on it before its time.

- **A create** (`ensure`, `retryStalled`) is retried with the engine's
  backoff, its generation unobserved (or a rebuild's unsettled) and its state
  and failure untouched, so a box that has never run is still started by the
  create that lands, unless it was stopped in the meantime. `store.RecordSandboxStall` keeps the generation's first
  stall and its latest message; a create that lands, or is settled, clears
  it in the write that converges the generation (`updateAfterCreate`), so no
  clock outlives it into a later rebuild of that generation.
- **A teardown** (an archive's, a repair's) is retried as one not answered,
  with its teardown error and the stall recorded. A repair's teardown and its
  create share one clock: the teardown landing does not clear it.
- **The settle.** A generation still stalling `stallSettleAfter` (2 hours,
  the pool's ceiling) after its first stall is settled as an answered error
  is, with the last stall's message: the box that never came to life. Only
  a create landing counts as coming up, not a runtime report. It is apart
  from `createPoolWaitCap`, and whichever runs out first settles.
- **Slot time.** Each retry of a stalled create is a whole create, held in
  a `sandbox` reconcile slot until the pool answers it: the create has no
  server bound, and each of the pool's steps keeps its own (the apply's up
  to `placeApplyCeiling`). The slot is free between attempts under the
  engine's backoff. A create that keeps stalling can hold a slot on and off
  for the whole 2 hours, as one on an away pool can for `createPoolWaitCap`,
  and [ADR 26-11-24-783](../../../../docs/adr/26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md)'s
  bound on how long a new box waits for a slot does not hold while it does
  (ADR 26-12-12-853, Consequences). A stalled teardown's retry is bounded by
  its call budget, as any teardown's is.
- **Shown, not a state.** `RuntimeMessage` serves the stall after a teardown
  error while the row says it is current (`CurrentStall`), and a stalled
  power operation the pool reports after every other message. `DisplayState`
  reads neither, so a first create reads `starting`.
- **The other sites.** A wake's start spends its wake. A start on use and an
  explicit start answer "try again shortly", a request-run repair or harness
  change "goes on in the background" (`waitingOnPool`), each with the stall's
  message. An action's wait accepts it as "not yet", reports the stall's
  message, asks no sooner than every `sandboxStallRetryInterval`, and ends at
  `sandboxPoolHostWaitCeiling` from its first stalled answer, a clock no
  answer or progress renews, since each pass's start moves the stall budget's
  mark.
- Repair on use still keys on `failed`: a stall triggers none.

## Provisioning is measured once

`settleCreate` writes the end of a create, ready or failed. It records
`discobox.sandbox.provision.duration` only for the sandbox's first create.

The sandbox's state cannot say whether a create is the first. A sandbox that
failed or was archived returns to `awaiting_source` after a repair or an
unarchive, and it then looks like a new sandbox. The row therefore keeps
`ProvisioningEnded`, which is set once and never unset. `settleCreate` sets it
in the transaction that writes the result, and records the duration only if it
was not set before. Two reconciles of the same create cannot both record it. An
archive or a delete also sets it (`writeSandboxIntent`), so a sandbox that is
archived before its first create ends is never measured.

A request that runs a reconcile itself goes through `reconcileInline`, which
counts its failure in `discobox.reconcile.failures`. The metrics are described
in [server/DESIGN.md](../../../DESIGN.md#server-metrics).

## Two state fields, one writer each

A sandbox's existence and its power are decided by different components, so
they are stored in different columns (ADR 0034). Neither writer touches the
other's field:

| Field | Values | Owner |
| --- | --- | --- |
| `State` | `pending`, `awaiting_source`, `ready`, `failed`, `archived`, `deleted` | `SandboxReconciler`, and nothing else |
| `RuntimeState` | `starting`, `running`, `stopping`, `stopped`, `suspended`, empty | `Store.ApplySandboxStateReports`, and nothing else |
| `ErrorMessage`, `ErrorReason`, `ObservedGeneration` | — | `SandboxReconciler` |

`ready` means the container has been converged against the spec. It says
nothing about power; empty `RuntimeState` means no agent has reported yet,
which is not `stopped`. An archived sandbox is not the runtime's to report on,
so the first complete sync that omits it puts its runtime state back to empty
rather than leaving whatever it was before the archive; an unarchived sandbox
reads as not yet reported until its pool reports it (ADR 26-10-29-316).

The rule is enforced in the store, not by convention: `Store.UpdateSandbox`
omits `observedSandboxColumns` from every write. Those are the runtime state,
its anchor, provisioning progress, and what the box was made from
(`started_from`, ADR 26-11-17-316 §5). Without that rule, any caller that loads a sandbox, performs a slow
operation, and saves it back replays a stale observation. A reconcile saving
across a slow `provider.Create`, for example, would push a sandbox observed
`running` back to its pre-create value until the next 60s complete sync.

Two consequences worth stating:

- **`SandboxIsLive` takes the sandbox**, not a state string: the question spans
  both fields, and an archived sandbox is never live however it was last
  observed.
- **`displayState` is the composition** and the only thing clients should read
  (`model.Sandbox.DisplayState`). Existence answers first; the runtime axis
  fills in what the container is doing once existence is settled at `ready`.
  A recorded failure with desired `present` and runtime `running` also reads
  `running`, retaining the failure as a warning (ADR 26-11-07-519). Both running
  paths read `starting` while reported blocking provisioning is incomplete,
  or `error` if blocking preparation failed. Other power states and archive/delete
  failures keep `error`; runtime reports never clear the recorded failure.
  A repair recorded and not yet landed is `repairing`, whoever authored it, and
  answers before the failure it is repairing: recording it cleared the error
  while the row still reads `failed`.

`ErrorReason` classifies `ErrorMessage` for a client that acts on the failure
rather than only showing it, and is set and cleared with it (`RecordFailure`,
`ClearFailure`, `RecordIntent`). The one reason today is `image_unavailable`
(`failureReason`): the pool has nothing to build the sandbox's container from
(`sandbox.ErrImageUnavailable`) — a sandbox base image it cannot obtain, or a
sandbox from before bundles pinned to no platform. A retry cannot get past that and an upgrade
can, so the API reports it beside `upgrade.available` and a client offers the
upgrade. The reconciler still does not re-pin on its own (see above).

A create the pool did not take (`createNotAnswered`) is not settled: its pool's
agent is older than the server (`ErrPoolAgentUnsupported`: a route or a request
field it does not have, the window of an upgrade that ends when the pool's
reconcile replaces the agent), or the pool is not reachable
(`ErrPoolNotReachable`) and has never registered. A settled failure would
outlive either, since nothing reconciles a converged failure again. `ensure`
records why the sandbox waits as its `ErrorMessage`, keeps its `State`, leaves
the generation unobserved, and returns the error, so the engine retries the
create with its backoff, with no ceiling, until the pool takes it
(ADR 26-12-10-666). A pool that has served before is not this, however
unreachable its agent: its create is retried under a cap
([below](#creation-while-pool-health-is-unknown)). Each attempt holds a
`sandbox` reconcile slot for the provider's wait for the host, so the type's
slots are partitioned by pool (`store.SandboxPoolKey`): one pool takes at most
half, and one pool that stays down cannot stall every other pool's boxes.

`ensure` creates the container and does not start it. The exception is a
sandbox that has never run — `pending`, or `awaiting_source` resuming after its
push — because asking for a sandbox means asking for one that runs.

A stop made before the first create converges cancels that start. The stop is
written to the row (`StoppedBeforeRun`) in the transaction that admits it. The
stop therefore counts even when the pool holds nothing to stop yet, and it
succeeds then too.

- **The create.** `startsOnCreate` reads the column and `WakeEpoch` from the
  primary database shortly before each create is sent. If the column is set,
  the create does not ask for a start, and the sandbox becomes `ready` and
  stays stopped. Otherwise the create carries the epoch.
- **A create that a stop overtakes.** The pool checks a create's epoch as it
  checks a fenced start's (above). If a stop or a start has moved the epoch,
  the pool refuses the create before it makes anything
  (`ErrStartNotAuthorized`). `ensure` settles nothing, and the retry reads the
  row again. One retry normally ends it. An attempt holds its reconcile slot
  for one request to the pool and one question back to the server, because the
  pool asks before it does any work. The pool gives the same answer when it
  cannot ask the server. That needs no cap of its own: the pool asks over the
  connection its status reports use, so a pool that cannot reach the server
  stops reading as ready, and the create then waits under the cap for a pool
  coming back. The log records each refusal.
- **What clears the column.** A start, a restart, or a repair clears it when it
  is admitted. An archive or a delete clears it, and so does the first create
  when it lands or is settled as failed (`settleCreate`). The stop belongs to
  the create it interrupted, so it must not hold down a sandbox that later goes
  back to waiting for its source.
- **A start before the pool holds the sandbox.** It succeeds when it clears the
  column, because the create then starts the sandbox. Any other start of a
  sandbox still being created is refused with a 409, as above. A create sent
  without a start may be under way when that start clears the column.
  `ensureSandboxCreated` reads the column again after such a create and sends
  the create again if a start cleared it.
- **A create that is backing off.** A start or a restart that clears the column
  marks the sandbox dirty in the same transaction (`cancelSandboxWake`). The
  create is then due at once. Without the mark, a start that answered success
  could wait up to five minutes for the retry.
- **A sandbox still owed its source.** A start or a restart is refused before
  it is admitted. It clears nothing and leaves the epoch as it was, so it can't
  cancel the start that a client on the origin host sends after it delivers the
  source. The delivery does not clear the column, so a stopped sandbox stays
  stopped. The start that `discobox start` sends after the delivery runs it
  ([ADR 26-12-22-301](../../../../docs/adr/26-12-22-301-a-start-that-delivers-a-stopped-boxs-source-also-starts-the-box.md)).
- **A start that a newer instruction superseded.** `cancelSandboxWake` compares
  the epoch before it writes the column, so the start does not take back the
  stop that superseded it.
- **A runtime that has already run.** The container of a sandbox waiting for its
  source is usually running, and a stop leaves it stopped. A create does not
  start a runtime that has run, whatever the column says
  ([pool-agent](../../../../pool-agent/DESIGN.md)). Only a start instruction or
  a use starts it, so a delivery alone does not.
- **An action.** It does not clear the column. It waits for the create to land
  and then has the pool start the sandbox, as it does for any stopped sandbox.

A rebuild after the container was lost stays stopped until something uses it,
and the pool agent starts it when that happens. A container that the pool agent
itself removed for a rebuild is different. The pool agent starts the new
container if the old one was running, because a replacement keeps the power
state of what it replaces
([pool-agent](../../../../pool-agent/DESIGN.md#sources)).

See [ADR 0017](../../../../docs/adr/0017-resource-state-is-desired-and-observed-with-no-operations.md)
§§9–13.

## State changes are a stream

A project's sandbox state changes are served as server-sent events
([ADR 26-10-29-316](../../../../docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)),
by the hand-wired `GET /api/projects/{projectId}/events` (`internal/server`).
The store writes the events with each change ([`store/DESIGN.md`](../../store/DESIGN.md#sandbox-events));
this package owns where a client stands in them (`events.go`):

- A sandbox principal's stream leaves `rejections` out of every event: a
  refusal names a secret and a host, and is a person's to fix. It is deleted
  from the stored JSON, so the rest goes as written
  ([ADR 26-12-02-358](../../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md) §3).
- `OpenSandboxEvents` takes the client's cursor. None is a replay of the
  project's current state, every sandbox's latest event, and then each change.
  A cursor at or past the watermark is every event after it. One before it,
  or past the head, is a `reset`, which carries no ID, and then the replay.
- `Cursor` is where the stream stands, which is past its last event after a
  replay, and while the project is quiet: a read that comes back short has
  seen every event of the project up to the head read before it. The handler
  sends it as an ID-only event, so a client never holds an ID retention
  passes while it is connected. A replay always ends with one, even where it
  equals the replay's last event's ID: it is how a client knows the current
  state has all arrived (ADR 26-11-01-560 §3).
- `Next` reads what the client has not had, and the handler polls it every
  500ms. It reads the watermark after the events, so a prune that lands while
  a client tails is a reset rather than a gap.
- The replay goes on from the head read before it, or its last event if
  later. Everything committed after it has a higher `Seq`, so nothing between
  the replay and the tail is lost.
- Retention is the `sandboxEventPrune` reconcile resource: it removes what is
  more than 24 hours old and not a sandbox's latest, and arms itself for the
  next event to come due. Nothing else marks it, so once nothing is due its
  scan is what finds the next event that is. After a prune that removed
  events, SQLite's freed pages go back to the file (`store.ReclaimFreePages`),
  in passes that leave the write connection free between them; a failure is
  logged and does not fail the prune. A prune that took 200ms or more
  (`slowSandboxEventPrune`), not counting those passes, is logged at Info, so a
  database stall can be lined up with it. The time includes any wait for the
  write connection. A quicker one that removed events logs at Debug, because a
  prune runs each time an event ages out.

Each event carries the sandbox's listing projection
([ADR 26-12-07-186](../../../../docs/adr/26-12-07-186-sandbox-events-carry-a-listing-projection.md)).
An event's `name` is the listed name, the one `discobox ls` prints, never
with the activity (see Name and activity below). A client seeds rows from the replay, replaces a row on create or update,
and removes it on delete. Reset clears the cache before replay. The ID-only
frame marks the end of that replay, including for an empty project. A
historical event can lack `createdAt`. A current snapshot includes it.
A sandbox with project API access sees the same listing fields as on the
project's list route, on both replay and live events. Event snapshots strip credential-bearing Git URL userinfo
and omit individual provenance fields over 128 KiB encoded so existing SSE
readers can consume them. The OpenAPI
`SandboxEventData` schema documents the fields.

## A discobox is portable

`transfer.go` moves a discobox between servers (ADR 0123). Export and import are
the two halves, and between them they have one rule everything else follows
from: **what travels is what a container rebuild already preserves**, so an
import is the ordinary create against a restored tree — the unarchive path — and
not a second way to bring a sandbox into being.

| | Route | Shape |
| --- | --- | --- |
| `ExportSandbox` | `GET .../sandboxes/{id}/export` | streams `manifest.json` + `tree/` + `SHA256SUMS` as one tar |
| `ImportSandbox` | `POST .../sandboxes/import` | consumes one, answers with the sandbox and its warnings |

Both are hand-wired in `internal/server/sandbox_transfer.go` rather than
declared in the OpenAPI contract, for the reason the git proxy is: the body is
an unbounded opaque stream. The archive format is
[`internal/sandboxexport`](../../sandboxexport), read and written by the server
alone, so the CLI only ever moves bytes.

A `.dbox` whose `SHA256SUMS` is missing or does not match surfaces from
`Provider.ImportTree`, because the tree is streamed to the pool as it is read,
and is answered as a 400 about the archive rather than an error about the pool
(ADR 0123 §8). No row is created: the failure lands before `createSandboxIntent`.

- **The manifest carries `model.SandboxManifest` whole**, not a chosen subset.
  That struct is already the complete answer to "does this describe the
  container?", so a spec field added there travels from the day it is added.
  Two of its fields are not taken as they arrive: `HarnessConfigID` is cleared
  on export and resolved by slug on import — an import's `--harness` by slug,
  name or ID — because an ID names a row on one server and nothing on another; and its harness pins — `Bundle`/`BundleDigest` — and its platform are re-pinned
  to the destination's, exactly as a create takes them from there. The pins
  cannot come from the archive — `buildCreateOptions` reads `RunCommand`,
  `Files`, `Volumes` and `Env` off the harness config row, so a bundle from one
  harness and a command from another is a container that starts and a harness
  that does not.
- **A transfer stays on its platform** (ADR 0145 §8). The manifest records the
  sandbox's platform — its pool's, for one not placed since platforms were
  recorded. Import refuses, with 409 and before the upload, a destination pool
  of another platform — its harness rules none out, and a darwin or windows
  machine pool is one — and passes the platform to
  `Provider.ImportTree`, whose placement checks the pool it lands on — waiting
  for one that has not reported yet, and refusing one that never declares a
  platform — before the tree is read. An archive
  from before platforms names none: it is a Linux container's tree, so a pool
  of another OS refuses it, and the sandbox it becomes takes its Linux pool's
  platform, of whatever architecture, when it is placed.
- **`Origin` travels beside the manifest.** It is a fact about the client, not
  the server, and a move does not change which machine's checkout the discobox
  belongs to. Two things need it: `OriginKey` is re-derived from it, which is
  what makes `discobox ls` in that repository list the moved discobox; and
  `buildCreateOptions` gates the per-source data key on it, so an import
  without it comes up with the primary's `/.discobox/data-per-source/<slug>`
  private to the discobox (see `pool-agent/DESIGN.md`) rather than the
  source's shared data, and its references' absent.
- **No secret value ever enters an archive.** Bindings travel as
  `{env, secret name, sshIdentity, raw}` — an SSH identity with no `env`;
  anonymous secrets (minted from an inline value, referenced only by ID) do
  not travel at all. On import, each binding resolves against this project's
  secret of that name and is shaped and checked as a person's create
  (`resourcesecrets.ShapeChecked`), an SSH identity only of an SSH key. One
  the archive says was raw is never recreated raw — handing a discobox the
  value itself is a person's choice here, never an archive's — but by
  sentinel (an SSH key's as its SSH identity), with a warning naming the
  `secret bind --raw` that would hand it over again. What cannot be matched or is refused is a
  `Warnings` entry rather than a refusal, and `Bound` lists an SSH identity
  as `SSH identity: <secret>`.
- **Export refuses a running sandbox** here and again in the pool agent. The
  agent is the authority — it can see the container, while this can only see
  what was last reported — and the row-level refusal exists for the message,
  since the control plane knows the discobox's name and "stop it first" is
  worth saying before two network hops rather than after them. The `--stop` the
  CLI offers is the caller's, not something taken on their behalf. An archived
  sandbox exports fine: it is a tree with no container, which is exactly the
  shape an export reads.
- **Export passes the sandbox's pins** (`sandboxDelivery`) to
  `Provider.ExportTree`. The tree is read by the export mode of the agent it
  is pinned to, and an archived sandbox, or one whose create failed, has no
  container left on the pool to name it (ADR 0129 §1), so the pool records
  the pins it is sent. Not the current agent: that agent did not write the
  tree.
- **Import restores the tree before the row exists**, and refuses before it
  restores. The row is what wakes the reconciler, so the order is: resolve pool,
  harness and every secret binding — which is everything that can say no — then
  `Provider.ImportTree`, then `createSandboxIntent`. Nothing between the upload
  and the write reaches the store except the name index, which closes a race
  two concurrent imports could otherwise win together. Refusing after the
  upload would charge the user a whole workspace for a 400, and in a transfer
  the source is already stopped. There is no new lifecycle state and no
  completion call — see ADR 0123 §3 for why parking was rejected, and for what
  an import that dies in the middle leaves behind.
- **An imported source keeps its exported delivery** and is stamped
  `SourceDeliveredAt`. `resolveSourceDelivery` is deliberately not run: delivery
  is already written into the bytes that were restored, and re-deciding it would
  either contradict the tree or park the sandbox waiting for a push nobody will
  make (ADR 0123 §4).

`transfer` is a client-side pipe between two servers' routes, not a
server-to-server copy; the CLI holds both credentials and the reachability
(ADR 0123 §6). A completed move archives the source (ADR 0022 §2), so it is
recoverable and collected by the project's ordinary retention; it is complete
once the new discobox is running, and one that does not start leaves the
source stopped, since a machine pool refuses some trees only when it places
them. A transfer to
the server the discobox is on is the same pipe, between two pools of its
project (ADR 26-12-08-382 §6): it needs `--pool` naming another pool, and
`--name`, since the archived source keeps its name until purged and the name
index counts it. The CLI refuses both, and a name the project holds, before it
stops the discobox. The moved discobox is a new one — a new ID, and no parent
link, which an archive does not carry — so a parent adopts it again.

## Created by a discobox

A discobox may create discoboxes through the discobox API, in the sandbox role
([ADR 0140](../../../../docs/adr/0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)).
What it creates is created as the user who created it (`auth.ActingUserID`),
and it may give the new discobox project secrets it was delegated — use
bindings made in the create's own transaction, each a child of a delegate
binding covering it (see the secrets package's
[DESIGN.md](../secrets/DESIGN.md#a-discobox-created-with-secrets)). It may not
give inline secrets, which put a value inside the new discobox where anything
in it could read it. A create may set `DiscoboxAPI`, whether the new discobox
may call the discobox API at all; a discobox creating one may set it only when
it has it itself, and only a person changes it later
([ADR 26-10-27-880](../../../../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
§9). The flag is not confined to the credentials its holder was given: a
discobox with it may create discoboxes on any harness config in the project,
and each runs with that harness config's credentials. Like the egress level it
has its own setter (`store.SetSandboxDiscoboxAPI`) and is never written by a
whole-row save.

The new discobox records its immutable creator (`CreatedBySandboxID`) and
starts with it as its parent (`ParentSandboxID`). Authority reads the parent
(ADR 26-11-03-970): source delivery, terminals, power, repair, upgrade, archive,
meta, services, ports and answering the child's credential requests within the
parent's delegations. Authority is one level deep; credentials never move with
it. Every write or send still requires the child's effective egress to be
covered by the parent's. Parent and creator are outside the manifest and a
whole-row save writes neither.

### Adoption and release

`adopt <box> --reason` files an `AdoptionRequest` through the sandbox role and
waits. Only a person approves or denies it, through the inbox. Requests retain
the requester, child, justification, replaced parent, decision, decider and time
even after a sandbox is purged. One pending request per requester and child is
returned on repeated filing.

The store holds the project's row lock across validation and parent writes,
including release and purge cleanup. Filing and approval refuse self, ancestors,
cross-project targets, archived or deleting children, a requester without
`DiscoboxAPI`, and a child already led by it. Approval failures leave the request
pending with 409. Re-parenting needs only the person's approval, with the old
parent named. Release clears the parent, by that parent without an egress
check or by a person. Purging a parent clears its children in the same transaction;
archiving it does not. Each parent change records a sandbox event.

The approval read projects the current parent, child and requester names and
whether effective egress makes the child read-only. The dialog names every
capability and says when writes and sends will be refused. No binding, grant,
secret or passthrough policy changes in adoption or release.

It may not create one that can reach a destination it cannot
(`refuseWiderThanCreator`, [Proxy policy](#proxy-policy)): the new discobox's effective
policy, merged from the project, the pool and harness it names, and the level
in the body, must be covered by the creator's as it stands.

## Proxy policy

What a discobox's pool proxy holds for it beside its sentinels is its proxy
policy: its effective egress policy, below, and its project's gateways
([ADR 26-10-16-470](../../../../docs/adr/26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md)),
which `ListProjectGateways` reads as they stand. Both are delivered together,
the same way (`proxy_policy.go`).

A discobox's effective egress policy is the merge of four levels — its
project's, its pool's, its harness config's (with the hosts the harness bundle
declares), and its own `Sandbox.Egress` — by the rule in
[`proxy/egress`](../../../../proxy/egress): restricted when any level sets
`denyByDefault`, and then reaching the union of the allow lists
([ADR 26-10-01-032](../../../../docs/adr/26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)).
Its passthrough hosts, whose `CONNECT` the proxy splices unread, are the union
of the levels' for a discobox a person created, and its own level's alone for
one a discobox created (`CreatedBySandboxID`), restricted or not
(`egress.Effective`)
([ADR 26-10-31-819](../../../../docs/adr/26-10-31-819-an-egress-policy-may-pass-a-hosts-connect-through-unread.md)).

- **Merged, never stored.** `store.EffectiveSandboxEgress` reads the levels as
  they stand whenever it is needed: into `CreateOptions.Egress`, into each
  push, for the creator check, and in the sandbox role's authorizer, which
  holds a discobox's writes to another to discoboxes within its policy
  ([auth](../../auth/DESIGN.md)). No copy exists to go stale.
- **A create also carries the provisioning policy.** `store.ProvisionEgress`
  is the same merge without the sandbox's own level, sent as
  `CreateOptions.ProvisionEgress`: what a pool provisions a sandbox's platform
  and harness under on no sandbox's behalf, as it builds a snapshot of them
  ([ADR 26-10-16-423](../../../../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §8). It rides the create alone; the next create of the plan carries a
  changed one, and a snapshot is keyed by it. It passes nothing through:
  provisioning is no box a person chose passthrough for.
- **A discobox holds passthrough to its own.** A create from the sandbox role
  may give the new discobox only passthrough hosts the creator's own covers
  (`refuseWiderThanCreator`), and an update from it — which the sandbox role
  reaches for a discobox it leads and does not reach less than — may change
  that discobox's passthrough and nothing else, within the caller's
  (`refuseSandboxRoleUpdate`). A person sets any level to anything.
- **Passthrough is sent only when there is some.** A pool agent that predates
  it refuses a policy with a field it does not know; a sandbox with none is
  pushed what it was before, and a push with some is refused by such a pool
  until it moves onto the current agent, which keeps intercepting meanwhile.
- **A create carries it; a push delivers every change.** A level change —
  project, pool, harness config, or a sandbox's own — or a change to the
  project's gateways marks the `sandboxProxyPolicy` resource of every sandbox
  in its scope that is meant to exist (`MarkProxyPolicyChangedTx`), in the
  transaction that writes it. Its reconciler (`sandboxProxyPolicyReconciler`)
  sends the merged egress policy and the gateways alone through the
  provider's `Update`; gateways are always sent as a list, empty when there
  are none, so one removed is taken away. It is separate from the sandbox's own reconcile on
  purpose: it reaches a settled failure, which ensure skips, and an
  unreachable pool is the engine's retry, never a failure recorded on the
  sandbox. A sandbox its pool does not hold yet settles it: its create
  carries the policy. One with no runtime state is still asked of its row's
  pool, which holds it when a create made it but lost its answer.
- **Delivery slots are shared across pools.** Proxy policy and sentinel
  delivery each cap a pool at two concurrent updates per server node. The
  engine looks up the sandbox's pool assignment when claiming either job,
  including marks persisted before the cap was introduced. Failed updates
  use the engine's per-row retry schedule.
- **Usage routes ride the same push.** The routes the sandbox's harness
  config declares for counting model tokens (`ImageUsageRoutes`, ADR
  26-12-01-953 §3) are sent with the create and every policy push, always as
  a list so a removed route is taken away, and only to a pool whose agent
  declared `usageRoutes` (`poolAgentClient.takesUsage`); one that predates
  them is sent none. A pool's declaration flipping marks the push of its
  sandboxes (`MarkPoolProxyPolicyTx`); a harness re-snapshot that changes the
  routes marks it as an egress-host change does.
- **Every create is followed by a push.** `updateAfterCreate`, the write
  that ends each create attempt, failed ones included, marks the delivery in
  its own transaction, so a push merged before the create, and taken by the
  pool first, cannot be the policy left in force. It is marked with that write
  and not before it, because that write saves the provider state the push
  finds the pool by.
- **Every start is followed by a push of the whole record.** A pool keeps a
  sandbox's sentinels, egress and gateways only in its proxy's files, a start
  never carries them, and a sandbox missing them runs with no secret swapped
  and unrestricted. So the transaction that records a state report of a
  sandbox coming up (`cameUp`), however it was started — a person's start, a
  wake, the pool's own start on use — marks both deliveries,
  `sandboxSentinels` and `sandboxProxyPolicy`: a record the pool lost is whole
  again at the next start, not the next rebuild (#314). The marks are drift
  (`MarkDirtyDriftTx`), so a delivery that keeps failing keeps its backoff
  however often the sandbox starts.
- **A level is written by itself.** `store.SetSandboxEgress`,
  `SetProjectEgress`, `SetPoolEgress` and `SetHarnessConfigEgress` write a
  level and nothing else, and the whole-row saves of those rows omit it: a
  level change moves no generation, so a writer that loaded the row first
  would otherwise put the old level back.
- **Not in the manifest.** The manifest's fingerprint rebuilds the container,
  and a policy change must not.

The policy also carries the addresses the sandbox may reach (`destinations.go`,
[ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §6). It is public addresses and the operator's
`providerEndpoints` only, when the pool's provider runs on the server's machine
(`ProviderManager.RunsOnServerHost`) and either the provider is a copied default
or a person holds a role in the project. A pool agent that does not declare
`destinationRules` is not given such a sandbox: its create is refused, and its
update sends the parts the agent takes (an egress narrowed, a gateway removed)
and then answers `errDestinationsNotTaken`, so the rule not delivered shows as
the sandbox's error and is tried again.

## Box size

A create's `cpuVcpus` and `memoryBytes` are resolved field by field, its own
else its pool's default, and stored with the box (`size.go`, ADR 26-11-23-445
§2). On a provider whose boxes share one VM sized from the pool's size, that
size is the VM's and no box's default: an unset box has the whole VM. An
import asks for no size, so it takes its new pool's default: the archive's
size was resolved against the pool it left. The
stored size is spec: in the fingerprint when set, sent to the pool on every
create, and returned on the box's read. A pool's later change reaches new
boxes only. A field the provider does not act on is refused with a 400
naming it, the provider instance and its type, and on a provider whose boxes
share one pool VM a field larger than the pool's own (§§6, 7). See
[Box Size](../../../providers/DESIGN.md#box-size).

## Name and activity

`Sandbox.name` is what a sandbox is called, computed on the server
(`model.Sandbox.ListedName`, `sandboxmeta.Name`) so `discobox ls`, the console,
and any other client agree
([ADR 26-11-19-075](../../../../docs/adr/26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)
§2). It is the name in the sandbox's meta when one is set
([ADR 26-10-12-026](../../../../docs/adr/26-10-12-026-a-sandboxs-name-is-meta-and-renaming-it-is-a-meta-write.md)),
else the window title the primary terminal last set, else the configured name,
else the sandbox ID. The window title says what the box is or is about (Claude
Code's is the session's title); a set name is what a person or the agent chose,
and replaces it. The same name is what a sandbox event carries, so `discobox
events` and `discobox ls` call a box the same thing
([ADR 26-12-01-572](../../../../docs/adr/26-12-01-572-an-event-names-a-box-as-its-listing-does.md)).

`Sandbox.activity` is what the work is doing (`model.Sandbox.Activity`,
`sandboxmeta.Activity`; 075 §3): the msg the primary terminal's program last
reported over OSC 7501. A harness reports one while it works or waits on a
person, none while idle. It is sent only while the sandbox is running: a
stopped one keeps its last report, which describes nothing happening. It
is never part of `name`, so a name copied from a listing keeps resolving while
the program works. Title and msg are both read from the newest primary session
(`programstatus.PrimaryTitleAndMsg`).

`Sandbox.displayName` (`model.Sandbox.DisplayName`) is the two joined as
`name: msg` (`sandboxmeta.Title`;
[ADR 26-10-31-618](../../../../docs/adr/26-10-31-618-a-sandboxs-name-is-followed-by-what-its-program-reports.md)),
kept on the wire for a deprecation window (075 §5), for readers of the joined
form, such as a script reading the JSON. Not for the CLIs from before `name`: they decode responses
strictly and refuse the new fields before reading it. Nothing in this
repository reads it; the console's adoption card names its boxes by `ListedName`
too.

It reads the name from the `meta_name` column and the title and msg out of the
newest primary session in the last stored agent status
(ADR 0030) — nothing is woken to name a listing — and it is display only. `config.name` is left untouched beside it: it
is the handle the sandbox was created with, and `UpdateSandbox` still edits it.
A rename is not that edit. It is a meta write (below) that names `name`.

## Meta

A sandbox's name, description and tags live in the sandbox, in its meta file,
and the row holds a copy (ADR 0136, ADR 26-10-12-026): the `meta_name` and
`description` columns, `tags`, and `meta_observed_at`, stamped on the sandbox's
clock. Each is optional there and on the wire. A name or description that is
unset is left out of `Sandbox.meta`; `tags` is always sent, empty or not, for
clients generated while the schema still required it. `UpdateSandboxMeta` carries
a change to the sandbox agent (`PATCH .../meta`, as `exec:write`) and records
what it answers; the status report (pools) records what the file holds. Either
write lands only when newer, and both are observed columns `UpdateSandbox`
omits. A create's meta name (`config.metaName`, never `config.name`, the
handle; ADR 26-11-16-207), description and tags are checked as a meta change
is, the name normalized, and written to the row unobserved, so its first
listing carries all three (the name as `name`) and its created event
the name and the tags (an event carries no description, ADR 26-10-29-316 §1,
ADR 26-12-01-572 §2);
until the first report they are the create-time ones, which the reconciler
also hands the pool as the seed for the file. The sandbox agent
seeds the file only when it has none, so a later edit inside the box survives
every restart and re-create. `ListSandboxes`
filters on the recorded tags in Go. Export writes the copy into the spec and
import restores it unobserved; the file itself travels in the tree.

## Source delivery

Each materialized source also receives an opaque source-data key before the
provider boundary. It is the origin-key derivation (`originkey.Of`) applied to
the client host ID and that source's normalized `GitSource.Root()`, which makes
the primary source's key the sandbox's origin key (`model.SandboxOriginKey`,
ADR 0111); source-code references get independent identities from their own
roots. An
incomplete host/source identity opts out rather than sharing under an ambiguous
key. The pool runtime uses the key only to select durable pool-local storage and
exposes that storage inside a sandbox by source slug; no control-plane or
runtime component interprets its contents. The keys are folded into the
create's spec fingerprint (`sourceDataFingerprint`), so a container built
without those mounts is rebuilt.

Every Git source of a sandbox is delivered into its pool's cache of
Git, and nothing chooses between deliveries
([ADR 26-10-10-545](../../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
§1). `resolveSourceDelivery` records that on each source at create — the
primary `Source` and every `SourceCodeReferences` entry alike — as
`GitSource.Delivery = cache` and a `GitSource.CacheKey`. Both are the server's
record: a create that names a delivery is refused, and a cache key a client
sent is replaced. The server never runs Git. The pool pulls remote sources over HTTPS
alongside create (ADR 26-10-23-948): anonymously, or through its proxy with
the box's one git route binding for the remote (ADR 26-12-21-520 §2); `SourceDeliveries`, outside the manifest,
records pending pulls and their results by source slug. Only new creates opt
into these pulls; older rows keep their previous client delivery behavior.

`sourceCacheKey` names the pool cache, through `sourcecache`:

| The source | The key |
| --- | --- |
| Has a remote | `remote/<host>/<path>`: the remote, normalized (`sourceref.NormalizeRemote`) |
| Has none, and its client reported a host identity | `directory/<sourceDataKey>` |
| Neither | `sandbox/<sandboxID>/<slug>`: a cache of its own, removed with the sandbox |

- A remote-URL source's remote is its `URL`; a local checkout's is the
  `UpstreamURL` its client reported (`sourceRemote`). A value that is not a
  network remote — a path, `file://`, a pool's origins host — is no remote.
- The host identity is deliberately not part of a remote's key: every member of
  a project shares one cache per remote on a pool (§2).
- A sandbox creating a discobox is treated the same. Its origin and its remote
  are its own claim, and that is harmless: the pool holds a sandbox to what it
  sends and what its own namespaces reach, whichever cache it names (§7).

`GitSource.NoLocalRepository`, `NoLocalCommits` and `NoLocalGitDirectory` are
still recorded facts about the client's filesystem, and decide nothing here.
Only `NoLocalRepository` matters later: its commits are gone once that create
is over, so a client cannot deliver it again
([ADR 0045](../../../../docs/adr/0045-a-directory-with-no-repository-is-delivered-by-push.md)).

Sandboxes created earlier keep their recorded delivery, and it keeps its
meaning: `push` is a bare repository the pool made for that sandbox, which a
client pushes into; `clone` is a source the sandbox fetched itself. Nothing
rewrites them (§8).

`clientDeliveredSources` is what a sandbox waits on: every `cache` and `push`
source, and — only while the sandbox has never run (`sandboxHasNeverRun`) — a
local source recorded as `clone`. That last one was served live from the
developer's Git directory, which no pool does now, so one that has not cloned
yet has nothing to clone until a client pushes.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Server
    participant P as Pool agent
    C->>S: create (origin, checkout.commit)
    S->>S: delivery = cache, cacheKey
    S-->>C: sandbox
    par delivery
        loop every client-delivered source
            C->>S: pin (refs and the object each names)
            S->>P: proxied pin, naming the cache
            opt the cache lacks something
                C->>S: git push --atomic (branch, snapshot, remote's refs)
                S->>P: proxied git-receive-pack
            end
        end
        C->>S: complete-source-push (confirms every source's commit)
    and provisioning
        S->>P: create
        opt no delivery reported yet
            S->>S: state = awaiting_source
        end
    end
    S->>P: create again → namespace HEAD → sandbox clones → settle
    P->>P: start harness
```

A delivery does not wait for the sandbox (§3). Its route names the sandbox and
the slug, the proxy names the cache, and the pool needs nothing else, so the
client delivers while the image is pulled. `CompleteSandboxSourcePush` is
therefore accepted for any sandbox still owed its source that has never run —
`pending` as well as `awaiting_source` — and a sandbox whose delivery is
reported before it is provisioned never parks. Any other state is refused: a
completion there would restart a sandbox out from under whatever runs in it.

The push transport is the sandbox Git proxy
(`internal/server/sandbox_git_proxy.go` → `pool-agent/githttp`); delivery adds
no transport of its own. Each source has its own origin there, addressed by
its slug: a namespace of a cache, or a repository of its own.
The commit is fixed at create in `Checkout.Commit`; `complete-source-push` only
confirms it, and a mismatch is refused.

Completion is recorded per source in `SourceDeliveries`. A client may report a
subset of sources at their immutable checkout commits; unknown slugs and
mismatched commits are refused. Repeating the same report is idempotent, even
after the sandbox starts. `SourceDeliveredAt` records when the last source
arrived, whether by a pool pull or a client push. Until then the sandbox stays
parked. The additive nullable JSON column needs no backfill: old sandboxes
continue to use their existing `SourceDeliveredAt`.

`POST …/sources/{slug}/pull` has the pool pull a remote source, anonymously
or with a user's credential lent for that one request. When one of the box's
git route bindings covers the remote, the pool pulls with that binding
instead, and drops a lent credential. The service reads the
source from the sandbox and forwards it with the credential in memory; neither
is accepted as source metadata from the caller. Sandbox callers may push and
may pull anonymously, but cannot lend credentials. What the pull is depends on
the source
([ADR 26-11-24-142](../../../../docs/adr/26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
§4):

- **Owed** (after an anonymous pull reported `needs_credential`): the
  delivery, answered `202` with the sandbox; a refused credential is `401`.
- **Owed and bound**: a source the pool pulled with one of the box's git
  route bindings, or did not pull because two qualified, has `bindings` in
  its delivery record
  ([ADR 26-12-21-520](../../../../docs/adr/26-12-21-520-a-boxs-first-source-pull-is-authenticated-by-a-git-route-binding-through-the-pool-proxy.md)
  §4). It may be asked for again whatever its status, and the pool decides
  again from the bindings it holds now. A pull that is bound again and fails
  is `424`, with a message naming the binding and the remote's answer
  (`sourcecache.Delivery.BoundFailure`). The status is its own so a client
  can tell it from a `409`, which sends a client to fetch on its machine. The server does not refuse a lent
  credential here: the pool drops it while a binding covers the remote, and
  uses it once none does.
- **Delivered**: a **refresh** (`Provider.RefreshSource`), answered `200`
  with the pool's result — `refreshed` and the refs it moved,
  `needs_credential`, `unreachable`, `missing_branch` or `binding_conflict` —
  every one an answer, not an error. A refresh the pool made with a git
  route binding names it in `bindings`, and a client neither lends for nor
  fetches a bound refresh that failed (ADR 26-12-21-520 §5). `branch` narrows it to one of the remote's branches.
  It writes only the namespace's `refs/remotes/origin/*` and tags, never its
  branches or the delivery state. A source from a client's directory, one
  delivered before pools cached Git, and an archived box are refused.

Waiting is bounded (`sourcePushTimeout`, 30m): `StateChangedAt` anchors the
deadline and the reconcile returns it as `reconcile.Result.RequeueAt`, which
wakes the sandbox to fail it.
The anchor is stamped only on a real state change, so neither a reconcile that
re-parks nor a repeated runtime report can push the deadline out.

Both deadlines are returned rather than marked. A reconciler that marks its own
resource can never settle — see the engine's
[self-marking rule](../../reconcile/DESIGN.md#self-marking).

See [ADR 0001](../../../../docs/adr/0001-sandbox-origin-and-remote-source-push.md).

## Runtime loss

A sandbox whose container disappears is reported by omission from the pool
agent's next complete sync. The service records the observed state, marks the
sandbox dirty, and the reconciler rebuilds the container from the persisted
spec — leaving it stopped, because nothing has asked for it to run.

Duplicate reports, reports from a pool the sandbox has left, and reports older
than the recorded watermark are no-ops.

## Image-backed harnesses

A sandbox selects a persisted image-backed `HarnessConfig`. The selected image
overrides a caller-supplied generic sandbox image. Providers receive only the
harness identity and project-configured non-secret file overlay; run, relaunch,
and static file metadata stay inside the image.

Every sandbox is a run sandbox: there is no harness mode (ADR 26-11-02-152 §2).
Nothing gates a create, a harness change or an import on the harness's
declared credentials: one nothing binds leaves the harness signed out, to be
signed in inside the box and saved back, or signed in from a client. See
`resources/harnessconfigs/DESIGN.md`.

Secret assignments commit in the same transaction as the sandbox row and its
dirty mark (`createSandboxIntent`): the mark wakes the reconciler on commit, so
a reconciler that could observe the sandbox without its assignments would
launch it with no secrets. The container's environment would keep the miss
for good — assignments are deliberately excluded from the spec fingerprint
(see `SandboxManifest.Fingerprint`), so late-arriving rows never read as drift
and nothing rebuilds it — and the proxy would hold no sentinels for it until it
next came up. For the same reason the reconciler fails the reconcile when it
cannot read the assignments or the harness config, rather than degrading to a
secretless launch.

A sandbox's assignments are its effective use bindings, materialized
(`materializeSandboxSecrets`, ADR 26-10-27-880 §2): one row per variable,
naming the binding that delivers it — the sandbox's own, else its harness
config's, else the project's. A row for a variable nothing binds any more is
removed; one whose binding moved to another secret is repointed, keeping its
sentinel unless the new secret's format differs; a newly bound variable gets a
new sentinel. The create materializes in its transaction, after storing the bindings it was
given (inline secrets become an anonymous secret routed to their host or `*`
and a use binding, both written in that transaction, so a failed create keeps
no value); `ensure` materializes again before building the create
options, catching what changed while the sandbox was down.

A raw binding ([ADR 26-10-27-840](../../../../docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md))
materializes the same way, its row carrying the delivery (`SandboxSecret.Raw`).
Its sentinel is only the pool's handle for the value: every send of the set
(`sentinelDelivery`) puts it in `RawSecrets`, with its grants in
`SentinelGrants`, never among the sentinels or in the secret environment, and
a harness run in the sandbox (`AssignSandboxHarnessSecrets`) is never handed
it. `RawSecrets` is sent only when there are any, so
a pool that predates them is not sent a field it would refuse.

A change to a binding, to a secret's routes (ADR 26-10-02-924), or to the
value behind a sentinel (#1022), is delivered level-triggered by a reconciler
of its own, `SentinelReconciler`
(`sandboxSentinels`, keyed like the sandbox): the write marks every sandbox it
reaches in its transaction (`MarkBindingHoldersDirtyTx`,
`MarkSecretHoldersDirtyTx`), and the reconciler materializes the sandbox's
bindings and sends its sentinel set with each sentinel's grants
(`store.SentinelGrants`, ADR 26-11-03-329 §3) — one for the binding its row
was made for, then one for each addition stacking on it, each its route lists
and its expiry; every sentinel has one, an empty list sending it nowhere — as
a provider `Update`. A row is made for the variable's plain binding, else the
addition that lapses last, so an addition coming or going repoints the row and
keeps its sentinel. The pool provider sends the grants to a pool whose agent
declared it holds them (`Pool.SentinelGrants`) and each sentinel's first
grant's lists, as `sentinelRoutes`, to one that has not: an addition is not in
effect there, and nothing it would refuse whole is sent. Each sentinel's value
generation (`store.SentinelGenerations`, `Secret.ValueGeneration`) rides with
the grants to a pool whose agent declared it takes them
(`Pool.SentinelGenerations`): a write that replaces a secret's value — an
update, an answered refresh request, a sign-in over the login it replaces —
marks the secret's holders, and the pool drops the value its proxy holds of
the old generation, which would otherwise be what the next request spends
until its cache lapsed. A renewal in place keeps the generation and marks
nothing. `sentinelsStale` compares the generations a send carried as it
does the grants. Each grant carries its mark, its binding and that binding's revision
(`model.SecretBinding.Revision`, a counter every update advances), to a pool whose agent
declared it takes them (`Pool.SentinelGrantMarks`): what its credentials
broker looks for in what its proxy applied before it reports a granted
credential as delivered (ADR 26-12-04-514 §2). `sentinelsStale`
compares marks too, so a binding written again with nothing else changed is
still resent. A route with a body block (a credential swapped at a place
in a JSON request body, #1012) goes only to a pool whose agent declared it
takes one (`Pool.SentinelBodyPlaces`); any other is sent its lists without
such routes, which only narrows them, since it swaps nothing in a body and
its decoder would refuse the field. A route with a WebSocket block (a
credential swapped at a place in a client's WebSocket message, ADR
26-11-06-442) goes the same way, only to a pool that declared
`Pool.SentinelWebSocket`. Each secret-bound variable's recorded scopes and
plan (`store.SecretMetadata`, read from the bound secret's value, ADR
26-12-03-730) ride with the secret environment to a pool whose agent declared
it takes them (`Pool.SecretMetadata`). An entry for a sign-in that applies
also names the sign-in, its provider, type, claims and the variables it
displaces (`SecretSignIn`), sent only to a pool that declared `Pool.SignIns`.
`AssignSandboxHarnessSecrets` leaves a displaced variable out of the harness
secrets a box is assigned, and a send leaves out a raw secret at a variable
the sign-in entry displaces (`withholdDisplacedRaw`): the box keeps a raw
value in a file the sandbox user can read, so keeping it from processes is not
enough. The set, the secret environment and
that metadata are each sent empty, never left out, when nothing is in them: the pool keeps what it was last sent of a field
left out, so the last sentinel removed, or turned raw, would otherwise stay in
the sandbox — where an `env` raw delivery's variable would still hold the
pool's handle. Deleting a sandbox marks the discoboxes holding what was handed on
under its delegate bindings (`store.OnBindingsDeleted`).

Running a second harness in a sandbox (`AssignSandboxHarnessSecrets`, `POST
.../harness-secrets`) attaches that harness config to it
(`store.AttachSandboxHarnessConfig`, its own setter) rather than copying its
bindings. The attach marks the sandbox's sentinel delivery in its transaction,
and the request then pushes the set itself, so the harness can start as soon
as the request returns. The mark redelivers the set if that push fails.
The attached config's bindings apply after the sandbox's own harness config's and before the
project's, so a binding removed or narrowed at the harness config reaches the
sandbox as it reaches every sandbox running the config, and marking covers it
(`ListSandboxIDsCoveredBy`). It binds for use only: its delegate bindings do
not cover the sandbox ([ADR 26-10-27-172](../../../../docs/adr/26-10-27-172-a-harness-config-attached-to-a-discobox-binds-it-for-use.md)).
Attaching is a person's; a discobox may only use one already attached. An
attachment lasts as long as the sandbox, or until its harness config is
deleted: the delete marks every sandbox it was attached to and removes its ID
from them (`store.DeleteHarnessConfig`), and an attachment does not hold the
config in use. A state report of the sandbox coming up marks it too
([Proxy policy](#proxy-policy)). A pool with no container for the sandbox
answers not found, which settles the delivery: the create carries the set.
A delivery the pool does not take is returned and
retried with backoff, and shows in the jobs API. It is not a mark on the
sandbox, because a sandbox reconcile failing on a settled generation records
the sandbox as failed. A sandbox with no runtime state is still sent to its
row's pool, since a create whose answer was lost leaves it running there with
none; one its pool does not hold yet answers not found, as above. Every send of a
sentinel set — `ensure`'s create, a live push, this delivery — re-reads
everything a send carries (`readSentinelSend`: the sentinels, the secret
environment, the raw bindings, the grants, the value generations, the
metadata, and the SSH identities) once its pool has answered, and compares it with what the send
carried (`sentinelsStale`). It loads the sandbox again first, so a harness
config attached while the send was on its way counts as a change. A create makes the comparison even when it failed.
If anything changed, a create and a live push mark the delivery again
(`markSentinelsIfStale`), and the delivery's own reconciler returns
`RequeueAt` with the current time, because the engine refuses a reconciler's
mark on its own resource. So a create that read the
bindings before a change and landed after its delivery cannot leave the old
ones in place: a pool takes a push while a replacing create holds the
sandbox's power lock, and the create's staging writes over it, even when a
later step of the create fails and the old box keeps running
(ADR 26-12-10-861 §5).

## The Sandbox's Own Address

The create options carry `DISCOBOX_ADDRESS` (`endpoint.EnvSandboxAddress`):
`discobox://<server-peer-id>/<sandbox-id>`, the address a process inside hands
somebody to reach this discobox. The peer ID is the one `GET /api/server/peer` serves
(`WithServerPeerID`), passed only when the server that builds the container
listens on iroh: a peer ID is dialed over nothing else (ADR 0116 §1), and ADR
0117 keeps an always-present ID from being handed out as an address. It
overrides a caller-set value of the same name.

It is outside the spec fingerprint, and a container's env is
fixed when the container is built. A sandbox that existed before the server
began listening on iroh — or before this variable existed — has none until
something else rebuilds its container; stop and start reuse it. The reverse holds too:
a value, once set, is never updated or removed, so a sandbox built while the
server listened on iroh keeps its address after the server stops listening
there or its peer ID changes (a lost database, which holds its key), and that address
then reaches nothing.

## Creation While Pool Health Is Unknown

Create accepts and persists the requested pool assignment without requiring
current health. The pool-backed provider waits for `Pool.IsReady` and the
schedulable report before launching the sandbox. The sandbox stays pending;
client narration reads pool provisioning progress, falling back to "waiting
for the pool agent to become ready". Fresh health resumes creation, even while
the pool lifecycle verdict still reflects a previous server run. Concrete pool
failures and a silent startup timeout propagate to the sandbox error.

A wait that runs out on a pool that has served before
(`sandbox.PoolComingBack`) is not settled (#2281). Every server restart closes
placement on its pools while their agents are handed over or their boxes
re-applied, so a create in flight across one spent its wait in that window
and was settled `failed`. Its intent is durable and the pool still holds its
machine, so `ensure` (`retryPoolComingBack`) records no failure, keeps the
sandbox's state and observes nothing new (a first create's generation stays
unobserved; a rebuild's was already observed), and returns the error for the
engine to retry the create with backoff. The retry is capped at
`createPoolWaitCap` (30m) from the generation's first such wait,
`PoolWaitSince`, which `store.RecordSandboxPoolWait` writes once per
generation, so a server restart keeps the clock. Past the cap the create settles `failed` with the last
attempt's error. Each retry, and the settle, is logged with the sandbox's ID.
A create that lands clears the record, whether it converges or parks for the
client's push, so the generation's next create (the push's re-run, a lost
container rebuilt) is capped from its own start. A wait that another reconcile
of the generation (a repair's own) records after the landing stays, and that
next create's cap runs from that earlier start: at worst it settles after one
wait, as a create did before the retry. A request that runs the
reconcile itself and finds its create retried this way, a repair or a harness
change, answers 409 (`waitingOnPool`), saying it waits for its pool and goes
on in the background, not a 500: the work is not over and nothing failed.

Each retry is a whole create, so it spends the provider's pool wait (2m of
silence, at most 5m) in a `sandbox` reconcile slot. The slot is free between
attempts under the engine's backoff, which grows to 5m. A create on an away
pool can therefore hold a slot for most of 30 minutes, not one wait, and as
many creates as are in flight on away pools at once hold that many slots, up
to the half of the type's slots that one pool's partition allows
(`store.SandboxPoolKey`).
[ADR 26-11-24-783](../../../../docs/adr/26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md)'s
bound on how long a new box waits for a slot does not hold for that pool's
boxes while they do, nor for any pool's once two away pools fill both halves.

## Changing the selected harness

`UpdateSandbox` accepts a harness selector or explicit config ID (ADR
26-10-24-650). Same-config selection does not upgrade. A different selection
requires a settled, present sandbox and a compatible target.

A persisted `PendingHarnessChange` carries the proposed manifest separately from
its effective spec, with a generation bump and dirty mark. It carries no skills:
it waits in the sandbox's row, which skills are kept out of, and a harness
change never changes them, so applying it keeps the sandbox's own
(ADR 26-12-02-624 §1). Reconciliation asks
the pool to reserve its stopped runtime using that proposal's ID. A runtime
refusal clears the proposal and records the refusal without changing the
selected harness. A transient connection failure keeps the proposal retryable,
and so does an agent older than the server (`ErrPoolAgentUnsupported`), which
is an upgrade in progress rather than the pool's answer. The request runs the
reservation inline, and answers either of those as a 409 naming the pool and
saying the change goes on in the background (`waitingOnPool`), not a 500; the
engine's retry applies it once the pool answers.
The pool's durable fence blocks starts and stale creates across process restarts.

Once reserved, a transaction applies the whole target manifest and harness-owned
secret assignments, advances the generation, clears the proposal and marks it
dirty. The mark is for the request's inline promotion, so the engine picks up
an ensure that fails after it commits. The engine's own retry promotes inside
the sandbox's reconcile, where that mark is refused
([self-marking rule](../../reconcile/DESIGN.md#self-marking)) and not needed:
a failed ensure fails the reconcile, which the engine retries, so the
promotion skips it there. Reconciliation sends the matching fence ID with its create; the pool
releases starts only after that spec is applied. The replacement stays stopped;
boot-time provisioning and readiness run on the next start. Archive/delete
cancel a pending proposal and archive clears the pool fence. Promotion
re-materializes the sandbox's bindings (`materializeSandboxSecrets`): the new
config's apply, and the sandbox's own bindings keep winning per variable.

The pending target has an indexed `PendingHarnessConfigID` foreign key, so it
cannot be deleted while reservation or promotion is outstanding. The original initial prompt is cleared when selecting another harness.

### A start across a pending upgrade

An explicit start also waits for its exact admitted upgrade generation (ADR
26-11-05-143). `UpgradeGeneration == Generation > ObservedGeneration` must
carry `LastSuccessfulCreate` evidence, a placement and no owed source, repair
or harness change. Legacy ready, converged, error-free rows establish prior
creation inside the upgrade-intent transaction before errors are cleared.
Other generation gaps grant no start wait. Both columns default to zero.

Before dispatch, start probes create compatibility without creating anything.
A typed protocol transition reports the pool wait; a compatible pool reports
"waiting for the sandbox upgrade". The reconciler alone creates the upgraded
runtime, with no start requested. Convergence retries the original fenced
start. New unrelated intent conflicts; a settled failure returns its reason.
The original admission, wake epoch, stall budget and absolute five-minute
ceiling survive every phase. Progress is cleared on every exit.

## API access consent

A sandbox may file an `APIAccessRequest` for itself with a required reason,
including while its API access is off. The requester identity comes from the
authenticated principal. Sandbox reads are limited to its own requests; only a
person may approve or deny. Approval enables the existing `DiscoboxAPI` setting
and grants no credential or new role. Settings still changes access directly.
The fixed role, direct-parent authority, egress limits and credential delegation
checks apply on every subsequent call. Consent records outlive sandbox purge.
See ADR 26-12-01-790.

A person's denial of an API access or adoption request may carry a message to
the box that asked, from the deny route's optional body; it is stored on the
request with who decided, and the box reads it on its own request
([ADR 26-12-04-993](../../../../docs/adr/26-12-04-993-a-denial-carries-the-persons-message-to-the-box-that-asked.md)).
Approving and denying are separate operations, and only a denial takes one.

## Actions during initial pool bootstrap

Before probing, action readiness waits read the pool's authoritative bootstrap
facts through `BootstrapWait`. Eligible initial attempts use accepted work and
fixed operation deadlines instead of display timestamps or the recovery ceiling.
The request reports the pool and operation and clears progress on every exit.
A settled pool failure reaches actions before the sandbox's reconcile records
it. First registration switches back to ordinary readiness and recovery policy.
Explicit starts (including repair's final start) keep their existing ceiling.
See ADR 26-11-07-306.

## Managed skills

A sandbox's owner or live direct parent can publish its managed skills.
Parent writes also require egress coverage. Create can include an initial
followed snapshot in the same transaction as the sandbox. A hosting pool
fetches desired revisions at boot and during status convergence. The
agent reports installation independently of the intake revision. The
skills inventory combines observed names with managed provenance and
the current desired state.
