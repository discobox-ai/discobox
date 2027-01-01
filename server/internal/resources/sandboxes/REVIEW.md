# Sandboxes Review Notes

## What a created discobox inherits

- **What a child inherits from its harness config is part of what its creator
  gives it.** A discobox with `DiscoboxAPI` may create one on any harness config
  in the project, and the child runs with that config's credentials (ADR
  26-10-27-880 §9). A change that lets a create pick up more from a harness
  config widens what every `DiscoboxAPI` discobox may hand on; weigh it as such.

## A box's size

- **Never copy a pool VM's size to a box.** Where a provider sizes one VM per
  pool from the pool's `cpuVcpus`/`memoryBytes` (`BoxesInPoolVM`), the driver
  may clamp the VM below them (vz caps it at the host's cores), and a pool may
  shrink. A box given that size as its own is then refused by Docker, which
  will not limit a container past the CPUs its daemon has, through no ask of
  the box's (ADR 26-11-23-445 §3). A size checked against the pool's asked
  size is not checked against the VM.
- **An import asks for no size.** An archive's size was resolved against the
  pool it left, most often as that pool's default; treated as the box's ask,
  it refuses moves that worked before and pins the old pool's default.
- **An import's warnings carry the archive's words; check them before they
  become a command.** An archive is anyone's: a field it holds is named in a
  warning only once it is validated as what it claims to be (a raw delivery
  by `sandboxconfig.ValidRawDelivery`), and the CLI prints every warning
  through `terminalSafe`. A command the warning offers to paste once carried
  the archive's `raw` text verbatim (#2158).

## Values the client hands to host tools

- **A stored path the client hands to a host tool is checked where it is
  stored and where it is used.** A source's paths become the folder an
  editor's `ssh-remote+<host><folder>` URL opens and `{workdir}` in a host
  tool's command, where anything not absolute can name a host instead. The
  client refuses such a folder for every source and record
  (`sandboxSSHFolder`); the server refuses a working directory outside the
  source's directory on create and import (`validateSourceWorkingDirectory`,
  ADR 26-10-15-417). A box can create boxes and an archive is anyone's, so no
  request is trusted to be the client's own.
