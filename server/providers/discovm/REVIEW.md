# disco-vm Provider Types Review Notes

- Nothing is placed on a remote driver's pool machine — the agent, the
  bootstrap, the provisioning key — that was not created on the networks
  `poolNetworks` makes it on, and not stripped: on a driver fenced on
  networks, the pool's own network, off the account's default one (ADR
  26-10-23-551 §4); on one fenced at its provider's edge, no network at all
  (ADR 26-11-16-619 §1). A machine is adopted by its name in the provider's
  scope alone, and machines an older provider made (named otherwise, or on
  another network) are never adopted. Why: an unfenced boxd machine is
  reachable, exec and copy included, by the org's other machines; at an edge
  what keeps them out is the edge's credential, not a network.
- A key's secret is never in the pool's record, its `HostCredential`, a log
  or an error: the record keeps its ID, name, scope, expiry, and for the
  provider's own key a fingerprint. Why: the pool's row is read back by the
  API and the server's logs leave the host.
- The provider's own key is never placed on a pool's machine (ADR
  26-11-11-080 §9): in-machine, or an issued key, or a sentinel its proxy
  swaps, or the pool is blocked.
  An issue that fails is retried, never answered with a wider key. A
  renewal never revokes the key it replaces. Why: a transient error must not
  hand a pool a wider key that nothing expires (551 §4), and a revoked key
  fails the calls already in flight on it.
- Nothing decides how a pool authenticates from `Capabilities.InMachine` or
  `.Keys` on a driver with an in-machine setting before its `Check` has passed
  (`poolKeys.checked`), and nothing that creates, moves or removes a pool's
  machine skips `poolKeys.settle`. A record says how its machine is set up from
  the moment the machine exists, and keeps it while the pool exists: a path
  that clears the record keeps `Way`, also when the server removed the machine
  itself. Why: the sandboxes' machines outlive the pool's machine. An unchecked
  boxd driver answers as a member key, which would move an org pool to
  in-machine auth, and an org key cannot see a member pool's private machines,
  which would then read as gone while they run and hold sandbox credentials
  (ADR 26-12-23-322).
- A pass that removes the pool's machine to make it again asks
  `poolKeys.checked` first, whatever `settle` would answer from the record.
  Why: the record an older server left can name in-machine auth for an org
  pool, and the removal keeps that `Way`, which blocks the pool for good.
- A sentinel is answered for (`poolKeys.resolve`) only against the record's
  sentinel, compared in constant time, and only for a host the driver's
  declaration names; what is answered is the key as the driver would send it
  in the sentinel's place (`inPlaceOf`), never the bare key at a place that
  rewrites it. Why: the proxy substitutes the sentinel's text alone, so a key
  typed without the driver's prefix would otherwise reach the service
  malformed, and any other host is one the key was never meant for.
- A lost record takes the sentinel the machine's key file already holds
  (`heldSentinel`) before placing a new one, and only one this server
  placed: named `proxyagent.EngineSentinelKeyName` and of `newSentinel`'s exact shape. Any
  other key there is replaced. Why: the running agent registered the one it
  read with its proxy, so placing another under it fails its calls; but a
  real key taken as a sentinel would stay on the disk, be written to the
  proxy's policy file and audit, and be swapped for — what the sentinel
  exists to prevent.
- What a pool's machine was placed with that the provider's configuration
  decides (the bootstrap, the policy) is recorded and compared on every
  reconcile, as its bundles are, so a moved configuration is placed again in
  a running machine, and the agent and proxy, which read it once at start,
  are handed over to new ones by the box's units after the apply
  (`poolunits`, which `ProvisionBox` runs): `apply` alone moves only what
  moved bundles move. Why: only a pool that never registered is repaired, so a
  registered pool given a wrong `controlPlaneUrl` would otherwise stay
  offline for good.
