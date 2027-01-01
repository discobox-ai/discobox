# Pool Agent Review Notes

## Create stream shutdown

Keep the create-protocol WebSocket alive until the pipe bridge's response
copy finishes. Closing the single HTTP connection also releases its listener,
so `http.Server.Serve` returning does not prove the final response reached the
WebSocket. Closing it then can lose headers or truncate a response body (#703).

## Ownership of host-backed roots

`prepareSandboxVolumes` provisions the roots that become container binds. The
two helpers are not interchangeable, and the question that picks between them is
*who writes the contents*, not how big they are:

- **`prepareOwnedTree` is for roots this agent materializes end to end** — the
  per-sandbox config and secrets trees (end to end at create only: once the
  container exists, their contents are the sandbox agent's, written through the
  runtime-config intake), and each pool-side origin repository. It wrote every
  byte and one sandbox bounds the size, so asserting ownership over the tree —
  root for config and secrets, the sandbox user for origins — is both cheap and
  meaningful.
- **`prepareOwnedMountpoint` is for everything else** — the sandbox's data root,
  the sources root, the pool cache, and each source's data-key directory. A
  bind-mount source needs only its own ownership to be right; what lives inside
  belongs to whoever wrote it.
- **A source's checkout is neither.** The sandbox clones it, as the user boot
  gives the directory to (ADR 0126 §4); the pool creates the empty directory
  once and never chowns, reads, or runs git in what is under it. Anything the
  pool needs to know about a checkout — whether it is materialized, its project
  layer — it asks the sandbox.

Getting this wrong on the pool cache is a latency bug: it grows without limit
(tens of GB and ~10^6 inodes in normal use), so a recursive chown there costs
~37s of every sandbox create on a cold page cache, and it takes back ownership
sandbox-agent gives the cache paths it wires for the sandbox user (ADR 0094).

Getting it wrong on the **data root is a correctness bug**: that tree is the
sandbox's `$HOME`. Unarchiving is a create against a tree that is already full
(ADR 0022 §6), so a `chown -R 0:0` there hands root every file the sandbox has
ever written. Do not answer this with "the sandbox chowns it back on boot" —
boot does not walk home at all: it chowns only what it creates
(`sandbox-agent/REVIEW.md`, "Boot cost"), so nothing on the sandbox's side
repairs what a walk here gets wrong.

Rule of thumb: on the create path, walk only what this agent wrote.

## A writer's mode is not a shared parent's

A writer that makes its own directory with `os.MkdirAll(dir, 0o700)` also makes
every missing parent `0700`. On a pool machine nothing else makes the state
trees, so whichever writer runs first (a key's directory, the git cache, the
machine orphan sweep) would decide the mode of the state root or a pool's tree,
and a private one there cuts the sandbox user off from every origin below it.
The trees' modes are `layout.Root.PreparePoolTrees`'s, set at every start of a
machine pool's agent. Do not answer a mode problem by changing one writer's
`MkdirAll`: a parent that already exists keeps its mode, and the next writer
added makes it again. Why: an early machine pool fixed it in `storeKey` and
the git cache, and the orphan sweep still made a pool's tree private before
the first create.

## A sandbox container has no `WorkingDir`

- **Never set `container.Config.WorkingDir` for a sandbox.** Docker creates
  a working directory the image lacks, root-owned, in the container's own
  layer, before boot runs. For a checkout kept at its host path that is a path
  under the user's home, which boot then leaves root's (it chowns only what it
  creates) and which turns home's volume into an overlay. It is not how the
  harness's start directory arrives: PID 1 is systemd, which runs from `/`,
  and the sandbox agent starts every exec where `sandbox.json` says
  (`sourceStartDirectory`, ADR 26-10-15-664 §3) (#234, ADR 26-10-15-417).

## A source's target is read again on every render

- **A change to how a create's paths are read moves existing sandboxes.**
  The pool keeps no record of where it placed a source: `sandboxSources` and
  `normalizeSandboxConfig` read each target from the stored create request
  every time a sandbox is rendered (a machine rebuilt on a pin move, a
  container rebuilt on drift). Change what `sandboxpath.Rooted` accepts, or
  how a reference key or destination becomes a target, and every existing
  sandbox the change touches has its source re-placed at its next render. A
  container follows (its checkout is kept by slug), but its start directory
  moves; a machine keeps a source on its data root by target path
  (`machineSourceDir`), so the new target comes up as a fresh checkout and the
  old one's work stays on the disk, unmounted. Say in the PR which sandboxes
  move. #1630 did this on purpose: a directory with a space had been placed at
  the working root, and the owner chose to let such sandboxes move.

## A restored tree is never a link where the pool opens it

`readTree` writes through an `os.Root`, but the pool opens a restored tree's
subtrees, `sources/<slug>` and `origins/<slug>.git` by their host paths
afterwards: a machine's placement reads `data` and `sources` back as root, a
container binds them, the Git route serves an origin. So the restore takes
only a directory there (`openedByPath`). An archive's bare `data -> /` once
passed it, and the placement would have copied the pool host into the box.
A new path the pool opens in a tree by name is a directory the restore
refuses as anything else, never one it trusts.

## A guest's copy owns what it unpacks by root

`machine.Guest.CopyTo` owns everything it unpacks by the guest's
administrator, whatever ids the tar states, and the fake guest in the tests
keeps neither, so no unit test sees ownership. `provisioner.Place` gives each
entry owned by anyone else its uid:gid back, as it gives directories their
modes back, so every tree goes into a machine through it. A first imported
tree was placed so that, on a real guest, its box's home and checkout were
root's and its account could not write them, and every test passed. A tree
placed for an account is checked on a real guest (disco-vm's docker driver),
not the fake.

## Nothing is written into a sandbox after create

The pool's writes into a sandbox's config volume are the bootstrap, before
its container exists, and the keypair its agent serves TLS with, before each
start (ADR 26-10-29-481 §3). Both go through an `os.Root`
(`writeRootFile`): the volume is the sandbox's to write, and is reused when its
container is replaced, so a link it planted at `sandbox.json`, `agent-tls` or
a `.tmp` beside either is replaced or refused, never followed onto the host
the pool agent writes as root. Both writes followed links once; anything else
the pool writes there goes through the same root. Everything after that — secrets, proxy material, the idle
timeout, readiness — is a change to the runtime-config record
(`decideRuntimeConfig`) and a delivery, never a file. And nothing the pool
decides is read back from the sandbox's volumes, which the sandbox can write:
keep a record of your own beside the tree (`runtime-config.json`,
`project-layer.json`, `file-secrets.json`) instead (ADR 26-10-08-127).
`sandbox.json` above all: the pool writes it once, and from then on it is the
box's to replace — with a symlink to `/dev/zero` or a FIFO, which the pool
agent, as root on the host, would follow and read without bound. It has been
read back twice (`recordedSandboxUser`, and the credential environment before
`file-secrets.json`); record what you need from the request that wrote it.
The same holds for every tree bound into the box, the data root and the
sources as much as the config volume: a file the pool writes for itself and
reads back later (a stash, a marker, a record) lives at the sandbox tree's
root beside them, never in them. A third was proposed in the data root (the
working-root stash of ADR 26-11-14-302) and caught in review.

A machine is the exception, and only for what it boots on: a machine can be
copied into only while it runs, so `MachineSandboxRuntime.place` copies
sandbox.json, the agent's TLS keypair where it serves TLS, the agent layer,
its units and its pins into a running machine at every start, and restarts its
agent when what it boots on moved (ADR 26-10-24-953 §2, ADR 26-10-27-345, ADR
26-10-29-481 §3, ADR 26-11-23-458 §4). The keypair is no part of what moved: the agent reads it
afresh for every handshake. Nothing else is written into a machine either: no
record of the pool's, and nothing into the sandbox's own files.

The one other write is the agent's placement in a delivered sandbox's
container, before each start and never into a running one: the agent layer,
its units and `pins.json` (`placeAgent`, ADR 26-10-16-423 §7 as amended).
It is pre-boot placement as the bootstrap is — what this boot runs on, which
the agent reads before any delivery could reach it — and what was placed is
the pool's record (`agent-placed.json`), never read back from the box. Do not
widen it to anything a running box must take: that is the runtime-config
document's.

## Sandbox user ids

The pool host cannot resolve a sandbox's account (ADR 0025 §4). An id the
request did not give stays `unsetID` (-1, the chown(2) sentinel) rather than
being guessed — see `chownID`/`chownSpec`.

## Subprocesses

`exec.Cmd.Run`, `Output`, `CombinedOutput` and `Start` are not for this module:
the agent is PID 1 and reaps orphans, so a child it does not know it owns is one
the reaper may collect out from under `Wait`. Start subprocesses through
`childproc` (ADR 0087). What a stolen status looks like at the call site is
`waitid: no child processes` over complete output and a command that ran.

Do not turn a command's failure into a fact about the world — "get-url failed,
so there is no remote", "the check exited nonzero, so it is not there". Ask for
the value and read the answer, and prefer one write that both creates and
corrects over deciding between add and update.

Classify a Git failure by Git's own phrase (`returned error: 401`,
`Authentication failed`), never by bare status digits. Git's message names the
remote's URL, and a port or path can hold the digits: `needsCredential` once
read a remote that was down, on port 40107, as one that wanted a credential
(#2429).

## Serving a cache to a sandbox

A sandbox's namespace shares an object store with every other sandbox of its
remote, so `githttp`'s `FetchOnly` restrictions are the whole of what keeps it
from the rest, and they hold only together. Each has a bypass of its own: the
dumb protocol reads objects as files, a v2 upload-pack serves any object asked
for by id (the `allow*SHA1InWant` switches do not stop it), and a switch left
to the cache's own configuration can be loosened there. Do not forward
`Git-Protocol` on a sandbox's fetch, do not let it answer anything but the two
upload-pack requests, and keep the switches on the command line.
`githttp/namespace_test.go` fetches by id under every protocol for these
reasons.

- **`X-Discobox-Git-Cache` and `X-Discobox-Git-Cache-Caller` are the control
  plane's word.** They are read only on routes behind the control plane's
  token. A route a sandbox's own token reaches takes the cache from
  `source-caches.json`, never from a header.
- **Hold the cache for the whole request.** Everything that reads or writes a
  cache takes it through `gitcache.Store.Use` and releases it when the
  response is finished. A read outside it can meet the sweep's prune.
- **Write shared refs through `writeShared`.** Every write of `refs/cache/*`
  and every ref delete (a delete takes `packed-refs.lock`) in a cache held by
  `Use` goes through `gitcache.Store.writeShared`; only the sweep, holding
  the cache exclusively, writes them without it. Git waits on a held ref lock
  for about 100 ms and on `packed-refs.lock` for 1 s, so concurrent
  deliveries of one remote fail with "File exists" otherwise (#1505).
  `pack-refs` takes that lock too: run it only through `packRefs`, and keep
  `maintenance.auto=false` on every fetch into a cache, or Git packs the
  refs itself, outside the lock (#2275). Every git `gitcache` starts in a
  cache gets `stopGently`, through `git` or `fetch` or by calling it: its
  own process group, SIGTERM to the group when its context ends, and a kill
  of the git alone only after a grace. A git killed outright leaves
  `packed-refs.lock` behind, and every later delete and pack fails until it
  goes stale (`removeStaleLock`, 15 minutes); a git signalled alone leaves
  its connectivity walk running (#2359). Never SIGKILL the group, and ask
  the git whether it is reaped before signalling its group: a gc's
  pack-refs killed leaves its lock, and a reaped git's group id may be
  another's. The cache routes'
  `git http-backend` (`pkg/gitbackend`) is the one exception, killed
  outright; the sweep removes the ref lock a cut push leaves. With the refs packed, a delete rewrites all of them under that
  lock.
- **Stop a git in a cache as its process group.** `stopGently` makes the
  group (`Setpgid`) and sends the SIGTERM to `-pid`; never signal git alone
  (`cmd.Process.Signal`), and never set `cmd.SysProcAttr` after
  `stopGently`, which drops the group and turns the stop into a no-op until
  the grace's kill. Git stopped alone orphans its transport helper, which
  holds the fetch's stderr and curl-trace pipes open, so the stop waits on
  the remote (#2364).
- **Remove a lock only by age, and only where nothing of this process can
  hold it.** `removeStaleLock` runs inside `writeShared`, or in the sweep's
  exclusive hold. A lock younger than `staleLockAge` may be the agent's that
  this one took over from. Keep `staleLockAge` above `packTimeout` plus
  `gitStopGrace`, and never drop a pack's error: `packed` counts it for
  the `gitCache` health condition.
- **Read and write a namespace under `lockNamespace`.** A pin's or a
  pull's read of a namespace's branch and its write of the namespace's refs
  run under it: two deliveries into one namespace (a retried or repaired
  launch) otherwise both read the branch as absent, and the second `create`
  fails with "reference already exists", or meets the first on its lock
  files (#2192). A push is not held by it, so write a `create` through
  `createRefs`, which judges a branch created since the read as the read
  would have. Never widen it to the cache: a pin names as many refs as its
  caller chooses, and one caller would then hold up every delivery of the
  remote.
- **A sandbox's push needs both halves.** `receive.hideRefs` limits what it is
  told; the pre-receive hook, with `receive.unpackLimit=1`, limits what it can
  name. Unpacked, an object the store already holds is not written again, and
  the hook could not tell a push that sent it from one that only named it.
- **Mark a namespace before writing it** (`Receiving`, `markNamespace`). One
  with refs and no record is one the sweep cannot attribute, and so never
  removes.
- **A cache is never shallow.** Pull full history and refuse shallow pushes.
- **A pull pins only what its remote supplied**: to its own request, or to an
  anonymous request it waited on (ADR 26-10-23-948; `fetchFlight`).
  An unadvertised commit must be fetched into an empty repository first:
  fetching its ID into a cache that already holds it can succeed without
  asking the remote for it, leaking another sandbox's private cached object.
  Never let a credentialed pull lead or join a shared fetch: what a lent
  credential brought must not be pinned for a pull that lent none, and its
  fetch is stopped when its pull leaves.
  A shared fetch outlives the pulls that wait on it; one that leaves keeps
  its `Use` hold until the fetch ends, or the sweep prunes under it. The
  sweep takes the `use` write lock without queueing (`lockForSweep`): a
  queued writer holds back every later reader of a `sync.RWMutex`, so a
  sweep queued behind a fetch would stall every pull of the cache for the
  fetch's whole bound. Its one queued `Lock` is for a cache it has skipped
  for `sweepSkipLimit`, and even that is taken only when no fetch runs, with
  `sweepQueued` set in the same `Store.mu` step, so no fetch that starts
  behind it outlives its pull. Never queue for `use` while a fetch may
  outlive its request: that is #2275's cut-and-retry loop again. The
  skipped record
  is in memory: a restart drops it, and the cache waits for the next daily
  sweep, which is accepted because a restart also ends the fetches that
  held it.
  Only the fetch registered as the cache's flight may outlive its pull. Work
  that outlives its request is the process's to stop: anything new that
  does must be stopped by the agent's drain, as `StopFetches` is, never left
  for the exit to kill. A test cuts a pull only once the pull's fetch has
  started. `slowRemote.cutPull` does both steps, for a test that does nothing
  between them. The test then waits for the fetch as the sweep does
  (`waitForFetches`) before it returns. A test that checks that a fetch was
  stopped waits with `waitForStoppedFetches`. Keep its `stopLimit` below
  `gitStopGrace` and below `http.lowSpeedTime` in `pullArgs`. Git gives up on a
  silent remote after `http.lowSpeedTime`, so a longer limit passes even when
  nothing stops the fetch. A flight
  is keyed by the cache, not the URL fetched; that holds only while
  `remoteURL` refuses a URL that is not the cache key's own.
- In a `gitcache` test, wait for a pull to reach a step. Never sleep for it.
  `slowRemote.refsRead` closes once the first fetch's ref advertisement has
  been read from the remote, and `sharedFetchHasPulls` reports that a given
  number of pulls wait on the shared fetch. Hold the fetch with
  `slowRemote.holdFetches` until the test has seen the steps it needs. A test
  that pushes to the remote after `refsRead` must also set `protocol.version`
  to 0 in the cache. Under v2, git's default, the advertisement lists no refs,
  so the held fetch still sees the push.
  A sleep assumes that the pull reached the step in time. On a loaded machine
  the pull may be late, and the test then fails with correct product code
  (#2725).
- An imported origin (`origins/<slug>.git` out of an archive) is untrusted
  down to its `config`. Never run git in it or fetch from its path: read its
  refs as files and lend its objects as an alternate
  (`gitcache.readImportedRepository`), and keep refusing links and an
  alternates file in it, which would lend the cache another repository's
  objects.
- Never bind state the pool owns or vouches for into a sandbox, not even
  read-only: the build area, a blob or bundle store, an agent layer or bundle
  tree. Sandbox containers are privileged, so the box's root can remount a
  read-only bind writable, and a shared tree it rewrote runs as root in every
  other box of the pool (ADR 0050). Copy what one box needs into that box
  instead. The pool cache and per-source data are the deliberate exception:
  shared on purpose and writable by every box (ADRs 0050, 0094), so nothing
  may trust what is in them.

## The sandbox proxy's failure lines

- Keep each forwarded exchange's record (`proxyExchange`) to the one request
  `serveSandboxProxy` serves. A proxy that served a second request would log
  the other's route and progress, which is the confusion the record exists
  to end (#2416).
- Take a failed write to the sandbox from the connection as well as from the
  trace. `WroteRequest` fires before the transport's last flush, and a flush
  that fails closes the connection with no cancel, the same "use of closed
  network connection" as any other local close.
- A wrapper around a connection to the sandbox keeps `CloseWrite`. The
  transport half-closes an upgraded exchange's connection when its client
  finishes sending, and a wrapper that hides it ends the attach or tunnel
  there, with the sandbox's answer still to come.
- Order a test that cuts an exchange on events (the header written, the
  transport's `WroteRequest`), never on a sleep. The transport still reads
  the body for its end after the sandbox has it all, so a cut timed by a
  sleep logs a request that is still being written.

## Error responses

A status this API reuses for several conditions needs a `type` to tell them apart.
409 is "already exists", "archived", and "no container", and the control plane
acts on each differently, so `mapRuntimeError` stamps the last two with
`model.ErrorTypeSandboxArchived` and `model.ErrorTypeSandboxNoContainer` and
`NewError` copies the type onto the response. A handler returns runtime errors
through `mapRuntimeError`, never bare: a bare sentinel reaches `NewError` with no
status and goes out as a 500. Do not let a caller's only signal be the detail
string: it is prose, it is written for people, and nothing stops it being
reworded.

The sandbox-directed routes have no problem document to carry a `type`: they
are proxied onward and refuse in plain text, which git and the CLI relay to a
person as it stands. Their condition travels in a header instead.
`requireRunning`'s 409 sets `model.SandboxNotRunningHeader` to the state it
found, and the control plane replaces the refusal of a list, a screen or the
status with its own when it sees it (ADR 26-12-31-025 §6). Do not let it match the
text there either.

## Running is not ready

Docker reports a container `running` the moment it starts; the sandbox agent in
it answers well after. A sandbox is usable only once `waitForSandboxAgent` has
seen `/healthz` (ADR 0017 §12, ADR 0039 tier 2), and every path that starts a
container marks the sandbox booting until then (`beginBoot`, before
`ContainerStart`). A status check that decides whether to proxy must not treat
`StatusRunning` as reachable while `SandboxBooting` says otherwise: a request
arriving mid-start reaches an agent that is not listening, and the caller gets
a bare 502. `EnsureSandboxRunning` waits the boot out; `requireRunning` refuses
with 409, or for the lists (`waitOutBoot`) waits it out through
`AwaitSandboxBoot`, which starts nothing, and then looks again. A new path that starts a container brackets it with `beginBoot` and
`finishBoot` too. The boot's wait for the agent runs detached from the request
that began it, so a caller going away cannot end the mark early; do not put it
back on the caller's context.

`EnsureSandboxRunning`'s already-running shortcut regressed this way once.
Do not answer it with the power lock: that lock is also held by create,
archive, delete, import and stop, so waiting on it (or failing a `TryLock`)
stalls healthy traffic behind unrelated work, and re-reading the container
after it adds a Docker round trip to every request.

Do not shorten the boot's wait for its agent to fit a fast boot. Every create waits on it, so its
bound giving up on a box still booting fails the create while the box comes up
by itself afterwards: the container runtime's 30 s did that on a loaded host.
What ends it early is the box exiting or being removed; the bound
(`sandboxAgentReadyTimeout`, one for both runtimes) is only a backstop for an
agent that will never answer from a box that keeps running, so every runtime's
wait ends at once when its box is removed (deleted, archived, rebuilt) rather
than holding the boot mark until the bound. For exactly as long as the boot
runs, through the runtime-config delivery, `finishBoot`'s detached goroutine
restates `waiting_for_agent` (`restateWaitingForAgent`): a phase left
unrestated reads as stalled to the attach wait's stall budget and to a client.
Never restate it from the caller's side of `finishBoot`, whose context ends
with the request while the boot goes on. Never restate it between the wait's
passes either: a starved agent is slow at everything, and one `/healthz` was
seen to block a pass for 56 s, its delivery another 40 s, while the phase aged
out. Each restatement is a report to the
control plane over a client with no timeout, so it is bounded on its own
(`agentWaitRestateTimeout`), or one the control plane never answers stops the
rest.

Mark a wait for the agent that ran out `errAgentNeverUp` only when its own
bound ended it and the pool could still see the box. A machine that stopped
before its agent answered is marked too, without running out: that is how a bad
snapshot is dropped (`remakeFresh`). Why: the mark
makes the outcome failed whatever error it carries, and a create that failed is
settled at once, though a box behind a lost Docker daemon may be up. A lost
daemon has been read as failed twice, and a lost provider too (#2686, below).

Never take a machine as started on its power state alone. A machine is
placed into only while it runs, so one can run with nothing placed in it: its
start's placement failed, its caller went away, or the pool agent died
mid-start. Every start checks the pool's own record of what it placed in that
instance (`placementCurrent`) and places what is missing, and `startLocked`
stops a box whose start fails after it came up, detached from the caller.
Why: a machine answered as started on its state alone has no agent, and every
request to it is a 502. The machine runtime's `EnsureSandboxRunning` answers
without the power lock or a call to the driver, as the paragraph above asks,
only for a sandbox it last saw running, on no boot under way, with no
machine create mark or `agent-unseen` mark standing, whose placement record is
current (`answersRunning`): being seen running is a power
state, which any poll sets, and never enough alone.

Resume a paused machine detached from the caller, bounded by the start's own
timeout (`resumeLocked`). Why: the engine stops a machine whose resume it
could not finish (disco-vm's fail-closed `Start`), so a request that goes
away mid-resume, as an on-use start's does, would throw away the memory the
pause kept and cold-boot the box at its next use.

Run a thaw's follow-up calls detached from the caller and under the power
lock. What `resumeLocked` does after `ContainerUnpause` — the runtime-config
delivery and the sandbox agent's `autostop/resumed` — is the thaw's equivalent
of a boot's wait, and the same rule holds: do not put it on the caller's
context. A caller that goes away mid-thaw must not leave the due wake in place:
the next sleep's confirmation would return it, and the server would thaw the
sandbox again at once (ADR 26-10-16-420 §4).

## A power-down without the agent's confirmation

- `AgentRunStarted` is recorded in `beginBoot` and `afterThaw` alone, the
  two places every boot (a create's included) and every thaw of this pool
  goes through, and only once a run is really beginning. Don't record it
  at the top of a start, before the start finds the sandbox running or
  refuses it. Why: an unconfirmed power-down (`unconfirmedPowerDownAllowed`,
  ADR 26-12-09-943 §2) waits for a run this pool started to answer once. A
  start that changed nothing would then disarm it for good on a box whose
  agent is dead, and a person's `discobox start` on a stuck box, a wake's
  start, or a start refused for repair are exactly the ones such a box gets
  (#2254). Made once, in review, and again in #2518's review: a start that
  finds running a machine the pool powered down hands over the wakes with
  `tellThawed`, never `afterThaw`. Made a third time in #2686's review: a
  start that waits for the agent of a machine it finds running holds the boot
  mark with `markBooting`, never `beginBoot`.
- Every other transition this pool publishes or observes records
  `AgentStateObserved`, never `AgentRunStarted`. Why: a pool agent's first
  state poll sees every box as a change, and a box whose agent died before
  that restart would never be put down.
- An unconfirmed power-down always stops, never freezes, in every runtime.

## What starts a sandbox is not decided here

A sandbox-directed route is wrapped in `onUse` and nothing else. Whether it
starts a stopped sandbox is the `use` claim on the request's token, which the
control plane sets where it classifies the route (ADR 26-10-12-711 §2). Do not
give a route its own start-or-refuse choice here: that is a second table, and
two tables drift. Do not read a token with no mark as leave to start one
either. And do
not wait here for a container that is not there: only the control plane knows
whether a rebuild is coming, and it is the tier that waits.

## A missing container is not a missing sandbox

Never destroy a sandbox's durable tree because no container carries its ID. A
failed rebuild, a settled failure waiting for its repair, and an archive all
look like that, and the control plane holds every one of them. Which sandboxes
exist is the control plane's to say: the volume reaper collects only trees
outside the set it answers (`WatchSandboxVolumes`, ADR 26-10-01-876), and an
unanswered ask is never an empty set. A new path that reclaims per-sandbox
durable state asks the same question.

## A state batch takes its sequence number from the runtime

- **Take `SandboxStateBatch.Sequence` from `stateOrder`, never from the
  sender.** The control plane ignores what a batch says about a box when it
  already holds a higher number for that box, so a batch with no number is
  dropped.
- **On a machine pool, publish a box's state outside the poll through
  `publishSandboxState`.** It takes the number with `publish`, which records
  that the box published while the pool was being read. Why: a box that isn't
  recorded can be left out of a complete sync, which records the box as
  stopped (#2816). A Docker pool's event deltas use `next`, because its syncs
  never call `beginRead`.
- **A complete sync on a machine pool names a running create in `unread` when
  the poll read no state for it.** Why: a create publishes no state until it
  starts the machine or finishes, so the sync would otherwise leave the box out
  and record it as stopped. `endRead` lists the running creates in the same
  step that numbers the batch, so no create publishes and ends unseen between
  the two (ADR 26-12-23-199 §2).
- **A machine pool's poll calls `beginRead` before it reads and `endRead`
  after.** Why: a number taken later, such as when the batch is sent, can be
  higher than the number of a state published in between, and the older poll
  result then overwrites that state.
- **A delta states nothing about a box only because the box published.** The
  poll compares what it reads next with the latest state the box published, or
  with what it just read for `stopping`. While `starting` is compared with, a
  delta reports the box only once it reads `running`, never as stopped, paused,
  or gone. A failed send keeps these states. Why: an older state the poll sent,
  or a read taken before the start, can each restate a box that is starting
  again as `stopped`.

## A failed list of the pool is not an empty pool

- **A caller of `ListSandboxes` that gets an error skips its work.** It never
  goes on with no sandboxes. Why: the storage scanner did. One list that timed
  out would have recorded a walk with no sandboxes, and the resource reports
  would have said that the pool's boxes hold no storage (#2798).

## A removed container takes its anonymous volumes

Every `ContainerRemove` passes `RemoveVolumes`: a sandbox's, one replaced for
a spec change or a rebuild, a snapshot build's, an export's. The sandbox base
image declares `VOLUME`s for container-runtime state (ADR 26-11-23-993 §§2–3),
so each such container has anonymous volumes, and a removal without it leaks
them. Never carry them to a replacement: runtime state is a cache, and a
replaced container starts with none.

A sandbox's container and a snapshot build's, both configured by `boxConfig`,
mount them with `boxvolumes.WithRuntimeState`, so one a removal leaks is swept.
The export, pool, console, and one-shot containers don't: nothing writes to
their volumes, so a leaked one holds no data. Never widen
`boxvolumes.Sweep` to volumes without its label: on a shared daemon they may be
a person's own.

## A dead container is not a container with no layer

Never read Docker's `dead` (or `removing`) as "its layer is gone". A removal
marks the container dead, on disk, before it releases the layer, and a failed
release gives the layer back and leaves it dead. Skipping what a removal keeps
(the working-root stash) on the state alone loses the box's work. Excuse only
a read that failed on such a container. A read can fail every time on a
container whose layer did go (a daemon restart registers it again with none;
#1886): something that must succeed before a removal can then never succeed.

## A closed process is ended

A `machine.Process.Close` ends its process: `containerProcess.Close` kills a
still-running exec by the tag in its environment, because Docker leaves an exec
running when its client disconnects. Code that closes a session to end a
command (a snapshot build's exec or followed log) relies on it; a guest whose
`Close` only drops the connection leaves the command in the box until it stops.

## A container is stopped through `stopWaitingOutExit`

In `sandboxruntime`, stop a sandbox's container only through `stopContainer`,
and any other container it stops (a snapshot build's) through
`stopWaitingOutExit`, never a bare `ContainerStop`. (`provisioner`'s
`ContainerGuest.Shutdown` is a bare stop the agent never calls: a container
guest's taker stops it, never the guest itself.) Why: Docker fails a stop whose kill's exit event
is late (a box running nested compose, #1709; a build doing so, #1716) though
the container exits moments later, and a bare stop returns that failure: a
sandbox's with `stopping` already published, a build's as its failure.
`stopWaitingOutExit` waits the exit out; `stopContainer` also reports what
Docker then shows.

## A sandbox's proxy record

- **Remove a sandbox's proxy record only under its power lock and then its
  proxy-record lock, after a look taken under them finds no container**
  (`reapSandboxMaterial`, `removeProxyRecord`; on a machine pool the look is
  for the machine record). The
  record — sentinels, routes, egress, passthrough, gateways and the credential
  environment in the secrets file — is removed whole, and its loss fails open:
  a sandbox with no egress entry is unrestricted. (A lost passthrough entry
  fails closed: its tunnels are intercepted.) A replacement has no container
  between the old one's removal and the new one's create, after the create
  registered the new record, so "no container" alone is not "orphan"; the
  material record's age does not help, because a re-stage never moves it
  (#314).
- **Every push that writes the record goes through
  `updateSandboxProxyPolicy`**: under the proxy-record lock alone, and nothing
  for a sandbox with no container or an archived one. An entry written after a
  delete has no material record naming it, and the reaper finds sandboxes only
  through those. Never take the power lock in a push, nor wait for it while
  holding the proxy-record lock: a push then waits for a start again, and the
  lock order (power, then proxy record) breaks. Why: a wedged start held a
  box's power lock for 20 minutes, and every credential push to it timed out
  meanwhile (#2319, ADR 26-12-10-861).
- **A push looks for the box with `boxes.recordedSandbox`, never
  `GetSandbox`**, and so does `reapSandboxMaterial`, which holds the same
  proxy-record lock. A machine pool's `GetSandbox` asks the driver, which may
  not answer while it starts, thaws or freezes a machine, and pushes to the box
  then timed out (#2881). A removal of a machine therefore drops the machine
  record before the proxy record, or a push would write an entry for a machine
  that is gone.
- **Bound everything else a push waits on** (`pushDeliveryTimeout`), and read
  the box's state from the box before delivering to it. The state last seen
  can say a box its provider paused is running, and a request to it may resume
  it.
- **A push writes `runtime-config.json` only by deciding it under the power
  lock, and never waits for that lock.** What it sends that the document
  carries (the secret environment, its metadata, raw sentinels) is a record of
  its own that deciding reads (`secretEnvOf`, `secretMetadataOf`,
  `rawSecretsOf`). The push then decides and delivers only if it can take the
  power lock at once (`redeliverRuntimeConfig`); otherwise the holder's boot
  or convergence decides again. The holder can be anything that takes the
  lock, the poll's own convergence included, so the box's document can lag a
  push by up to one poll with no power operation running. Written into the document's record without the
  power lock, a change is lost to another agent of a handover deciding from
  the record it read before.
- **A push can land before a replacing create's staging, which writes over
  it.** The pool does not order them: a Docker create holds the power lock
  through its image pull with the old container still there, and a machine
  create throughout. The control plane does, by checking everything a send
  carried against the bindings once it lands (`markSentinelsIfStale`) and
  pushing egress and gateways again after every create. A new part of a
  sandbox's record that a create sends and a push replaces needs the same
  check on the server, or a create can put back an older value for good.

## A listener the proxy forwards to

- **A listener that takes `proxy.PoolClientHeader` as its only word on who is
  asking is on a socket, never a loopback port.** The proxy strips and sets
  the header only on the pool-host path; it sends a sandbox's ordinary egress
  from the pool's network namespace, so only its refusal of its own loopback
  (ADR 26-10-29-160 §3) keeps a box from reaching a loopback port with a
  header of its own and being answered as another sandbox. That is one check;
  a socket no egress can name is the boundary. The asset cache
  (`layout.ProxyAssetsSocket`, #265's review) and the registry front
  (`layout.ProxyRegistrySocket`) are on sockets for this reason. The origins
  listener may stay on loopback only because it also requires the pool's
  sandbox token for the sandbox it names.
- **Nothing keyed on a loopback source trusts it, or caps it as no caller.**
  For the same reason, 127.0.0.1 is any sandbox's own egress: a limit or a
  trust keyed by source address must treat it as one untrusted caller. The
  tunnel listener splices from an address of its own (`TunnelSource`), the one
  source `dnsforward` exempts from its per-source cap, and bounds the tunnels
  it holds itself. Exempting all of loopback was proposed in ADR 26-10-23-719's
  first draft and would have let one box exhaust the pool's DNS.
- **The pool cache and the server's asset store read a bundle the same way.**
  Manifest parsing, a pin's reach and the damaged-blob rule live in
  `imagecache`; a change to one store's reading belongs there, not in a copy.

## The pool registry

- **Every registry reference a solve names is bound to the caller's
  namespace** (`bindToNamespace`, `bindGatewaySolve`): a new place a solve can
  name an image or a cache — an exporter, a cache entry, a frontend attribute
  — goes through `bindRef` or the source policy. A sandbox ID is not a secret,
  so one reference left unbound is a write into, or read of, a peer's
  namespace (#380's review).
- **Binding by name is enough only while the registry admits the pool
  builder's certificate alone, and buildkitd presents it for `RegistryHost`
  alone** (`registrytls.go`). That is what makes every other name for the
  registry's address reach nothing, so `bindRef` can match the one address
  exactly. Giving buildkitd's keypair a second host, declaring the registry
  `http`/`insecure` again, dropping its client CAs, or signing a second client
  from its CA each reopens cross-sandbox reads and writes without touching the
  binding.
- **Every runtime's `DeleteSandbox` runs every shared purge step.** The
  sandbox's audit trail in the proxy (`sandboxCore.purgeAudit`), its policy,
  its proxy material, its registry namespace
  (`sandboxCore.removePublishedImages`) and its tree are each removed by both
  the Docker and the machine runtime; a step added for one is added to the
  other. The machine runtime once skipped the registry namespace the Docker
  runtime removed, though both pools build.
- **A reaper removes a sandbox through `reapSandbox`.** The tree reaper's
  release and the orphan container and machine sweeps are deletes that never
  reached the pool, so they take everything a delete takes but the audit
  trail, which only a purge is the owner's word to take (ADR 26-11-14-896 §5).
  Removing only the container or machine leaves its proxy material and
  registry namespace with nothing left to collect them. Both runtimes' reapers
  once did that (#1095).

## Snapshots

- **Nothing of a sandbox reaches a snapshot build.** A build's plan, egress
  and identity come from the create's plan alone (`snapshotPlan`): the
  sandbox's own egress level, secrets, sentinels, gateways, sources and
  account stay out, and `agentlayer.SnapshotPlan.Validate` refuses a plan
  that carries them. A new input to a build that differs between sandboxes of
  one plan either goes into the key or stays out of the build.
- **A build container has no labels of its own.** A container inherits its
  image's labels, so anything put on a build reaches every sandbox started
  from its snapshot. It carries the project and pool labels every container
  of the pool carries, and is found by its name with them.
- **A container the pool starts that is no sandbox's still enters the start
  gate.** A snapshot build starts a box and fetches through the caches a clear
  empties, so it holds the gate for its whole length, and a clear cancels it
  only once the gate is shut (`cancelSnapshotBuilds`, passed to
  `startGate.close`): cancelled before, a build asked for in between enters
  the open gate and holds the clear's drain for up to a whole build. A new
  kind of container the runtime starts does the same, or a clear runs under
  it.
- **A snapshot build's proxy record goes only with its box.** The proxy
  reads an identity with no egress entry as unrestricted, and a build
  outlives an agent that restarted under it, so the material reaper skips
  `layout.IsSnapshotID` identities, and a build is removed in one order: its
  container or VM (gone, or committed, which never runs), then its policy and
  material, then its tree (`removeSnapshotBuildMaterial`), each only once what goes
  before it is gone — the tree last, since it is what the next sweep finds
  the build by to try again.
- **Nothing a build is given that is secret touches a disk it commits.** On a
  VM the root disk is what `Commit` freezes, and a file written then deleted
  leaves its bytes in free blocks that every copy carries, readable by root in
  any sandbox made from it; the build's identity has no egress policy once it
  is done. The plan, which holds the build's client key, goes on the snapshot
  command's stdin (`provisioner.Plan.Stdin`), and the command puts
  `SnapshotDir`, where the proxy material lands, on a tmpfs. Do not place a
  build's secret through `CopyTo`, a tree, or a bind on a VM. Why: the first
  machine build placed the plan as a file and deleted it before the commit.
- **A machine snapshot is the done record's, never disco-vm's.** A `snap-`
  VM is used only when the pool's record names its ID; the record is removed
  before anything is done to the VM and written only after `Commit` returns,
  and a VM no record names is only ever destroyed — never started, copied or
  committed again — since nothing says how far its build got (ADR
  26-11-03-986 §4). Do not read disco-vm's committed mark, or keep a
  stopped build to commit later, instead.
- **Whether a machine pool snapshots is the driver's report** of
  `Capabilities.Commit`, never a commit tried: finding out by trying costs a
  whole build on every create of a driver without it.
- **The guest never powers itself off to end a build.** The snapshot command
  reports on its exec and leaves the box running; the taker stops it. A
  result written into the box would be committed on a VM, and a stopped VM's
  disk cannot be read.
- **A build's box is described by `boxConfig`, as a sandbox's is.** A host or
  network setting added to one and not the other makes a snapshot a box of
  another kind than the ones started from it.
- **Only what the sandbox never controlled blames a shared snapshot.** A
  snapshot is every box of its plan's, so only a machine's first start,
  before its box has run anything, drops it or holds its plan back
  (`remakeFresh`). A box that has run can make its own agent never answer:
  its failure costs that box alone. Why: a box could otherwise force every
  other box of its plan off the snapshot.
- **Only a wait that asked the agent blames a snapshot.** In a machine's wait
  for its agent (`MachineSandboxRuntime.waitForSandboxAgent`), a read of the
  provider that fails, or that it refuses, must not end the wait as
  `errAgentNeverUp`. Give each read its own bound, or a provider that hangs
  uses up the wait and looks like an agent that never answered. Do not take
  `GetSandbox` returning no error as the provider's answer: it returns the
  last state seen when the driver cannot be asked (`stateHeld`), and every
  start records running just before it waits. Why: an outage was read as
  failed, and on a first start it dropped a snapshot nothing was wrong with
  (#2686).

## Records the pool keeps

- **A type serialized into a pool-side record is a persisted schema.** The
  records beside a sandbox's tree (`delivery.json`, `agent-placed.json`) and
  a snapshot's plan outlive the agent that wrote them: a host's state
  survives the pool container being recreated. Changing the shape of what
  they hold — `agentlayer.Pins` became a list — or their file name needs a
  reader for the old one (`Pins.UnmarshalJSON`, `readLegacyRecord`), and a
  test with a record the previous release wrote. A record of a shape that no
  longer decodes fails every create of its sandbox until someone deletes it.
- **A file the pool trusts for existing is synced before the rename or
  create that makes it trusted, and its directory after.** That is every
  record, marker (`.discobox-archived`, a Git cache's namespace owners) and
  anything a later start reuses because it is there (an extracted agent, a
  Git cache). One file is written with `fsdurable.WriteFile`, or staged
  with `fsdurable.Create`/`CreateIn` and committed, never `os.WriteFile` and
  a rename; a staged directory syncs its tree (`fsdurable.SyncTree`), then is
  renamed and its parent synced (`gitcache` `ensure`). A removal whose
  absence means something uses `fsdurable.Remove`. A hard stop of the pool's
  host (a libkrun VM killed by repair) can keep an unsynced rename and lose
  its data, leaving the file empty for good.
- **A directory the pool lists skips `fsdurable.WriteFile`'s staged files.**
  They are named `.<name>.*.tmp` beside the target (`fsdurable.IsStaged`), and a hard stop can
  leave one. A walk that counts or parses entries (the Git cache's namespace
  markers) skips or removes names starting with a dot, or one leftover keeps
  a cache from ever expiring.
- **What a record says was done is on disk before the record is.** A durable
  `agent-placed.json` over a layer copy a hard stop lost would have every
  later start skip the layer. `placeAgent` flushes Docker's copy
  (`fsdurable.SyncAll`) before recording it. A machine forced off on its way
  to booting on a placement records it only once its agent has answered
  (`restartedForced`) naming that layer on its `/healthz`
  (`recordForcedPlacement`): an agent merely answering proves nothing on a
  move, since the older agent, still on the disk, answers over a lost new
  layer. An agent that names none is taken at its answer only where the
  instance held no other layer. The pool runs nothing in a guest to flush
  a layer. An imported tree has no agent to name it: `placeImportedTree`
  syncs the guest after the copy, before apply can restart it, and only
  then records it placed (`treePlaced`), which nothing but a machine made
  again clears, so no later start or rebuild copies the import-time tree
  over the box's own edits. A running machine's placement left unrecorded
  reads as a start that did not finish (`answersRunning`) and restarts the
  machine on its next request, so leave one unrecorded only where the
  record could be false — a layer the agent does not name, or a read that
  failed — never as a shortcut.
- **A machine record field that outlives the root is carried where the
  record is rebuilt.** `buildMachine` makes a new `machineRecord` when the
  instance ID it finds is not the record's, which a driver may hand out for
  the same machine. A field about what the machine holds (`treePlaced`) is
  carried unless the create made the machine just now (its
  create still marked begun), since a machine just made holds none of it.
  One dropped there is lost without a trace. And write a field onto the
  record as it is on disk, not a caller's copy: a placement earlier in the
  same start may have written since.
- **A placement record that names another instance does not prove the machine
  never ran.** A driver may give the same machine another instance ID, and
  `agent-placed.json` keeps the old one until the next start. Compare
  `machineRecord.Instance` with the machine's current ID before you read a
  missing placement as a first start that failed (`resumeCreate`). Why: the
  first version of that check compared the placement record alone, and a
  retried create would have started a sandbox someone had stopped (#2598).
- **Only a record whose absence means "do it again" reads a cut-short one as
  absent.** `agent-placed.json` may (the agent is placed again), and only for
  an empty or non-JSON file; JSON of another shape still fails. Any other
  record must be durable instead, since absent does not stand for what it
  held.

## The pool bundle's features

The pool bundle's units (`bundle/features/*/systemd`) run what its features
link from the bundle's stable tree. A unit that reads a file the agent renders
is `After=` the agent's Type=notify unit in both slots: systemd starts it no
sooner than its configuration is written. Builder units never `Requires=`,
`BindsTo=`, `PartOf=` or `Wants=` an agent's unit: an agent that restarts or
drains must leave the whole builder graph running, or the mediator's
ten-minute drain can hold the agent and egress proxy down, and a want would
start a slot the pool does not run. Explicit builder upgrades still restart
the builder units and drain the mediator.

Install and reload `pool-builder-units` before `pool-agent` runs: an existing
pool still has the old Requires graph until that reload. Unit upgrades drain
before the agent restart while egress remains available. Only `pool-builder`
enables the units, after configuration and binaries exist.

A feature's binary moves under its stable link without any step's definition
moving, so nothing would restart what runs it: the builder's `restart` step
and the agent's `units` step name their binaries as `inputs`, and a new
bundle restarts, or hands over, exactly what it changed. A step added that
lays a binary needs it there too.

buildkitd's start step removes only network namespaces under `net/cni` that
are not mount points. A mounted one is the same boot's, left by a buildkitd
that was killed: buildkitd releases it on start, freeing its CNI address and
firewall rules. Removing it fails with `EBUSY` and keeps the builder down
(#2245); unmounting it first leaks what that release frees, one lease and
rule set per restart.

- Bound incomplete Git stderr lines as well as completed error messages. A
  forge controls sideband text; a line without a newline must not grow the
  trusted pool process's memory without limit (`pkg/gitprogress.Writer`).

- Bound every field a sandbox reports before a log line carries it — its
  words for a state as well as its error text — and an error that carries its
  answer, and log its report on a change of state, never on a change of its
  error text. The sandbox controls all of it and can change it on every
  poll; unbounded, it fills the pool's journal and pushes out the lines worth
  reading (`boundText`).

- Log a path a caller sent escaped (`URL.EscapedPath()`), never decoded: a
  `%0A` in it otherwise starts a forged line of its own in the pool's log.

- When classifying Git HTTP authentication from a trace, keep the trace on a
  bounded, drained pipe with data disabled and redaction enabled. Never send
  it to stderr or a file: a lent request may carry real credentials.

## A machine's placement

- **A machine is never restarted to be provisioned, unless its agent
  cannot wire it in place.** A placement that moved is applied on the
  running machine (`apply --restart-agent`, ADR 26-11-23-458); only an agent
  that answers `can-mount-in-place` with a failure has the machine restarted
  onto it (§6). Ask the agent placed, after the copy, never the one running:
  the placed one is what apply runs. Do not add a service to the restart
  around the mounts: Docker and containerd were its only candidates, and
  hold no declared path since ADR 26-11-23-993; another service on a
  declared path is deferred (the ADR's Deferred).
- **A placement the machine restarts onto applies nothing, before or after.**
  On §6's path `place` decides whether the machine restarts before it
  applies, and then only copies: an older agent's apply mounts the machine's
  volumes under services already running on those paths (ADR 26-11-02-023
  §3). The review of the mounting found the restart decided after apply,
  which started the new agent on every machine provisioned before it. The
  placement after the restart (`restarted`) applies nothing either: the
  agent started at boot, and an apply racing it would run `systemctl` under
  the identity re-exec of a box made from a snapshot, and wait on a boot's
  long first move.
- **The placement record is written only once the machine runs what was
  placed.** An apply in place records it once apply returns; one that fails
  records nothing, so the next start applies again. A placement the machine
  restarts onto records nothing; the one after the restart does. Recorded
  before the restart, a pool agent gone in between leaves a running machine
  whose record says current, no agent, and every request a 502.
- **A machine made running is a start from its create.** Between a create
  asked to start (`engine.CreateOptions.Start`) and the `startLocked` that
  places it, the machine runs with no agent: that window is marked booting
  (`beginBoot` before the create) and stopped, detached, on an error before
  `startLocked` begins its own boot (`buildMachine`; the boot mark still the
  create's). From that boot on, a failure is the start's: its `fail` stops
  the machine, and a caller gone mid-wait leaves the boot going on, never
  stopped under it. A new step put in that window, or a new caller of
  `ensureInstance` with `start`, keeps both. Why: a step that fails there
  (the service address, the bootstrap, a record write) left a stopped
  machine before; unbracketed, it leaves one running unplaced, answering
  nothing and billed until the box is deleted. Stopping past it stopped a
  box still booting whenever its caller went.
- **A tree goes into a machine through `provisioner.Place`, never a bare
  `guest.CopyTo`.** The archil and boxd guests copied with root's GNU tar
  and `--no-overwrite-dir`, which sets each directory the tree names that is
  already there to `0700` while it extracts; a copy cut short left it so,
  and every later copy keeps it. Their copy over exec no longer does, but
  the machines it left so are still running. `Place` restores the read and search bits
  the tree's own entries state after each copy. The repair is the pool's,
  not the box's: the agent in a box is the one its pins name, which can be
  older than this code, so a fix there never reaches the boxes already
  affected. Why: `/opt` left `0700` on a relaunched archil box put every
  platform tool out of the sandbox user's reach until someone chmodded it
  by hand (#1990). The restore reads its directories on its standard input,
  one run per mode, never as arguments: a placed tree can be a whole imported
  workspace, whose directories pass the guest's limit on a command's
  arguments, and the script stays linear in them. The owners it gives back
  are read the same way, one run per owner, from a file the scan keeps in
  the spool its caller names on the pool's disk, never `/tmp`, which on a
  pool machine is memory: in an imported workspace an owner's paths are
  nearly every file. A tree may state at most `MaxTreeOwners`, since each
  is a file the one shared pool agent holds open; a machine pool's import
  refuses a tree past it (`placedTreeOwners`), so one is never refused only
  at placement, after a transfer archived its source. A caller placing an
  account's tree names a spool; one that passes none is refused any owner
  but root, never given `/tmp`.
- **disco-vm and discobox each have an ADR 26-11-23-458**, about different
  things: disco-vm's lets a create leave its VM running, discobox's
  provisions a machine in place. Cite disco-vm's as "disco-vm ADR
  26-11-23-458". Why: the bare ID reads as discobox's, which machine code
  here cites too.
- **What runs in a machine straight after `engine.Start`, or a create asked
  to start (`engine.CreateOptions.Start`), does not assume
  systemd has settled.** At disco-vm be1c6f74 boxd's `Start` returns once
  boxd says the machine runs, and at b940c6d6 archil's once systemd is
  launched, so a placement, `provision apply` or a
  snapshot build's command may land mid-boot, before systemd's bus answers:
  `systemctl` sent then can fail on the bus at once, or return while systemd
  is still starting (discobox-ai/vm#180, boxd's sandbox image). A step that runs
  `systemctl` straight after `Start` waits until systemd answers first, as
  the snapshot command's `awaitSystemd` does, or tries a bus failure again.
  `/run/systemd/system` existing is not that; `discobox-provision apply`
  waits (`awaitSystemdBus`, since #1240). The pool's own `systemctl` in a
  machine waits too, in the command it sends (`stopAgentCommand`), since a
  moved placement's stop runs before apply's wait: the first version of
  that stop (ADR 26-11-28-686) sent a bare `systemctl stop`, repeating
  #1240. When the pin moves, compare what `Start` waits for, and check a
  box's start and restart on a live pool of that driver if it waits for less
  (boxd: done for #1238; archil: done for #1819). Why: the fake driver boots
  instantly, so CI cannot show a step that needs a settled system.
- **A guest whose init is not running (`machine.ErrGuestNotRunning`) is a
  gap to wait out, never a loss recorded on first sight.** On archil the
  guest's supervisor runs systemd again within seconds of its ending, which
  the halt before every stop and some fresh boots cause; `place` waits for
  the init and places again, and only an init that stays gone past the wait
  sets `machineRecord.GuestRepairNeeded`. A new path that reaches a guest
  and records it lost, or refuses a start, on one `ErrGuestNotRunning` must
  wait the same way. Why: recording it on first sight left healed guests
  refused until a manual repair (#2276), the same mistake as #1240's bus.
- **A start that fails with `machine.ErrGuestInitMissing` goes through
  `machineStartFailed`, and nothing that reports it names a repair.** That
  error means the guest's root lost the service its create set up, and a
  repair starts the same root. A new path that starts or resumes a machine
  through the engine records the lost root the same way, whatever state the
  machine reads after: `resumeLocked` once read a machine archil left
  running as "resumed by something else" and returned success. A caller that falls back to a fresh boot returns `ErrRootLost`
  first. A layer that adds
  repair advice to a failed start (`startOnUse`, the server's `ensureRunning`)
  checks `ErrRootLost` first, so check the outermost message a person reads,
  not only where the error is built. Don't tell the user the work is gone or
  to delete the box: the driver cannot tell a lost disk from a service
  removed in the guest. Don't read `init-missing` from a running guest's
  report as the same verdict: disco-vm says the reason can be temporary
  while a machine is created or started. Why: advising a repair that
  restarts a blank root sent the user around the same repair again (#2613).
- **A request into a machine with `RootLost` is never answered as running.**
  Archil left one up after the stop that followed its failed start. The pool
  answered `EnsureSandboxRunning` from its power state, so `discobox pull`
  went straight into a guest with no init and the user saw "could not be
  reached" instead of the lost root (#2613, found on Archil). A new path that
  answers a request as running checks `RootLost` as `answersRunning` and
  `startUnlessRunning` do. Leave the power state itself alone: `status`
  reports what the provider reads, and the stop paths (`stopContradicted`,
  `stopConfirmed`) must see the machine still running to try again.
- **A sandbox recorded as needing repair is reached for no agent.**
  `SandboxDialer` answers `GuestRepairError` for it. Don't cache an endpoint
  or dial around that check. Why: a dead guest behind archil's edge fails with
  a plain EOF, which replaced the repair message on the sandbox's record
  (#2610).
- **Answer that refusal by route, not by header.** It is answered in two
  places, `startOnUse` and `forwardToSandboxAgent`. The sandbox-agent API gets
  JSON. The worktree git route and a sandbox's ports get plain text. The
  worktree git route carries the sandbox-agent authorization header too, and
  git prints no JSON body, so a header check hides the repair command from the
  person fetching their work off the box (#2610).
- **A new error from `SandboxDialer` gets its pool API answer in the same
  change.** Answer it in the API's error shape on the sandbox-agent proxy.
  Why: unanswered, it is a plain-text 500 that a generated client cannot
  decode. Don't give it an untyped 409 in `mapRuntimeError`: the server reads
  an untyped 409 on a lifecycle route as "already exists" and drops the
  message.

## A provider's pause is not a sleep

A machine `engine.State` reads `Paused` is `StatusSuspended` only when the
pool's record says the pool froze it (`machineRecord.Frozen`, ADR
26-11-21-395 §4). Any other paused machine is one its provider paused
(`StatusPaused`), never `StatusSuspended`: `StatusSuspended` is a freeze the
pool made, and the code that acts on one (a suspend's completion, a sleep's
wake, the after-thaw steps) must not act on a provider's pause (ADR
26-11-16-619 §5). A provider's pause is reported as the pause it is
(`suspended` on the wire, through `stateFromStatus`, the pool API and a
refused read's header, never `running`; owner, #1523) and resumed by a start,
the state poll's included.

Never tell a sandbox agent it resumed (`autostop/resumed`) after a provider's
pause; deliver its runtime-config document alone (`deliverAfterResume`). Why:
`autostop/resumed` sets aside every wake now due and hands the next start's
notes over, which is right only after the pool's own freeze (`afterThaw`),
whose sleep the wake was set for; after a provider's pause it would drop a
wake that fell due across it, and the box would sleep with nothing to bring
it back.

That holds when `machineRecord.PoweredDown` is set too, for the state poll's
resume (`resumePaused` passes `pollResume`): a paused machine with no freeze
recorded gets its document alone and keeps `PoweredDown` (`pausedSleep`),
unless the resume restarts it. Decide it by what made the start, never by
what the start finds: a use's start, resuming the machine or finding it
running, ends the sleep (ADR 26-10-16-337 §7) and clears the record. Why:
#2586's first version ran `afterThaw` on the poll's resume; told it resumed
with no wake, the guest set aside only the wakes due by then, the record was
cleared, and the wake's start found nothing owed (#2518's fourth and fifth
occurrences). Holding every start for no wake instead would withhold a use's
after-thaw steps, which ADR 26-11-21-395 §5 gives every start.

Clear `machineRecord.PoweredDown` when a power-down on the sandbox's own
request fails with the machine reading running (`PowerDownSandbox`,
`readsRunning`), and keep it when it reads anything else. Why: that machine
never froze as far as the pool can tell, and the control plane makes no
wake start for a failed power-down; a later use that told its guest it
resumed would set aside wakes, and the next start's notes, that its running
harness never sees (#2645's merge review). Left pending, they cost one
sleep at most. Clear only a record that power-down wrote itself
(`markPoweredDown` reports it). Why: a record an earlier power-down left,
its sleep resumed early by the state poll (`pausedSleep`), still owes the
wake start the control plane holds for it, and clearing it drops that wake
(#2518's symptom).

Clear `machineRecord.PoweredDown` once a start has booted the machine
(`booted` in `startLocked`), whatever the start then returns. Why: a boot
hands over the wakes due itself, and its handover goes on detached when the
start's caller leaves (`finishBoot` returns `ctx.Err()`); a record left set
by that failed start made the next start tell the new boot it resumed
(#2586's merge review).

Begin what the state poll itself starts for a sandbox (its resume of a
provider's pause, `resumeInBackground`; its settling of a frozen machine,
`settleFrozenInBackground`) only after the poll's batch is published; a use's
or an explicit start does not wait for the poll. Why: the batch is stamped
when the poll has listed the machines, the control plane drops a report older
than one it holds, and a resume the poll began before publishing reported
`starting` first, so on a live boxd pool the server never saw the pause it
was meant to show (#1523).

- `Frozen` is written under the power lock before `engine.Pause` and cleared
  when the freeze fails, when a stop or a start finds the machine stopped, and
  after a thaw's after-thaw steps. A path that leaves it set on a machine that
  is not paused turns the next provider pause into a sleep nothing wakes. The
  one exception is a freeze whose machine cannot be read afterwards (below),
  where it is kept until the driver answers.
- A freeze has failed only if the machine is then running or stopped: judge
  an error from `engine.Pause` by `engine.State`, not by the error. Why: a
  pause that times out may have taken effect, and clearing `Frozen` on a
  paused machine makes it a provider's pause, which the state poll resumes.
  A state that cannot be read keeps `Frozen` and is seen `suspended`, and
  `settleFrozen` acts only on what the driver answers now, never on the state
  last seen: kept on a running machine, `Frozen` is settled once the driver
  answers; cleared on a paused one, nothing would put it back (#1274's merge
  score).
- Every "is it running" branch in `machinepower.go` has two more states: a
  paused or frozen machine is not running and not stopped. A branch that stops
  a running machine before something only a stopped one gets (a rebuild in
  place) stops a paused or frozen one too; the stop resumes it first.
- Bound every `engine.State` read made under a sandbox's power lock to judge
  a failed pause or resume, or to settle a freeze, with
  `machineStateReadTimeout`, and treat a timed-out read as the state unknown.
  Why: a driver that stops answering holds the lock, and every power
  operation on the sandbox, stop and delete included, until the read gives
  up; one bound for all of them keeps any one from holding it longer
  (#1561's merge score, t13).
- Resume a paused machine, the pool's freeze or a provider's pause, only
  through `resumeLocked`, and put what differs between them (the after-thaw
  steps or the document alone) after it, in `startLocked`. Why: the resume is
  detached (disco-vm stops a machine whose resume it cannot finish, losing
  what the pause kept), reports its states, and takes a machine found running
  after a failed resume as resumed by something else; a second copy drifted
  from it within one rebase (#1274).
- Every operation a client can ask for on a `suspended` box handles a
  provider's pause too: since #1523 both read `suspended` on the wire. Why: a
  suspend refused as not running for a box its provider paused was then
  resumed by the state poll, the opposite of what was asked (#1274).

## A machine's root

- **The pool never gives a machine a new root.** A rebuild is always in
  place, on the root the machine has (`rebuildInPlace`). disco-vm has no
  call that gives a machine a new root since it removed `Upgrade` (disco-vm
  ADR 26-12-17-654). Why: disco-vm makes every VM with its workspace on its
  root (disco-vm ADR 26-12-09-169), so a new root would take the sandbox
  with it. archil keeps an older VM's data disk until the VM is destroyed,
  without the pool knowing of it (disco-vm ADR 26-12-17-654 §2). Nothing in
  the pool reads whether a machine has a data disk: a branch on one is
  disco-vm's to make.

- **What the pool reads from a guest is bounded, and it runs nothing there
  to learn it.** A record the agent leaves in a machine is read with the
  guest's copy, its size and time capped, never by a command: the guest's binaries are the box's, and an unbounded read is the
  pool's memory. Why: the first per-start check ran the guest's `cat` and
  buffered its output whole, so a box could swap `cat` and take down the pool
  agent every sandbox of the pool shares. A command the pool must run there
  (a `systemctl`, a check) keeps only a bounded tail of its stdout and
  stderr (`tailBuffer`), never a `bytes.Buffer`: the first version of the
  placement's agent stop buffered the guest's stderr whole.
## Removing a machine

A machine's disk is its sandbox's only copy, so nothing removes one on a single
look. The volume reaper removes a sandbox's machine with its unheld tree, after
the trees' retention. An orphan, a machine of the pool's disco-vm scope that no tree
and no held sandbox names, is removed only if its name is a sandbox's
(`sbx-…`), and only once the same retention has passed since it was first seen
so (`machine-orphans`). A pool's disco-vm scope is the provider's naming convention,
not a fence (ADR 26-10-23-551 §4), so a machine of any other name in it is
never this runtime's to remove — but one: a snapshot's VM, named exactly
`snap-` and 24 hex digits (`isSnapshotMachineName`), which the snapshot sweep
destroys on one look when no done record names it (ADR 26-11-03-986 §5),
since it holds no sandbox's work and nothing says how far its build got. Each
pass keeps to its own exact shape: a sweep that matched a bare prefix would
take an operator's `snap-foo`, and one that grew a third shape needs its own
reason here. A sandbox's machine made from a snapshot is made again fresh
only before its agent has ever answered (`snapshot-proven`, written where the
answer is seen): after that its disk is the sandbox's work.

A sandbox's machine is removed for a cut-short create only while its
`machine-create-begun` mark stands (ADR 26-12-09-772), and the mark is cleared
only once the machine record names the machine a create returned, before
anything is placed in it: cleared any earlier, a pool agent stopped in between
leaves a record naming the machine replaced, and no mark. Read
a mark whose presence removes a machine as an error when it cannot be read,
never as present: a look that did not answer is not one that saw the mark, and
reading it as present destroys a sandbox's work on an I/O error. Nothing takes
over a machine by name while the mark stands, a `machine.ErrExists` answer
included: a box placed on a marked machine is one the next start destroys. The
one exception is a mark beside a machine record that names the very machine of
the name (`settleCutShortCreate`): the record is written only once a create
returned that machine, so the mark is stale (a pool agent stopped between
the record and `endCreate`, or an older one that ignored marks), and the mark
alone is cleared. Remaking there destroys a finished machine and its data
volume.

That exception holds only while every driver the pool agent links gives each
machine it makes an ID of its own: archil's sandbox ID and boxd's VM ID do,
but disco-vm's `machine.Instance` does not promise it. Check any driver newly
linked into the pool agent for it: one that gives a machine made again under
the same name the same ID has its half-made machines kept as finished, which
is #2285 again.

## A driver call that outlives its caller

- **Every guest call a start's placement makes goes through `placeStep`**,
  with a bound of its own, never the start's context alone. Why: that
  context is the server's request, bounded only by the server's whole start
  budget, or for a create not at all, and an archil guest call that never
  answered held a box's power lock for over 20 minutes under a start, and
  50 under a create, with nothing logged of what it waited on (#2319). A guest call ends with its context
  (`machine.Run` kills the process), so its own deadline is enough; a
  driver's stop is not, and goes through `driveDown` (below).
- **No step of an accepted power operation runs on its request's context.**
  A start, restart, ensure-running or create runs on the context `runOp`
  makes (`context.WithoutCancel`), and a step that only its request bounded
  takes `requestBound` (`awaitAbandoned`, `driveDown`, Docker's calls before
  the boot). Why: a server restart ends the request, and an operation cut
  there leaves the box half done for the retry to find (#2446, #2443). A new
  step, or a new operation, that takes the request's `ctx` inside the body
  brings that back.
- **A cleanup that runs because the request's deadline passed is `detach`ed.**
  A stop after a failed start, a boot's wait for its agent: `context.WithoutCancel`
  alone keeps the request's bound, and `driveDown` then abandons the stop at once
  and leaves the machine running. Why: the first version did, and only a deadline
  reaching a cleanup shows it (#2446).
- **A digest of a generated request type goes through `optJSON` and
  `canonicalJSON`.** An unset optional marshals to nothing, which is not JSON,
  and a map marshals in random order. Why: either keys no create, or a different
  one each time, so no create ever joined or read a kept outcome.
- **A request registers before it waits for the power lock, and every way
  out removes the registration.** A power operation takes `lockPowerOp` (or
  goes through `runOp`), which registers; housekeeping takes `lockPower`, which
  does not. Why:
  a registration that outlives its request keeps every later retry from joining
  the start in flight, and the retry runs the start again.
- **A fixed bound the pool sets inside a start is well under the server's
  start budget** (`defaultPoolAgentStartDeadline`, thirty minutes, served
  less a margin by `callbudget`). Why: a longer one never fires on a start,
  since the request ends first, and the error then names no step; the first
  version of `placeApplyTimeout` was thirty minutes (#2319). A create has no
  budget at all, so its restart into moved bundles has only the pool's own
  bounds.
- **Judge an apply by its heartbeat, and cap one that heartbeats only far
  past any data move** (`placeApplySilence`, `placeApplyCeiling`). Why: its
  wiring in place may move a box's data onto its volume, and an entry cut
  short is copied again from the start (`finishCopy`), so a cap shorter than
  the largest entry's copy fails that box's every start (#2319). The
  server's start budget is such a cap too: only a create's restart gives a
  move longer than a start. And a heartbeat comes from a timer, so it proves
  the apply is alive, not that it moves: without the ceiling, a wiring
  stuck on a volume that never answers heartbeats for ever.
- **An apply of an agent that heartbeats is judged from its start**
  (`agentlayer.Heartbeats`, `newApplyActivity`), never only once its first
  heartbeat is heard. Why: an exec that never starts or never relays a byte
  is #2319's guest that stopped answering, and judged only after a
  heartbeat it got the fixed 25 minutes, which a start from stopped runs
  out its budget before (#2319's review). `Heartbeats` reads the agent's
  binary for `ApplyHeartbeat`'s text, so that text stays the literal apply
  writes.
- **Size a guest call's bound by what bounds its work, not by the box.**
  The imported tree's copy and its restores take as long as the tree is
  large, so they are judged by progress; its flush writes back only what
  the guest's dirty-page limit let the copy leave, a share of its memory,
  so it gets a fixed `placeFlushTimeout`, not the ceiling; and a copy never
  shares a step with an apply. Why: a fixed bound a large box outruns fails
  every create of it, since the next create copies the whole tree again; a
  silent step given the ceiling lets a dead guest hold a create's lock for
  two hours; and a copy inside an apply's step got the apply's 25 minutes,
  not a copy's 5 (#2319's review).
- **No bound on a guest call is lifted for good by what the guest writes.**
  Why: the guest's binaries are the box's, and it can write the heartbeat
  itself; the first heartbeat bound had no ceiling, so a box could hold its
  create's power lock, and with it its credentials and its machine, for as
  long as it liked (#2319's review).

- **A machine's stop or removal goes through `driveDown`**, never a bare
  `engine.Stop` or `engine.Remove` under the power lock. Why: a driver that
  ignores its context (archil's kill, disco-vm's background-context shutdown)
  held a box's power lock for 47 minutes, and every retry of its archive
  queued behind it (ADR 26-12-02-430).
- **A new driver call on a sandbox's machine waits for an abandoned one**
  (`awaitSandboxMachine`) when it starts, resumes, freezes or makes the
  machine. Why: an abandoned stop may still land on a machine started after
  it.
- **An abandoned call is marked in the lock tree, not only in this
  process's memory** (`<machine>.abandoned`, `handover.Mark`). Why: a
  handover's old agent lets go of the power lock with its abandoned stop
  still running, and the new agent must see it before it starts the machine.
- **Every stop site through `driveDown` checks `ctx.Err()` before it trusts a
  state read under that context** (`stopMachine`, the in-place restart in
  `startLocked`). Why: a driver may answer a cancelled read with what it last
  knew (disco-vm's fake driver reads stopped), which made an abandoned stop
  read as done and let a start follow it. The second site was missed once.
- **Check `ctx.Err()` before recording a state read with `observe`**, as
  `status` does. Why: `readSandboxes` cancels the reads still running when one
  fails. A driver that answers a cancelled read "stopped" would make stopped
  the state last seen of a running machine, and the next read that gets no
  answer would report it.
- **A retry repeats the step whose outcome was unknown.** The server sends a
  stalled create again and takes its success as the box having come up (ADR
  26-12-12-853 §4). When a step newly ends stalled, check that the retry does
  not find the machine running and answer without that step. Why: the first
  fix for #2686 made the agent's wait stalled, and the retry then answered
  running in a millisecond while the agent was still down (`agent-unseen`).
  A mark that says a step's outcome is unknown is removed only where that
  outcome becomes known, or where an operation's result makes the step moot
  (a stop someone asked for). A stop the pool makes on its way to a start, or
  after a failed one, keeps it. Why: in #2686's review the mark was first
  removed by every stop, then by `stopLocked`, and each time a retried create
  answered success with the box left stopped.
- **Both stop sites classify a failed driver stop the same way**
  (`stopConfirmed`, then `outcomeUnknown`, ADR 26-12-12-853 §1): a change to
  how one reads or marks a failed stop is made at the other in the same
  change, and so does a stop the driver reports done (`stopContradicted`).
  Why: the in-place restart's stop was left unmarked once, and its
  failure on archil (`did not stop within … may still be running`, no
  sentinel) settled a create `failed`, which is #2441's case. #2518's review
  found the same gap for a stop reported done.
- **A driver's errors are read in one place, `sandboxruntime.DriverUnanswered`**,
  which the server's `providers/discovm.unreachable` calls too: a remote
  driver or transport is added there, and each caller keeps only its own
  exceptions (the server's `ErrEndpointRefused`). Why: the two modules once
  held two copies, which had already begun to differ.
- **`stoppedReadProves` is an allow-list.** A driver joins it only once it is
  shown to read stopped only for a stopped machine (#2476's question), never
  by being left off a deny-list. Why: archil's read folds a stuck stop into
  stopped, and a driver trusted by default would answer the first stop of an
  archive or repair as landed when it never did. The list protects that
  first answer only: on the server's retry, archil's attach refuses a
  machine that is not running or paused, stopping included, so the retried
  stop reads as done and the stuck stop settles one backoff later. That
  stays open until #2476 decides what archil's read can prove.
- **Waiting on an abandoned call ends with the caller's context, as an
  error that wraps it**, never as a refusal. Why: the server settles a
  teardown the agent refuses as `failed`, and retries one it gets no answer
  to (ADR 26-11-24-783 §2).
- **A test that hangs a driver call registers the cleanup that releases it
  after it makes its machine fixture.** Cleanups run last first, and the
  fixture's cleanup waits for every abandoned call to return. Why: a released
  call still removes its mark under the fixture's temp directory, and one that
  did so while `testing` removed that directory failed the test (#2731).
- **A test that uses a machine fixture after the `t.Run` that made it checks
  first that the fixture is not nil, and skips if it is.** Why: on Windows
  the fake driver skips the subtest, `t.Run` still returns true, and the
  parent test goes on with a nil runtime. A fixture used only inside its own
  subtest needs no check.

## The API on an ingress URL

- The agent's API is on its machine's ingress URL, which may be on the
  internet (a boxd pool machine's, ADR 26-10-09-106 §3, disco-vm ADR
  26-11-14-610). Only `/healthz`, `/readyz` and `/metadata` answer without
  a token, and they change nothing and say nothing secret — and `/tunnel/*`
  on a machine pool reached only through an edge (`Config.Tunnels`, ADR
  26-10-29-481 §2), which is spliced onto the proxy unit's tunnel listener and
  names no caller until the mTLS inside a stream completes at its service. A
  tunnel path that reaches anything not behind that mTLS is a finding; every operation of
  the generated API has a scope in `requiredPoolOperationScope`, and an
  operation added without one is reachable with any token minted for the
  pool (`TestEveryPoolOperationRequiresAScope` walks the generated names; a
  route shipped without one twice). A request proxied into a sandbox never carries the token that
  authorized the hop (`serveSandboxProxy` drops `Authorization` but the sandbox
  agent's own). Why: code in a sandbox could otherwise replay the control
  plane's token at the pool's URL.
- Nothing of a pool's builder is conditioned on its runtime: the agent
  prepares it, and the mediator serves it, on a machine pool as on a Docker
  pool. Why: the two provide the same functionality (ADR 26-10-27-767), and
  a builder unit whose configuration the agent did not write fails `apply`'s
  start of it, so a machine pool would never finish provisioning. On a
  machine pool a build runs beside the provisioning key and the driver's
  machine token, which reach the provider's org: a change that widens what a
  build can reach on the pool's host (its mounts, its network, the runc
  wrapper) is judged against that. Nothing on the builder's path may assume
  a Docker pool's network either — the pool's name resolves on a pool
  machine only through `ensurePoolName`, which this path has missed once
  already — and that name is the hosts file's, never a resolver's: a build
  step's forwarder dials the pool proxy by it with the owning sandbox's
  client certificate, so whoever answers it is handed that sandbox's egress.
  The registry is not named that way: buildkitd pushes to it on loopback.

## How a driver carries a pool

- **Whether a driver carries a pool, and how, is `sandboxruntime.PoolFencing`
  alone**, decided from disco-vm's capabilities, never a driver's name (ADR
  26-11-11-963 §5, ADR 26-11-16-619 §1). The server's pool create and pool
  machine, the agent's hop and the machine runtime all ask it. A check that
  reads `Bare`, `Networks`, `Egress` or `URLs.Credential` on its own to
  accept or refuse a driver is a second rule that will drift from it. On a
  driver fenced at its edge, nothing is placed on a network and the
  sandboxes' fence closes DNS; a change that drops either loosens a fence the
  guest's root cannot.

## A machine's ingress port

- **A sandbox machine's ingress service port belongs to the guest's root, not
  to the sandbox agent.** The sandbox user has passwordless sudo, so the agent
  in a box can stop the sandbox agent and bind that port itself. Whatever the
  driver publishes there is an inbound channel that neither the egress fence
  nor the pool proxy's audit sees. So a sandbox's machine, and a snapshot
  build's, asks the driver for no ingress URL, strictly, and for its pool URL,
  strictly (`createOptions`; disco-vm ADR 26-11-14-610): boxd gives it no
  ingress: it deletes every other proxy and closes the default one it gives
  every machine, which it cannot delete, by locking it to port 0, where no
  guest can listen (disco-vm ADR 26-11-14-454). The machine keeps its DNS name
  and certificate at `https://<machine>.<zone>`, which answer boxd's 502, and
  reports no ingress URL. A driver that cannot withhold one (docker,
  fake) refuses the machine. The
  driver is trusted to keep to a strict request; nothing polls a machine for
  a URL, and a machine made before the request keeps its URL until it is made
  again. The pool's own machine asks for its ingress URL, strictly, since the
  server reaches the pool agent there and nowhere else. A change that adds,
  keeps or relies on a sandbox machine's ingress URL, drops either strict
  request, or has a caller fall back from one scope to the other, is judged
  against that: "the agent answers nothing else there" is never a
  control, because the guest's root, not the agent, decides what answers. The
  credentialed edge form (ADR 26-11-16-619 §2) uses the machine's pool URL
  with ingress off. The pool keeps the edge credential in memory and sends
  it by the driver's header over HTTPS with HTTP/1.1. The provider's edge
  must consume the credential and forward the request without its header.
- **The pool machine's own listener, behind such an edge, takes a credential
  too** (ADR 26-11-16-619 §2). The server's is its own, held in memory and
  never placed in the machine. The sandboxes' is one token they share, read
  from `bundle.SandboxEdgeCredentialFile` and handed to each in its
  runtime-config document. Neither goes in the bootstrap, the server's
  record on the pool's row (`poolRuntimeState`, which keeps only the
  expiry), or a log, and a sandbox is never given its own machine's
  credential: that would let the guest's root reach its own URL past the
  fence. The sandboxes' token does stay in the pool agent's per-sandbox
  runtime-config record and the sandbox's kept document, as an origin token
  does: `WithoutPrivateKeys` must not strip it, since a renewal is a new
  revision only by what the record holds.

## The sandbox agent's TLS

- How the pool reaches a sandbox's agent is what that sandbox's bootstrap told
  it, recorded when it was written (`agent-tls.json`, ADR 26-10-29-481 §3),
  never what the agent says of itself and never the pool's current setting.
  Why: every path that delivers a runtime-config document — a boot, a resume,
  settling sources — runs before any status poll, and the first document
  carries the sandbox's client key; learning TLS from the agent once sent that
  document in plain HTTP to whatever answered first.
- What a runtime-config document holds that is private is taken out by
  `sandboxconfig.RuntimeConfig.WithoutPrivateKeys`, on both sides. Why: the
  pool and the sandbox once each had a hand-written copy, and a key added to
  the document and missed in one copy is a key kept on a data volume an export
  carries, or answered to a caller.
- A keypair the agent serves is placed at every start, not only when its box
  is made. Why: a certificate that expired while its sandbox was down, with no
  start placing a renewed one, locks the pool out of that sandbox for good.

## The control-plane channel

- yamux's `ConnectionWriteTimeout` ends the session for a ping
  (`cpmux.keepAlive`) and for a stream's acknowledgement
  (`cpmux.acceptStreams`). A stream's write that exceeds it fails alone. Why: a
  comment once said a blocked write closed the channel, and reasoning about how
  soon a dead channel is noticed rested on it.
- `cpmux.Session.Accept` returns an error only when the session has ended. A
  stream that names no target is closed on its own, and each target is read off
  the accept loop with a deadline. Why: a
  stream the far side gave up on during a write stall stayed silent and held up
  every stream behind it, and one bad stream closed the channel.
- A stream that cannot be acknowledged ends the session, and yamux's
  `StreamOpenTimeout` stays on. Why: the pool agent's standing loops call the
  control plane with no deadline, so a request nobody will answer stops its
  loop while pings still succeed. Keeping the session up for such a stream was
  tried and did exactly that.
- The time to notice a dead channel (ping interval plus timeout) plus the
  status interval stays under `model.PoolHeartbeatTimeout`. Why: otherwise one
  dead channel marks a healthy pool as stopped answering.
- The channel is a standard binary WebSocket, never an upgrade to a protocol
  of its own, and keeps its pinned TLS inside. Why: a hosted edge forwards
  WebSockets and need not forward anything else — a custom upgrade answered
  and then carried nothing past boxd's edge — and the edge's TLS is not end
  to end (ADR 26-10-31-152). A change to the handshake is tested through a
  proxy that refuses other upgrades
  (`TestTheChannelOpensThroughAnEdgeThatForwardsOnlyWebSockets`), not only
  against the agent directly.
- The channel's WebSocket is asked for over HTTP/1.1 alone (`cpchannel.http1`),
  with ALPN offering only `http/1.1`. Why: a WebSocket opens with an HTTP/1.1
  Upgrade, so through any HTTPS front that offers h2 a transport that
  negotiated it would never open the channel, and a test against plain
  `httptest` would not notice (`TestTheChannelOpensThroughAnHTTP2Front`).

## The status loop is the only thing that pushes status

- **A status waiter only wakes the loop** (`statuswait.go`, `waitForChanges`;
  ADR 26-11-03-815).
  It never polls the status or pushes a report itself: the control plane
  keeps the last status written, not the newest, so a second pusher would let
  an older report land after a newer one.
- **What decides that a report was accepted is read before the report's time**
  (`pollAndReport`). The control plane passes over a report whose `probeAt` is
  older than the sandbox's last state change, and answers as if it took it. Read
  `acceptedReportOf` and `stateChangesSoFar` before `probeAt` is taken, or a
  state that is accepted in between has the poller record a report that the
  control plane dropped, and an unchanged status is not sent again for 10 minutes.
- **Anything that changes what the control plane holds of a report, other than a
  report, must make the poller forget the last one** (`statusreport.go`). The
  poller compares a status with what it last sent, not with what the control
  plane holds. An edit of a tag is recorded by the control plane directly, so a
  sandbox that put the old tag back before the next poll was not reported, and
  listings showed the edit for up to 10 minutes.
- **A waiter must not spin.** Every way a wait can come back without holding —
  a failure, a 404, no version, the named version answered at once — is
  followed by a pause, or one sandbox with an older or broken agent costs a
  connection per millisecond. So is a *changed* version: the box decides what
  its version is, so a hostile agent moves it on every answer, and each wake is
  a status computation and may be a control-plane write. Wakes for one sandbox are spaced by the pool
  (`sandboxAgentStatusWakeSpacing`), never by what the sandbox answers.
- **A tick's list does not undo a newer start or stop.** Listing sandboxes is
  not instant, and a start delta that arrives during it is newer than the
  list; `waitOn` leaves any sandbox whose state changed after the list was
  read as the delta left it. Order them by a count of changes, never by
  `time.Now()`: Windows' clock gives a change and the listing the same time,
  and the first draft, comparing times, failed there.

- A prepared suspend receipt is not evidence that freeze happened. Recovery
  verifies runtime suspension before completing it; every power transition
  drains pending completion before changing that evidence. A committed frozen
  receipt remains evidence even after a later instruction changes runtime state.

- A protocol probe retains the intended sandbox ID in its token; discovery
  must never widen sandbox-scoped mutation authority to the whole pool.
- Serve HTTP inside a WebSocket on a stream with resettable deadlines.
  `net/http` interrupts speculative reads with a temporary expired deadline;
  `websocket.NetConn` permanently closes on that interruption. The create
  stream uses `net.Pipe` between HTTP and the WebSocket bridge for this reason.

- Dial error handling uses the platform's socket error: Windows net.Dial
  returns Winsock's WSAECONNREFUSED, which does not match its POSIX
  compatibility ECONNREFUSED constant. Keep the real listener-replacement
  test running on Windows; synthetic POSIX errors alone missed this mismatch.

## Bootstrap fields reach older agents

An agent reads its bootstrap file with `DisallowUnknownFields`, so a field a
server adds to `Bootstrap` makes an agent from before it refuse to start. Such
an agent still meets a new server: a provider's pinned or override agent
bundle, or the previous release's. A server writes a new field only when it
means something the older agent could not do anyway, and leaves it out
otherwise: `sandboxOs` is written only for a pool whose sandboxes are not
linux, since an agent that is given none declares linux (#1010).

The same holds one level down, for what a pool agent writes into a sandbox:
`sandbox.json` is read by the sandbox's own pinned agent (ADR 0114), which can
be older than the pool agent writing it. A value a sandbox agent checks
strictly, such as `apiVersion`, is written only as the pinned agent's bundle
declares it reads (`sandboxconfig.AgentReadsLabel`, read through
`assetcache.Cache.AgentReads`), never by a release floor that a `manual`
box's pin never reaches (ADR 26-11-24-519). A Docker container keeps the file
it was built with, so a create whose agent does not read the recorded value
(`sandbox-config.json`) rebuilds the container; never drop a value from the
agent's reader while a container can still hold it.

A new read the pool makes of a bundle's content must keep working for a box
whose bundle its registry no longer holds: main builds are pruned after
fourteen days, and a box on `manual` keeps its pin. The pool already holds
what it placed (the agent's manifest and its extracted layer), so anything
more is read once, while the bundle is new to the sandbox, and remembered
beside the tree, never asked for at every create or start. `sandbox-config.json`
is that record for what the agent reads. A box from before it is asked once;
where its bundle cannot be read, the layer last placed in it booted on the
legacy file, which is recorded in its place.

The pool API's request bodies are just as strict: their schemas in
`api/openapi/pool.yaml`, `GitSource` among them, are `additionalProperties:
false`, so a field the server adds to any request body (a create, an update,
a pool-sync) fails every such request to an older agent. Send a new request
field only to an agent that declared it takes it on its status report
(`sentinelBodyPlaces`, `sourceDefaultBranch`, `poolSyncListAge`), recorded on
the pool and checked in `server/providers/poolruntime`'s `poolAgentClient`.
`upstreamUrl` went out ungated once, and `defaultBranch` and a pool-sync's
`knownPoolsAgeMs` nearly did (#245, #1643).

An opt-in setting a pool turns on, such as `profiling`, is written only while
it is on, so a pool that never sets it keeps starting on an older agent. One
that sets it on a pool pinned to such an agent stops that pool until it is
turned off; say so where its user reads about the setting (the OpenAPI
description and the CLI flag's help) as well as in `pool-agent/DESIGN.md`
"Runtime Observability", since a diagnostic switch taking a pool down is not
what its user expects.

## Image reclamation (`imagereap`)

- A stamp's order only ranks the images stamped together. An image that
  already has an arrival (the current sandbox base, stamped as it landed)
  falls behind every image a later pass stamps, so a pass must never rank an
  older build above the floor's holder: it stamps the holder again at its own
  build (`stampOrder`), or the floor moves to an obsolete build (ADR
  26-11-13-655). After a pass, the floor is on the newest build among the
  images it stamped and the holder, whatever order they arrived in.
- A keep reference and an image's references are compared in one normalized
  form (`normalizedReferences`, `repositoryOf`). Matching one of them by the
  raw string lets a `name:tag@digest` or fully-qualified keep entry protect a
  repository's floor but not the image it names.
- `discobox admin pool clear-cache`'s help (`cli/internal/cli/pool.go`,
  regenerated into `docs/public/cli.md`) states what a clear keeps. A change
  to the reaper's rules changes that text in the same change: it is the only
  description a user reads, and it went stale once already.

## In-machine credential endpoints

On a machine pool whose driver declares in-machine auth, anything that
originates traffic on the pool's machine for a sandbox — the proxy, BuildKit
and its build steps, a new bridge or forwarder — must stay behind the
`discobox_in_machine` rule set, and only the engine's dialer (`engineDial`)
sets `engineMark`. Do not give another connection the mark. A unit that sends
a sandbox's traffic loads the set itself before it starts
(`ExecStartPre=/usr/local/bin/discobox-pool-agent in-machine-fence`, which
`bundle`'s `TestSandboxTrafficUnitsLoadTheInMachineFence` holds), never only
`After=` the agent: a reboot clears the kernel's tables, and `Wants=`/`After=`
start a unit even when the agent's start failed. It reads the bootstrap as
the agent does (`Load`, `Validate`, the unit naming the file), and the unit
has no start limit (`StartLimitIntervalSec=0`), so a load that fails at boot
is retried rather than leaving the pool up with no proxy or builder. Why: boxd's metadata adapter
mints the owner's org-wide token for any request from the machine, asking for
nothing, so a sandbox that reaches it through the proxy or a build step
escapes to every machine in the org (ADR 26-11-11-080 §9).

`defaultGateway` reads the route table exactly as disco-vm's boxd driver
does (its unexported `defaultGateway`, `pkg/machine/boxd/vmtoken.go`). When
the disco-vm pin moves, compare the two. Why: the address fenced must be the
one the driver asks; until disco-vm exports the resolution, they are two
copies.

## Storage accounting

- **A figure subtracted from the filesystem line is on that filesystem.**
  The remainder a reader shows is `filesystem.usedBytes` less what the sweep
  attributed, and statfs measures one filesystem: a VM pool's cache disk
  (`vm-image/discobox-mount-storage`), or a shared daemon's storage, is not in
  it. A new walked tree is passed to the walk's `elsewhere`, and a new figure
  from another store says which filesystem it is on, or the remainder is
  understated by it and its clamp at zero hides the gap the report exists to
  show (ADR 26-11-14-896 §4).
- **The machine runtime measures nothing because no registered driver keeps
  a machine on the pool's disk.** Registering one that does (disco-vm's
  `local`, which keeps machines under `machine.Config.Dir`, `layout.
  PoolMachines`) must make `MachineSandboxRuntime.DiskUsage` measure them as
  each box's `layerBytes`, or those disks are counted nowhere and nothing
  errors (ADR 26-11-14-896 §1).
- **The proxy control client has one construction.** `RunAgent` builds it
  for the runtime's purge and the relay alike; a second construction with its
  own policy for an unreadable key once made the documented one unreachable.
- **A splice that ends a direction with `CloseWrite` needs a full close for a
  connection without one.** A copy that only half-closes when it finds the
  method tells a connection without it nothing: the peer never reads EOF, and
  the splice holds its goroutines and the far connection until the peer
  writes or closes. `discobox-vsock-guest`'s Docker proxy did exactly that
  when its listener was first framed, before a framed connection had
  `CloseWrite`.

## A timer guarding a wall-clock expiry reads the wall clock

Anything that replaces a credential before its `exp` (the proxy unit's
resolve token, `startResolveTokenRefresher`) decides when by the wall clock
(`time.Now().Round(0)`), checked often, never by a ticker's or timer's period.
Why: Go's tickers run on the monotonic clock, which stands still while a laptop
sleeps or a `vz` pool's VM is suspended, while the control plane checks `exp`
against its own wall clock. Timed by a 20-minute ticker, a token that expired
across a nap was held for up to 20 more minutes of waking time, and every
resolve in that window was refused (#1282).

## Image lists on a shared daemon

Narrow an image list that runs under a deadline by `reference` (one
repository) and check labels on the returned summaries; do not hand the
daemon a `label` filter for it. A containerd image store reads every image's
config to check a label filter, even with `reference` also set, so the call
costs as much as the host has images, not as much as it returns, and a local
Docker pool's agent talks to the host daemon, with every image on it. Why: the
snapshot list took ~40s on a host with ~2,300 images and outlasted the
resource report's 30s deadline on every pass (#1686). `imagereap`'s
`labeledImages` is the one exception, not a pattern to copy: its images span
an open set of repositories, so it filters by its reclaim label alone and can
spend its whole `imageReclaimTimeout` listing. Keep every other step of the
cache clear that waits on another process (the prune, the snapshot clear) on a
deadline of its own (`buildPruneTimeout`, `snapshotClearTimeout`), never on
the reclaim's, so a slow reclaim list cannot starve it (#1699).

## A handover

- **A listener the agent, proxy or mediator serves is a socket systemd
  holds.** Add it to `poolSockets` (`units.go`) under a name of `poolunits`,
  take it from `handover.Listeners` by that name, and bind only when it was
  not passed. Why: a listener a process binds itself is one a new process
  beside it cannot serve, so a handover cuts it, and a restart refuses what
  arrives while it is down (ADR 26-11-26-536 §4). The one exception is a
  process's profiling listener (`pprofserve`, ADR 26-11-24-418): it is bound
  by the active process, once it holds its active lock, and closed with its
  token before it lets go. Why: a profile and its token are one process's, so
  a socket two processes share would serve the wrong one's, and a profile cut
  by a handover is only a diagnostic lost.
- **What runs once per pool runs on the loops context** (`untilDrained`):
  a reporter, a poll, a reaper, a sweep. Why: a draining agent runs none of
  them, or two agents report and reap at once.
- **A loop that removes what its process does not hold starts through
  `sweepsAfterDrain`** (a proxy's, behind `SweepGate`). Why: the first
  handover on a live pool had the new agent's image sweep remove the
  draining agent's snapshot build container mid-build, which then recorded
  the build as failed.
- **A draining serve treats its listener closing as a drain**, not a
  failure: it waits out what it accepted and returns nil. Close its
  listener, never cancel its context, to stop it accepting: the context is
  the quick stop's (`SIGTERM`).
- **`units apply` never stops the mediator while the slots are down.** Its
  stop drains builds for up to ten minutes (`buildkitagent.BuildDrain`). The
  slots' sockets are bound again first, and the mediator's only once the slot
  serves. Why: the first draft stopped both in one call, which on a pool's
  first apply with slots held its egress and agent down for a build's drain.
- **Every slot socket is stopped before the slots, when any of them moves,
  and `units start` waits out an apply that holds the units' lock.** Each
  socket starts an instance of its own (`discobox-pool-units@<socket>`), and
  `rebind` stops every instance before it starts the sockets again. Why:
  traffic on a socket nothing serves starts `units start`. Returned at once,
  it had its socket start it again until the socket's trigger limit
  (20 in 2s) failed it; one service shared by every socket had systemd
  refuse to start the sockets beside the one whose traffic started it,
  which left the DNS and proxy-control sockets down under traffic on the
  dev pool.
- **An apply binds the slots' sockets when one moved since the last apply
  recorded them, or one is not listening** (`socketsToBind`), and neither
  binds them nor closes one the pool no longer has (`removeStale`) while a
  slot drains. Why: a refused or failed bind left the socket files laid
  and the next apply saw nothing move, and a bind stops every slot, which
  would cut one draining.
- **The pool's maker reaches a bundle from before slots too.** It runs the
  feature's units step only where the bundle has one (`unitsCommand`), and
  says whether the box hands over in the environment, never the bootstrap
  ("Bootstrap fields reach older agents").
- **A slot's process exits with `handover.DrainedExitCode` after a drain, and
  only then.** The units restart every other exit, a clean one included
  (`Restart=always`, `RestartPreventExitStatus=`). Why: `Restart=on-failure`
  left an agent that exited 0 for any other reason down, and nothing started
  one whose listener systemd does not hold.
- **A slot says `active` only once nothing before serving can fail.** Build
  its listener, channel and front before `NotifyReady`, and the engine,
  fencing and runtime before `StatusActive`; after that, only serve. Why: the
  old slot is drained on readiness, and `units apply` stops the new one only
  while the old has not begun to drain. One that fails after saying so
  crash-loops while the old drains away.
- **A drain is taken only with its draining mark held**
  (`handover.DrainRequested`): a signal whose mark cannot be taken is
  refused, and the process serves on. Why: a process that drained unmarked
  let the one taking over sweep what it still held; one that kept its lock
  unmarked instead left nothing accepting for the drain bound.
- **`units apply` never stops or restarts a slot that drains**, and records
  the new slot before telling the old: it finishes a half-told handover
  (`finishHandOver`) rather than leaving the untold unit serving. Why: a
  rollback that restarted the old slot cut every stream it carried, and ran
  the new binary anyway.
- **A drain ends a process with `handover.DrainedExitCode`, whatever else it
  ends.** A first report, or any work a drain cancels, that fails because of
  the drain must not cut what the process serves or end it with another
  code (`serveTakingOver`). Why: the report's failure cancelled the drain's
  context, cutting every stream, and the exit 1 restarted the slot.
- **A drain judges what a connection carries by what it is, never by how
  long it was quiet** (`cpchannel.Channel.Drain`): the control-plane socket
  is served as HTTP, so a connection between requests is idle and one in a
  request is not. Why: a quiet rule (500ms) cut streamed and long-poll
  answers whose gaps were longer.
- **A draining process ends what it holds open between requests at once**
  (the proxy's DNS connections, `dnsforward.Server.Drain`; idle keep-alives
  on the proxy's HTTP and the control-plane channel). Why: a sandbox keeps
  its DNS connections open, so a drain that waited on them ran to its 30-
  minute bound on every pool, and refused the next upgrade until then.
- **A refusal because a slot drains is "try later", end to end**: `units
  apply` exits `bundle.UnitsDrainingExitCode`, the maker's units step
  reports it (`report-draining`), and the server reconciles again without
  recording a failure (`sandbox.ErrPoolSlotDraining`). Why: read as a
  failed provision, it marked a pool that serves as it was as one whose
  box did not apply.
- **A handover whose new slot never took over is a failure, end to end,
  until it takes**: the state records it (`takeOverPending`), `units apply`
  exits `bundle.UnitsTakeOverStalledExitCode` and the server records
  `sandbox.ErrPoolTakeOverStalled` as the pool's failure, though nothing is
  replaced. Why: read as a drain, it showed a pool whose new connections
  find no agent as an upgrade held back on a drain.
- **The first upgrade never leaves a pool with nothing serving.** The units
  from before slots stay on disk until slot a serves, and a failure after
  they stopped restores them (`restoreLegacy`), closing every rendered
  socket, stopping the `units start` instances traffic began and removing
  the socket files, so no slot starts beside them and the retry binds
  every socket, the mediator's included. Why: every pool takes the first
  upgrade once, unattended, and a failure part-way left nothing serving
  its ports until the next reconcile. (A later rebind or `removeStale`
  that fails does not restore what it stopped.)
- **A check that reports a stuck state runs after the code that repairs
  it, never in front of it** (`takeOverVerdict` is deferred to the end of
  `apply`). Why: an early return on a pending takeover skipped
  `finishHandOver`, the restart of a stopped slot and a socket's rebind, so
  the stall it reported could not end. The stall also clears only once the
  agent *and* the proxy say `active`, and every state written while it is
  pending (a fallback `record` included) keeps it.
- **A slot unit sets nothing that gives it its own `/run` or removes part
  of it** (`PrivateTmp=`, `ProtectSystem=`, `TemporaryFileSystem=`, … make a
  mount namespace of its own; `RuntimeDirectory=` deletes its directory as
  the unit stops). Why: both slots lock through the run directory ("Locks
  across processes"). `TestSlotUnitsShareTheRunDirectory`.
- **Nothing but `units apply` signals a slot**, and only to drain once the
  new slot is up. Why: a drain lets go of the active lock, and a slot that
  drains with no standby beside it leaves the queue to wait for a start.
- **A slot process catches `SIGUSR2` before it says anything**: the agent
  and proxy call `handover.DrainRequested` before `NotifyReady` and any
  `NotifyStatus`, and `tellToDrain` signals only a unit that runs and says
  `standby`, `active` or `draining`. Why: a signal that reaches one before
  its handler is dropped (Go's runtime ignores `SIGUSR2` until
  `signal.Notify`; it does not end the process), so the unit would count
  as told and never drain.
  Systemd keeps a stopped unit's last status, so the status alone is not
  proof: check it is running too.

## Locks across processes

- **A sandbox's power lock, boot mark and proxy-record lock are the lock
  tree's files** (`lockPower`, `beginBoot`, `lockProxyRecord`), never this
  process's memory alone. Why: any
  process of the pool that powers a sandbox must see an operation or a boot
  another has in flight, or both act on the sandbox at once.
- **A lock is asked about without taking it** (`handover.Held`,
  `F_OFD_GETLK`). Why: a probe that took the lock for an instant had two
  probes, or a probe and a boot's mark, see each other as held, on
  `SandboxBooting`'s request path among others.
- **A lock or mark that cannot be read is held, never free**
  (`bootMarked`, `tryLockPower`): `SandboxBooting` reads it as booting,
  `awaitBoot` and a try-lock fail with it. Why: read as free, this process
  would act on a sandbox another process of the pool is booting or powering.
  The cost: while a sandbox's mark stays unreadable, requests to it fail at
  once even while it is up, and a pause is refused.
- **Every process of a pool that locks runs in the mount namespace that
  holds `layout.PoolLocks`** (the run directory). A process that ran in
  another (a unit with `PrivateTmp=` or a `/run` of its own, a container of
  its own) would hold locks nobody else sees.
- **A per-plan wait must outlive neither its waiters nor the pool agent**
  (`snapshot-waits/<key>`). A create's ceiling counts from the first build's
  start of the episode (the first wait until one has started), kept on disk, so a
  restart or a build asked for again does not start it over; an entry nobody
  has asked about for `snapshotWaitStale` is over, and its file is reaped. Otherwise a box can wait
  forever, or a deleted waiter leaves a stale start that sends the next
  own-restricted box of the plan straight to provisioning in place, under the
  egress level it was to be spared.
- **A wait decision comes before anything is staged, and only where a root is
  made from the snapshot.** An own-restricted create answers
  `SnapshotPendingError` before it writes records, publishes phases or stages
  the sandbox (`awaitRestrictedSnapshot`), so a retried create has no side
  effects; and not for a machine kept as it is (an unarchive), which would
  never be rebuilt. The bundle record (`assetcache.WriteRecord`) and the
  archive marker are writes too: every start reads its pins from the record, so
  a waiting create that moved it places the new bundles on the old root. Work
  beside the create (the handler's source pulls, `WithSourcePull`) starts only
  once the create is accepted, after its early wait question. A new write at the top of `CreateSandbox` goes after the wait decision
  or is undone by it.
- Derive what a box's runtime document takes from the proxy's policy (a raw
  SSH key's routes on its passthrough hosts, say) inside `decideRuntimeConfig`,
  which every status poll reruns through `ConvergeRuntimeConfig`, so a changed
  egress or secret policy is a new revision the next poll delivers. Never
  compute it only in a one-off delivery: a policy update doesn't redeliver the
  document itself, and the box keeps acting on the old policy (#2158).

- **A deadline shared by a loop over sorted sandboxes rotates where it
  starts.** The resource report's model usage reads share one deadline
  (`attachModelUsage`), and each tick starts after the read the last one
  stopped on (`usageAfter`). Why: the sandbox IDs come sorted, and a loop that
  starts from the first every tick leaves the same tail unread for as long as
  the reads before it spend the time; "the next tick retries" only holds when
  the next tick reaches them.

## A snapshot build's exec is held to the console's rules

The build exec's pump (`server/snapshot_builds.go`) ends every command's
session it started with an `Exit` frame that says how (a refusal before it
starts is an `Error` frame): the command's code, or `failed` with why, an
output error or the build ending included, as `server/REVIEW.md` asks of the
pool console. A terminal's frames are the helper's, and its rules are below. A run in the box marks the build opened before the command
starts, under the lock the build's end takes (`SnapshotBuildExec`), and a
build's key is checked as a plan's, by logs and exec alike, before anything
is looked up by it or made a path. Why:
a session that ends silently reads to the admin as the shell exiting, and an
exec that marks the build after it starts can race the commit, which would
hand every box of the plan whatever was typed (ADR 26-11-23-004 §5).

A build's terminal is the box's agent run as the console helper, and its
exec follows `server/REVIEW.md`'s console rules: the caller is read apart
from writes to the process (its input queued, bounded, never dropped), the
route writes no frame of its own once the helper has written anything, and
the helper's stderr is bounded and shown as one first line in an Error frame
the CLI escapes, since the box that wrote it is not trusted. Why: a stalled
write must not hide the caller leaving from a root shell, and a frame of the
route's own would land inside the helper's.
- A limit on what a sandbox reaches covers every way out of the pool, not the
  proxy alone: `buildkitd`, its build steps, the agent's Git fetches, and any
  new process of the pool that dials what a sandbox or a person named
  (`destfence`). Why: the public-address rule first shipped to review bound
  only the proxy, so a Dockerfile or a source URL reached the server's network.
- A change to the shape of a source cache key is checked against everything
  that parses one, not only what builds it (`sourcecache.SharedKey`). Why: a
  creator's own cache key was read as a remote URL and its pulls failed.
- The `destfence` table blocks link-local and cloud metadata addresses on
  every pool that can load it. Check that this block comes before any address
  the operator allows. Check that only the pool's name servers on port 53 come
  before the block. A pool that is not held to public addresses keeps running
  with a warning when it cannot load the table or match the builder's cgroup.
  Do not treat such a pool as protected. Why: the proxy blocks these addresses
  on every pool, and its allow list cannot lift the block (#2573). A build
  step or a source URL is as hostile as a sandbox's request. Google Cloud's
  name server is at the metadata address, so without the port 53 exception,
  Git and the image builder could not resolve names.
- Match the image builder's own downloads by the builder's cgroup, not by the
  `buildkit0` bridge. `buildkitd` itself fetches a build's `ADD` URLs and
  remote build contexts from the pool's network namespace. A rule that
  matches only the bridge misses those downloads. When the table cannot match
  the cgroup (cgroup v1), `destfence` fails on a pool held to public
  addresses and logs a warning on any other pool. Why: review of #2573 found
  that an `ADD` of the metadata URL would put the pool's instance-role
  credentials into an image the sandbox pulls back.
- The `destfence` table, which holds the builder and Git fetches, exempts no
  forwarder for being configured: a proxy they send through is refused unless
  the operator allows its address. The pool proxy's exemption for its own
  upstream hop is not such a rule (`proxy/REVIEW.md`). Why: an upstream
  exempted automatically let a build step, and then `buildkitd`, ask it for any
  private address.

## Request parameters

- **Never key a map by parameter values to parse them.** Two parameters with
  one value become one entry, and the other is silently dropped, as `afterId`
  was when `id` equalled it. Range over pairs.