- **A consumer's check is not the field's validation.** The working directory
  was only ever refused by the pool, because Docker refused it as a
  `WorkingDir`. Removing the consumer removed the check and left a stored value
  unchecked (#234). Before deleting what reads a stored value, find what else
  the deletion stops refusing.
- **Check source and home placement with `Rooted`.** Create rejects a source
  directory, reference key or home that the pool's placement rules refuse
  (#1667). The pool would otherwise use a fallback target for the source or
  omit the supplied home and let the sandbox resolve it. Check other client-produced paths, such as working
  directories, with `Clean` to validate the value the client sent.
- **Preserve valid host paths when changing `Rooted`.** The CLI mirrors host
  source and home paths, which can contain spaces. Tightening the placement
  rules can make create reject paths the client already sends.

## Power on a sandbox's own request

- **What a status asks for is marked as drift (`MarkDirtyDrift`), never with
  intent.** Status arrives every poll; an intent mark from it would cancel the
  backoff of a power-down that keeps failing and retry it every 15 seconds
  for every idle sandbox on the pool (ADR 26-10-16-337 §5).
- **The stored runtime state lags an instruction this same reconcile just
  sent.** A power-down returns before the pool reports `stopped`, so a
  decision made on `RuntimeState` right after one reads the sandbox as still
  running. The wake is spent on a start whatever the row says, because a start
  on a running sandbox is a no-op and one skipped on a stopping sandbox loses
  the wake (ADR 26-10-16-337 §6).
- **A wake is spent only after its pool answered the start, never before the
  send.** Clear `WakeAt` with `SpendSandboxWake` once the pool accepted or
  refused the start; `ErrPoolNotReachable`, a canceled context, every
  failure before the send (`errInstructionNotSent`) and a fence refusal
  (`ErrStartNotAuthorized`) keep it (`startNotTaken`), and so does
  `ErrPoolOperationRunning`, the pool going on with the start it accepted: the
  next attempt carries the same epoch and wake time and joins it or reads its
  outcome (ADR 26-12-12-825 §3). A fence refusal looks
  like the pool's answer, but the pool agent folds a failed authorization
  callback into it, and a wake really superseded was cleared when its epoch
  moved. A claim before the send loses the wake to
  any failure between the two, a crash included, and a pool is unreachable for
  a while after every server restart, which is when wakes that fell due while
  the server was down are sent (#1192, ADR 26-11-15-829 §1).
- **A confirmed power-down writes `WakeAt` whatever it carried, none
  included.** The confirmation reads the sandbox's wake files at that moment;
  a row kept from before it can name a wake a boot already handed over, and
  would start the sandbox again for it (ADR 26-10-16-337 §§5, 7).
- **A power-down's `ErrNotFound` ends it, as a refusal does; nothing else
  that fails does.** It says nothing is held by the sandbox's id to power
  down: the pool answered 404, or the row is bound to no pool yet
  (`poolIDFromRuntimeState`). Returned, it kept a box its pool no longer held
  failing on the full backoff for a day while its stored status still read
  idle (#2086). Settle on it without writing a wake or a power-down, and keep
  every other failure returned: a pool not reachable is not an answer.
- **The wake's start is always fenced** (`ref.StartEpoch` set to the
  `WakeEpoch` read with the wake). It is sent again until the pool takes it,
  and only the fence stops a lost attempt from running after a person's stop
  (ADR 26-11-15-829 §3).
- **A wake is written and spent only on the `WakeEpoch` the reconcile read**,
  and every outside power instruction moves it, wake or no wake. A write that
  skips the guard lets a person's stop be undone by the wake it raced. Suspend
  is the one instruction that moves it after it is sent, and only when the
  pool accepted it: a refused suspend changes nothing (ADR 26-10-16-420 §3),
  and the order is still safe because a reconcile that reads the epoch once
  the sandbox is frozen finds it not running and is refused. Do not move it
  back before the send.

- **Never record a power instruction on the pool to decide a later create.** A
  flag on the pool cannot tell a create sent before a stop from one sent after
  a newer start, because a start the server admitted may never have reached
  the pool. Send the `WakeEpoch` the decision was made on, and let the pool ask
  whether it is still current. Why: the first version of the fix for #2734 kept
  such a flag, and it would have held a box down after a `restart` the pool
  never heard. The pool's `rebuild-running` file is not such a flag. It records
  what a container was doing when the pool itself removed it, and a stop or an
  archive deletes it.
- **`Start` on a create starts only a runtime that has never run.** Clearing
  `StoppedBeforeRun` does not start a box whose container ran and was stopped,
  which is usual for one stopped while it waited for its source. Send the pool a
  start instruction. A test provider that only records `CreateOptions.Start`
  does not show the difference.

## Settling a failure

- **A teardown settles only on the pool's answer.** Archive and a repair's
  teardown record `failed` and advance `ObservedGeneration` only for
  something the pool said; nothing re-drives a settled failure (ADR 0017
  §§3–4). `ErrPoolNotReachable`, an agent older than the server
  (`ErrPoolAgentUnsupported`) or an ended context is no answer: return the
  error unsettled so the engine retries (`teardownNotAnswered`). A pool is
  unreachable after every server restart, and an archive settled there stayed
  `error` for good (#1043). Create is not a teardown: it waits up to
  `poolAgentWaitCeiling` for its host per attempt
  (`server/providers/DESIGN.md`). A wait that ran out on a pool that has served
  before (`PoolComingBack`) is retried unsettled, with no error recorded, for
  `createPoolWaitCap` (30m) from the generation's first such wait
  (`PoolWaitSince`); only then does it settle with the last attempt's error
  (#2281). That holds when it also wraps `ErrPoolNotReachable`. Every server
  restart closes placement on its pools while their agents are handed over, and
  an in-flight create settled there needed a repair. Otherwise an older agent
  (`ErrPoolAgentUnsupported`), or an unreachable pool that has never registered
  (`ErrPoolNotReachable`), is retried with no ceiling (`createNotAnswered`,
  #2298, ADR 26-12-10-666). A pool that never registered is uncapped on
  purpose, so its boxes wait, with the error shown, rather than fail; capping
  it is a decision to take to the owner, not a fix. A change to what a pool
  wait returns must say which of these the sandbox reconciler gives it.
- **A create retry holds a slot each attempt; keep the `sandbox` type
  partitioned by pool.** A create waiting out an away pool holds its reconcile
  slot for up to `poolAgentWaitCeiling` per attempt. Without
  `WithPartitionKey(store.SandboxPoolKey)`, one pool that stays down takes
  every slot, and every other pool's creates, archives and deletes stall behind
  it (#2298).
- **An unsettled create retry re-runs the create's whole pool wait in its
  slot.** A new reason to leave a create unsettled multiplies the slot time
  one create holds; say what it costs against ADR 26-11-24-783's bound, as
  `DESIGN.md` does for `PoolComingBack`.
- **`createPoolWaitCap` does not limit a repair whose teardown the pool does
  not answer.** Until the repair settles, `ensure` runs its teardown again
  before the create on every retry. An unanswered teardown returns before
  `retryPoolComingBack` checks the cap. Do not count on the cap to end that
  wait, which has no limit by decision (#2704). The cap does apply to the
  repair of a sandbox still in `pending` or `awaiting_source`, because `ensure`
  skips its teardown. A sandbox whose first create settled `failed` is not in
  either state, so its repair runs the teardown.
- **A clock kept across retries must be written on every generation the
  retry runs on.** Ensure also runs on an observed generation (a lost
  container rebuilt), so a write guarded on `observed_generation <
  generation` matches no row there, says nothing, and restarts the clock on
  every retry: the cap never came (#2281).
- **Clear a durable clock from the row, not from the reconcile's copy of it.**
  A repair's or harness change's reconcile runs in the request beside the
  engine's, on the same generation, so another run can record a wait after
  this one read the row. A clear guarded on the copy (`if
  sandbox.PoolWaitSince != nil`) skipped it, and the wait outlived the create
  that ended it, capping a later rebuild from a start long past (#2281). Let
  the store's conditional write be the guard. It covers a wait recorded before
  the landing only: one the other run records after it (its create failing
  once this one's landed) stays, which costs a later rebuild one pool wait
  rather than the retry; closing that needs a mark the landing writes.
- **A new unsettled outcome reaches every request that runs a reconcile
  itself.** `RepairSandbox`, a harness change in `UpdateSandbox` and
  `PurgeSandbox` run the sandbox reconcile in the request and read its error.
  An error the reconcile now returns unsettled, where it used to settle and
  return nil, comes back to each of them raw, as a 500. Check each, and answer
  what goes on in the background as a 409 saying so (`waitingOnPool`). #2281
  missed the harness change after fixing repair.
- **A delete never settles, the pool's own refusal included** (ADR 0022 §3).
  It returns every removal failure unsettled and records no failure, so the
  box reads `deleting` while the engine retries; the cause goes to the
  sandbox's `DeleteError` alone (`recordDeleteError`, ADR 26-12-05-146), which
  nothing reads as a failure. Settled, a purge on a pool whose
  host was away kept its data while its 409 promised a retry, and a
  retention's purge has no one to purge again (#928). Do not record the cause
  as `ErrorMessage` on an unsettled teardown either: `DisplayState` reads any
  `ErrorMessage` as `error`, and a `failed` state too, except under an
  unfinished archive or purge with nothing recorded, which it answers
  first. The scan re-drives every row asking for deletion
  (`ListSandboxRefsBeingDeleted`), and `delete` restarts one settled before
  that fix as fresh intent, so it is not stranded.
- **The one delete without a provider's confirmation is a pool whose
  provider type this server cannot build** (`ProviderManager.Buildable`
  false, on a loaded pool and instance; ADR 26-12-03-800 §4). Keep it that
  narrow: never a fallback for a provider that fails to build or to answer,
  which retries like any refusal. It is safe only because every type is
  registered before the reconcile engine runs (`service.New`); a type
  registered later would see its boxes' rows dropped while their data
  stays. It logs a warning, because nothing it ran was removed.

## An action's wait

- **In a pass of `awaitUsable`, a read whose error is dropped, or whose
  missing row feeds the decision, is followed by a check of the caller's
  context before anything is decided on it.** A store read cut short by a
  cancel or a deadline returns no row, and with no row the provider's "not
  yet" is returned as the answer: a client that left was told its sandbox
  does not exist. Guarded after the attempt only, it came back through the
  row's re-read below it, whose error was discarded (#2020). A read whose
  error is returned as it is already carries the context's answer and needs
  no check.

## Marks a pool observation earns

- **A delivery a pool's report earns is marked as drift (`MarkDirtyDriftTx`),
  never intent, in the transaction that records the report.** A state report
  of a sandbox coming up (`cameUp`) re-delivers its proxy record, and it
  arrives at every start: an intent mark from it would cancel the backoff of a
  delivery that keeps failing each time the sandbox starts, and a mark made
  after the commit is lost for good, since the delivery reconcilers have no
  scan to re-find it. This is the second time an observation was marked as
  intent (power-down, above).
- **A capability a pool declares on its reports, which changes what the
  server sends its sandboxes, re-delivers to them when it flips.** Nothing
  else about them changed, so nothing else marks them: an agent upgraded in
  place over running containers is otherwise sent the old shape until some
  unrelated change happens to push. `Pool.SentinelGrants` (ADR 26-11-03-329
  §3) marks every present sandbox's sentinel delivery, as drift, in the
  transaction that records the report (`MarkPoolSentinelsTx`); the next
  field of this kind does the same, by joining
  `store.AgentDeclarations.sentinelShapeChanged`, and its model field's
  comment says so. `SentinelSSH` was nearly missed from that list (#2158).
- **The one intent mark a pool observation earns is its turn to active and
  ready, for its due wakes** (`MarkPoolDueWakesTx`, ADR 26-11-15-829 §2): it
  must cut a failing wake's backoff, which drift cannot. It is safe only
  because it fires on the transition, computed from the pool as its writer
  found it; marked on every ready report it would be the retry at every poll
  the drift rule above exists to prevent. Every write that can complete that
  turn hands it over, the pool reconcile's settle as well as the status
  report: a pool back from `offline` turns `active` in the reconcile, after
  the report, and a check on reports alone never sees it.

## The spec fingerprint

- **Feed the fingerprint only what the sandbox itself pinned, never a shared
  row read at reconcile.** A harness config is every sandbox's on it, and is
  re-seeded whenever its bundle moves: an input read from it changes the
  fingerprint of every sandbox at once, and the pool rebuilds and restarts
  them all with no upgrade recorded, even under a manual upgrade policy (ADR
  0016, 0021 §2). A first cut of the delivered fingerprint hashed the live
  config; it is `SandboxManifest.DeliveredFingerprint` now, over the manifest
  alone.
- **A field added to `SandboxManifest` is judged for `DeliveredFingerprint`
  too.** It leaves out the pins a delivered box applies at its start (image,
  platform) and covers everything else; another such pin belongs in its
  list, and anything a container is built from must not.

## Harness changes

- Clear the previous initial prompt when selecting another harness: retaining
  `SandboxManifest.Prompt` replays it through the revived terminal's boot prompt
  into the new agent. Terminal identity survives; a conversation is not migrated.
- Keep pending target references protected from deletion, and publish an archive
  marker before clearing a pool fence. Either gap can strand an accepted switch
  or let an old runtime start after a failed archive.
- Record nothing but `deleted` over a sandbox whose desired state is
  `deleted`. A purge or a retention expiry that failed is still retrying in
  the background, and any intent recorded over it — an archive, an upgrade's
  or a source push's `present` — cancels the purge. Discoboxes reach those
  routes for the boxes they created (ADR 26-11-03-724), so the delete undone
  can be a person's. `recordSandboxIntent` refuses it (409) reading the row
  under its write, and `DeleteSandbox` takes the refusal as done; a write
  that records intent on its own (`UpdateSandbox`'s harness change, the
  automatic repair) does so only over a row it read as `present`, under that
  read's generation. A check in the caller before either races a purge
  recorded after its read.
- **A reconcile a request also runs inline is tested under the engine too.**
  The request calls `Reconcile` with no in-flight resource, so a mark of the
  sandbox's own resource succeeds there and only the engine refuses it
  (`reconcile.ErrSelfMark`), failing every background retry. A test that calls
  `Reconcile` directly cannot see that: drive the retry through a registered
  `sandboxReconcileJob` and a started engine. The harness change's promotion
  shipped that way, with a 409 promising a retry that never applied (#2349),
  as pools' `Initialize` did before it (#377).
- **The purge's 409 text is matched by `test/ux-smoke`** (`purge_box`), which
  waits for the background purge only on `sandbox purge did not complete; it
  will be retried in the background`. Change it there in the same change, or
  keep that text as the message's start (`purgePending`).
- Read a program's reported status off the stored agent status or
  `agent_facts` only for a running sandbox. A stopped sandbox keeps the last
  report its agent posted, which
  is never rewritten, so a msg or state read from it describes nothing that is
  happening; `activity` is absent when the box is not running, as
  the CLI's `sandboxProgramStatus` drops the whole status.
- A sandbox-role route that reaches a whole update body (the sandbox `PATCH`,
  for passthrough, ADR 26-10-31-819 §5) checks the fields it may set by
  listing them, read off the body's own encoding (`onlyFields`), never by
  refusing the fields known today. Otherwise the next field added to the
  update is writable by every discobox on the boxes it created, and no test
  fails.

## The event stream

- **A stream's tests resume from an ID the stream sent**, never one picked by
  hand. A replay's events are old, so the IDs a client is given can sit below
  the watermark; a test that resumed from the head instead hid that every
  reconnect to a quiet project reset and reprinted every discobox
  (ADR 26-10-29-316 §4). Resume from `Cursor()`, or from the last ID written.
- **`pushSandboxSentinels` sends every field it owns non-nil, even
  empty** (`Sentinels`, `SecretEnv`). A nil field in `UpdateOptions` means
  "leave the pool's copy as it is", so the last sentinel removed, or turned
  raw, stayed in the sandbox; a variable turned raw kept its old sentinel,
  which is the pool's handle for the value and shadowed an `env` delivery of
  it (ADR 26-10-27-840 §3).

## A sandbox owed its delivery

- **Every path that has the pool run a sandbox checks `awaitingSourcePush`
  first, parked included** — a `sandboxStart` or `sandboxRestart`
  instruction, `EnsureRunning`, and a repair's start. A sandbox owed its
  client's delivery has no source in its workspace, so the source must be
  delivered before anything starts it (ADR 26-11-03-618 §2). Don't write that the
  delivery starts the sandbox. It starts only one whose container or machine has
  never run (ADR 26-12-22-301), and not even that one if it was stopped while it
  waited. Twice a path got this wrong: repair re-parked
  such a sandbox and started it anyway (#70), and a start instruction let a
  parked one through on the theory that a wait held it, which only an action
  has.

- Keep access-revocation notifications separate from egress notifications.
  File downloads remain authorized after an egress-only edit, while commands
  and writes must lose authority on a coverage change. A single combined
  version once canceled reads even though the policy explicitly permits them.
- Revalidate deletion as well as API access and parenthood immediately before
  forwarding a sandbox-authenticated lease. A caller may be deleted while a
  waiting acquire is preparing its target; registering only after that deletion
  must not turn the completed revocation into a fresh authorization baseline.

- When first registration ends an initial-bootstrap wait, reset the ordinary
  readiness stall clock once. A silent bounded apply can outlast its old clock
  without changing display telemetry; registration need not report ready yet.

- Every write that answers a request a sandbox made marks that sandbox's
  power reconcile in the answer's own transaction (`MarkRequestAnsweredTx`,
  or `SecretHolders.MarkRequestAnsweredTx` from the secrets service): a
  credential or trust approve or deny, an adoption or API-access decision,
  and any answer path added later. Why: a box idle while waiting on a person
  is powered down `blocked`, and the reconcile that mark runs is the only
  thing that wakes it on the answer (ADR 26-12-02-054 §4). An answer that
  skips the mark leaves the box down with its request answered, and a mark
  made after the commit is lost to a crash between the two.

## A sentinel send's after-check

- **Every field a sentinel send carries is read by `readSentinelSend` and
  compared by `sentinelSend.same`.** A create, a live push and
  `sentinelsStale` all go through that one read. A field added to what
  a create or push sends its pool, but left out of the comparison, is one a
  replacing create can put back to an older value for good. A pool takes a
  push while a create holds the sandbox's power lock, and the create's
  staging then writes its own request over it (ADR 26-12-10-861 §5). Why: the
  check once compared only grants and generations, and a changed secret
  environment or metadata could have been overwritten with nothing marking
  the delivery again (#2330's review).
- **A create's after-check runs when its create fails too.** Keep
  `markSentinelsIfStale` above `ensureSandboxCreated`'s error return. A
  replacing create can stage its older bindings over a push and then fail
  while the old box keeps running. A failed create settles without a retry,
  and the box's state doesn't change, so `cameUp` doesn't fire either. A
  check skipped on the error leaves an unbound credential swapping at the
  proxy (#2330's second review).
- **Code that `SentinelReconciler` runs never calls `markSentinelsIfStale`.**
  The reconciler checks its own push with `sentinelsStale` and returns
  `RequeueAt`. A new caller of `pushSandboxSentinels` outside that reconciler
  must call `markSentinelsIfStale` with the send it returns. Why: the push
  once made the mark itself, the engine refused it under the reconciler
  (`reconcile.ErrSelfMark`), and the changed binding waited out a failure
  backoff (#2797).
- **`sentinelsStale` loads the sandbox itself, and compares its harness
  configs with those on the copy the send was read with.** Why: the harness
  configs decide which bindings apply. A check that reuses the sender's copy
  can't notice a config attached during the send.
  `AssignSandboxHarnessSecrets` once pushed with the copy from before its
  attach. That push left out the new sign-in and sent the box a raw secret the
  sign-in displaces, and the check found nothing wrong (#2799).
- **A push of sentinels and its check both read from the primary
  (`WithPrimaryRead`).** Why: a read replica can lag behind the change the
  check looks for. If only the check reads the primary, a push read from a
  lagging replica is found stale and sent again until the replica catches up
  (#2799's review).
- **Attaching a harness config to a sandbox, or detaching one, marks its
  sentinel delivery in the same transaction.** Why: a push made after the
  commit can fail, and the next call finds nothing changed and doesn't push
  (#2799). A change of the sandbox's own harness config
  (`applyHarnessChange`, `sandboxRepin.apply`) needs no mark: it replaces the
  container, that create carries the new set, and the next start marks the
  delivery (`cameUp`).

## The account a create defaults

- **Whether a create's user names anything is `sandboxuser.Named`'s answer,
  never a check of which fields were sent.** A user of blank strings is sent
  but names nothing, and boot reads it as no user, so the image's own (root
  on the built-in image). A first cut counted the fields set and let
  `{"user":{"name":""}}` past the default account onto root (ADR
  26-11-19-859). Convert with `SandboxUserFields.User` and ask `Named`.

## Raw values in a box

- **A raw value the box should not use must not be sent to it.** The sandbox
  agent writes every raw secret it is sent to `/run/discobox/raw-secrets`,
  where any process of the sandbox user can read it, whatever a process's
  environment says. So a rule that keeps a variable from a box's processes
  (a sign-in's displacement, say) also drops that variable from the send's
  `RawSecrets`. Why: #2408's first fix kept a displaced raw value out of
  every process's environment, and the file still held it.

## Rules about what a box is built on

- **A rule about which pins a box may be built on belongs in `ensure`, not
  in the callers that record intent.** Every build passes through `ensure`,
  whatever recorded it: a start, a repair, an upgrade, a harness change, an
  unarchive, the observation of a lost container, or a stop's reconcile. A
  caller may also check the rule, to tell a person why, but never in place of
  `ensure`. Why: the first version of the rule that a box built before
  save-back was removed is never rebuilt on its older agent (ADR 26-12-18-506
  §6) was five checks in callers. A harness change and an unarchive still
  rebuilt the box on its older agent (#2639's ninth review).
- **When `ensure` writes new intent, it carries over each pending request
  keyed on the generation it replaces, and nothing else.** The requests are
  `RepairGeneration`, `UpgradeGeneration`, and an `AutomaticRepair` that has
  not landed. A new kind of request that names a generation joins them. A
  request moves only while the box has not converged. A request that has
  landed stays where it is. If a landed request moved, its teardown would run
  again on a box that nobody asked to repair. The per-attempt fields
  `PoolWaitGeneration`, `StallGeneration`, and `TeardownErrorGeneration` are
  not carried over, because they describe the attempt that the new
  generation replaces. A pending request that is not carried over loses its
  purpose. An asked repair skips its teardown and adopts the container it was
  asked to replace. An upgrade loses its provenance and its start's wait. An
  automatic repair never lands, so its notice never shows, and a second
  automatic repair is recorded past the limit of one. Why: the first re-pin
  in `ensure` carried no requests, the next carried two, and the next also
  carried requests that had landed (#2639's eleventh to thirteenth reviews).
- **When `ensure` decides not to build a box, it returns before the create.**
  A guard that skips only the re-pin, or only some other step, lets the box
  fall through to `createSandbox` on its old pins. On a Docker pool, that
  create replaces the box's container and restarts it if it was running.
  Check each early case in `ensure` for where it ends up. Why: the guard for a
  converged, live box built before save-back was removed skipped the re-pin
  and fell through to the create. A forced reconcile, or the retry of a build
  refused while the box was stopped, then rebuilt the running box on its
  older agent (#2639's merge review at `077a2c1`).