- A remote engine's `Unknown` state is not a network fault until the error of
  the call that failed says so. Map only an unreachable service
  (`unreachable`) to `ErrPoolNotReachable`; a missing, expired, refused or too
  narrow credential is an error the pool shows. A remote driver on a
  transport `unreachable` does not read (it knows a connection that did not
  answer, not every network error: a certificate refused or a name not found
  is the pool's; gRPC; and disco-vm's `machine.ErrUnavailable` for an HTTP
  API's 502, 503 and 504) is
  added to the reading `unreachable` calls, `sandboxruntime.DriverUnanswered`,
  in the same change that links the driver (`pool-agent/REVIEW.md`).
  Why: the reconciler
  waits on `ErrPoolNotReachable` forever, so a server started without its key
  would leave every pool waiting with the cause hidden.
- `checkDriver` takes the marker for a service that does not answer: a
  pool's create (and its machine-limit check) passes `ErrPoolNotReachable`,
  `Runtime.Check` passes `ErrProviderNotReachable`. Why: a provider check has
  no pool, and `ErrPoolNotReachable`'s text names a pool agent that does not
  exist (#1287); the pool reconciler waits only on `ErrPoolNotReachable`.
- Read a driver's service answering "not now" through a disco-vm sentinel
  (`machine.ErrUnavailable`), never through its error text or a type of the
  driver's own; a driver that has none gets one in disco-vm first. Why:
  archil's status is in a type disco-vm does not export, and a match on its
  text would stop matching, unseen, when disco-vm rewords it.
- Every call that asks a remote driver's service about the pool's machine or
  its keys — `engine.Get`, `Guest`, `URL`, `Create`, `Bases`, a key's issue,
  list or revoke, and any new one — wraps its error with `notReachable`, not
  only the call the last incident hit. Why: one left plain fails a running
  pool's reconcile on a moment's network fault, which repairs a pool with
  sandboxes and ends a create waiting for its agent (#454: the lookup was
  left plain after `state` and `URL` were mapped). Never `Start` or `Stop`:
  their errors carry the boot's or shutdown's own deadline, which
  `unreachable` reads as a fault, so a guest that never boots would be
  waited on forever. Nor an exec or file placement in the guest: its error
  is the guest's. A create asked to start (`CreateOptions.Start`) boots the
  machine too, so the error of one its deadline ended is a start's and stays
  unmapped (`poolMachine.create`); only a service that fails before then is
  waited on. Why: the pool machine's create took on its boot (#1818), and
  mapping it whole would make, wait on and remove a machine that never
  boots at every pass.
- The provider's `base` is disco-vm's (`machine.Config.Base`), passed to the
  driver as it is, never resolved, listed or matched here: what it names is
  the driver's to say. Do not grow per-driver handling of it in this package:
  the one default discobox fills in (`DefaultOCIBase`) is keyed on the format
  disco-vm declares (`Definition.Base.Format`), never a driver's name.
  Why: a lookup of the driver's bases here was a second owner of what disco-vm
  owns, and went when disco-vm stopped listing bases (disco-vm ADR
  26-11-03-606). Its description says it is trusted with the pool: a base a
  name can be repointed under boots whatever it is repointed to, with the
  pool's keys in it, so an operator names one only their account controls.
- `DESIGN.md` states an archil provider's default base in more than one
  place (the pool machine's base, and the archil guest's systemd). Change
  every one together, and grep for them on a rebase. Why: #1530 and #1516
  each wrote the default from their own side of the merge, and the rebase
  left one bullet saying Archil's image stands while another said
  `DefaultOCIBase` replaced it.
- When the disco-vm pin moves, compare each linked driver's definition
  (`machine.DefinitionOf`: fields, secrets and their sends, base, `Sizes`)
  with the old pin's, and say in the change what a provider now offers and runs
  with. Why: a provider's catalog, validation and secret are the driver's,
  so a field the new pin adds is offered with no change here, and one it
  marks `Privileged` fails `TestPrivilegedFieldsAreTheCheckedEndpoints` until
  it is checked (ADR 26-11-11-080 §3).
- When the disco-vm pin moves, compare what each linked driver's `Check`
  refused at the old pin and accepts at the new one. An account that newly
  passes must be able to carry a pool, or `checkDriver` must refuse it. Why:
  the move to ecc9d48 made boxd's `Check` accept an org key before a pool
  could run on one. Without a refusal, discobox would have made a pool machine
  that could not fence a box, and given a pool whose provider's key was
  changed to an org key a second machine.
- When the disco-vm pin moves, also compare what a driver's `Start` waits
  for. Since be1c6f74 boxd's returns once boxd says the machine runs, and
  since b940c6d6 archil's once systemd is launched, neither once systemd has
  settled, so the guest commands that follow it here (key
  placement, `guest.Info`, the fence, `provision apply`) may run mid-boot;
  they must not assume a settled system, and a pin that waits for less
  again is checked on a live pool of that driver, whose fresh machine and out-of-band
  stop converge on the first pass (boxd: done for #1238; archil: done for
  #1819). The pool agent's side
  is in `pool-agent/REVIEW.md`. Why: the fake driver boots instantly, so CI
  cannot show it.
- When the disco-vm pin moves, diff `archilSystemdService`, `archilEnter`
  and `archilHalt` in `archil_systemd_test.go` against `systemdScript`,
  `enterScript` and `haltScript` in disco-vm's `pkg/machine/archil/systemd.go` at the new pin,
  and the fake init and client against its `container_test.go`, and carry
  any change over. Why: disco-vm exports none of them, so the test runs
  copies; it is gated on Docker, and its copies would keep passing after
  the driver's lines moved.
- When the disco-vm pin moves, check which `machine.Driver` call each
  `engine` method makes. `poolTestDriver` fakes the driver's service
  failing by queueing errors on the calls that reach it (`serviceErrs`:
  `State` and `Attach`), so a wrapper that misses the call the engine now
  makes shifts every queue by one. Why: at vm 4035d8f `Engine.State` moved
  from `Attach` to the new `Driver.State`, and two tests failed until
  `State` was wrapped too.
- When the disco-vm pin moves, check how each linked driver's
  `machine.Process.Wait` reports a process `Close` killed: as a stream error,
  or as an exit code with no error (the guest agent's -1 for a process a
  signal ended, which races the stream's close since b564aa3). `guestProcess`
  reads both as the kill's ending; a driver that reports it another way, or
  a non-negative code for it, reaches the console as the command's own exit.
  Why: the pin's move to b564aa3 (aa79e6508) made the guest agent's `Close`
  wait for the kill's answer, ahead of the exit frame, and the check this note
  replaced (what `Close`'s error means) did not catch it, so the console
  reported -1 for an interrupted command (#2533).
- Never report a pool console command as ended (128+n) on the strength of a
  kill that failed: report the error. Why: otherwise a root command left
  running on the pool host is reported as stopped.
- Map a disco-vm sentinel in `unreachable` only when a call that goes
  through `notReachable` can return it. `machine.ErrUnreachable` is a guest
  operation's, which `engine.Start` retries itself and this package keeps
  out of the mapping (above). Why: a branch no caller reaches reads as
  handling a case it does not.
- A linked driver has no `Retired` field with a `ReplacedBy`. disco-vm
  decodes one into its `ReplacedBy`, and the catalog lists it nowhere, so the providers service's
  per-key checks of a `Privileged` or `Immutable` field never see a write of
  the old name: `grpcAddr` retired onto `addr` would send the sealed key to
  any host, with no key demanded and pools standing. Why: the checks compare
  catalog keys, not the configuration disco-vm makes of them;
  `TestPrivilegedFieldsAreTheCheckedEndpoints` fails on one until they do.
  A `Retired` field with none (archil's `dataDisk`) is dropped with a
  warning, decoded into nothing, so it reaches no check and does nothing.
- Nothing that carries the driver's configuration carries its secret: the
  bootstrap, the placement fingerprint, a shim's arguments, a log or an
  error. `decode` takes the secret out of `driver` before anything else sees
  it, and it reaches disco-vm only as `machine.Config.Keys`. Why: disco-vm
  refuses a configuration that names its secret, and everything that carries
  the configuration is read by more than the server (ADR 26-11-11-080 §2).
- The server reads no driver's environment variable but in the vm upgrade's
  migration (`store.MigrateVMProviders`), and every engine connection goes
  through the provider's checked dialer (`EndpointPolicy.Dial`). Do not give
  a driver a config from the environment, nor a nil `Dial`. Why: a project
  member writes the provider, and the server's network is not theirs (ADR
  26-11-11-080 §§2–3).
- Without a proxy the checked dial connects to the address it resolved and
  checked, never the name again. Through the server's proxy it sends the
  name and leaves resolving to the proxy: what an operator's proxy reaches
  is its policy, not the server's (owner, #1006). Why: resolving here and
  connecting by IP through a proxy breaks a TLS-intercepting or
  hostname-only proxy, and a name dialed straight but resolved twice could
  rebind inward between the check and the dial.
- A driver's in-machine auth is read from disco-vm's declaration
  (`machine.Definition.InMachine`: its field and its endpoints), never from
  a field's name, here or in the pool agent. Why: a field's name is no
  promise across drivers, and the declaration is the contract disco-vm keeps
  (vm#140); a new driver that declares it is picked up with no change here.
- A credential a running pool agent reads (its provisioning key file) is
  taken off its machine, and revoked, only after the placement whose agent
  no longer needs it has applied (`poolKeys.retire` after `ProvisionBox`).
  Why: the agent rereads the file on every call, and a placement that fails
  on a running pool keeps the old agent, which would then authenticate
  nowhere while the pool reads as converged.
- An adopted pool machine is not a created one, though `converge` calls both
  `made`: only a machine this pass created from the base, or started, may
  report a box start (`sandbox.AgentStartBox`). Any other machine reports an
  in-place start (`sandbox.AgentStartInPlace`) before the apply, and so does
  one it booted unless `replacesAgent` says nothing will restart (a repair
  with nothing moved). Decide that from what is known before the apply
  (bundles and placement fingerprint against the record), never "any machine
  not created". Why: an adopted running machine, or one recorded
  unprovisioned, may run an older agent, and a box start counts that agent's
  heartbeats as the new one's; and a repair's in-place start would replace
  its box start with no first report to follow, holding the pool a heartbeat
  after the settle (ADR 26-11-15-294 §1, 26-11-15-602 §1).
- Every pool host's `removePoolHost` empties the pool's own disco-vm scope
  (`machinePool`), not only the host: `poolMachine` does (`emptyPoolScope`),
  and `hostAgent`, which removes only its directory while its served engine
  is not staged (#64), must when it is, through whatever engine the server
  then opens on that scope. Why: the pool agent makes its snapshots and its
  sandboxes' machines there, the server's engine sees only the provider's
  scope, and once the pool's host is gone nothing else removes them (#1208).
- A provider call added to `converge` runs once a minute for every pool,
  not only on a change: the pool reconciler's scan marks every pool dirty
  each `ScanInterval`. Bound one that costs the provider anything (an
  interval kept in the pool's record, as the machine limit's `Check` is) and
  give it its own timeout. Why: the machine limit's `Check` was first added
  on the premise that passes run only on intent and drift, which would have
  been several boxd API calls per pool per minute, and a home endpoint that
  hung would have stalled every pool's pass.
- On a driver whose URLs answer only a credential (`URLCapabilities.Credential`,
  archil), `Engine.URL` is not a lookup: each call mints a port token the
  driver neither keeps nor revokes until it expires. Read a pool machine's
  URLs through `serviceEndpoints`, which holds each until half its
  credential's life, and mint the sandboxes' credential only when its record
  is due (`ensureSandboxEdge`). A bare `Engine.URL` in `converge`, `placement`
  or a lease is a finding. Why: `placement` first called it twice a pass,
  minting two live 24-hour tokens a minute per pool and throwing both away.
- An address of the pool's agent not had from the driver's own lookup (the
  record's `IngressURL`) is dialed only on a path whose TLS pins the pool's
  enrolled key: the control-plane channel's lease (`acquireChannelClient`),
  and only once the lookup failed for a reason other than the machine being
  gone. A lease of the agent's API at it, or an unauthenticated answer
  (`PoolAgentHeader`, `/metadata`) taken as proof the address is the pool's,
  is a finding; so is a credential, or a URL on a driver whose URLs answer
  only one, written to the record, or any scope but the channel's on the
  token the channel's upgrade carries, which whatever answers there sees
  before the pinned TLS. Why: every channel redial looked the
  machine up through boxd's API, so a server restart during its outage took
  every boxd pool offline though its machine and agent ran on (#2346); and the
  first fix sent every agent call to the recorded address on a marked answer,
  which whoever made a machine under the pool machine's name once it was gone
  could give, and receive the project's source, execs and keystrokes.
- Bound renewals triggered only by the agent's refusal report using the
  pool's record and `refusalRenewAfter`. Half-life, fresh server mints, and
  repairs are independent triggers and reset the refusal count. Why:
  a renewal on the agent's reported refusal (ADR 26-12-01-339) first came
  due every minute for as long as the report stood. An edge that refused
  every new token, or a probe that misread its edge, would have minted about
  1440 live 24-hour tokens per pool a day.
- Check a claim about what a recreate or upgrade keeps of the pool's
  machine against what `create` asks of it, not against what the driver can
  do. The pool's machine is made with no data volume, and its agent keeps
  its state on the root. Why: the first draft of the recreate (ADR
  26-12-01-848) gave it a fresh root through `engine.Upgrade` "to keep its
  data volume". That path refused on every driver, and would have kept
  nothing of the pool's anyway. disco-vm has since removed `Upgrade`
  (disco-vm ADR 26-12-17-654).
- Count a repair only once it is sure to act (after `state` and `begin`),
  never before. Why: a repair counted before its driver's service answered
  made the next one, on the very next pass, recreate a machine that was
  never restarted (ADR 26-12-01-848 §1).
