# 26-12-07-232 — discobox drives disco-vm through an interface of its own, and sees nothing of how a pool is isolated or authenticated

- **Status**: Proposed (would amend the Proposed
  [26-11-24-077](26-11-24-077-disco-vm-holds-a-pool-discobox-asks-for-its-host-and-members-and-the-driver-fences-them.md):
  §1, members are Linux only; §3, one way to reach a host and no protocol
  picked from the reach; §4, disco-vm's predicate as the check, and no
  `MachineToken`)
- **Would supersede in part** (each has shipped):
  - [26-11-11-963](26-11-11-963-one-vm-provider-type-every-pool-runs-a-linux-pool-agent-in-a-machine-its-driver-makes.md)
    §1's darwin pool platform, §9 (a darwin pool) and §13 (Windows),
    withdrawn, not deferred; and §3's served engine for held drivers alone,
    since disco-vm decides when a host's engine is served (§5).
  - [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
    §1's provider type for every linked driver, since discobox links the
    drivers that carry a pool; and §9, how a pool machine authenticates,
    which becomes disco-vm's.
  - [26-10-23-551](26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md)
    §4's provisioning key placed and renewed by discobox, which becomes
    disco-vm's.
  - [26-11-23-445](26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)
    §6, for disco-vm provider types alone: such a provider always sizes.
- **Date**: 2026-12-07
- **Relates to**: disco-vm ADRs 26-12-07-520 (the core driver interface,
  `machine.Local`, the pool predicate, the host access) and 26-12-01-532
  (a pool's host and members, `Reach`);
  [26-10-23-719](26-10-23-719-a-sandbox-may-reach-its-pool-through-a-websocket-tunnel-with-its-mtls-inside.md)
  (the tunnel);
  [26-10-29-481](26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md)
  (the hop and its mTLS);
  [26-10-30-875](26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md)
  (the pool's channel).

## Context

The owner, 2026-12-07:

- "The disco-vm interface allows more variability than we actually require,
  making it harder to implement drivers. disco-vm only needs to support the
  features needed by discobox."
- "Drop the Windows/macOS support … that work has led the code down the
  wrong path and it's consistently deferred."
- "Discobox just knows about two machine roles: pool machine or sandbox. The
  assumption is that all VMs will be deployed to match the constraints to
  the best of its abilities. I don't see how discobox would do anything
  different, so that is a disco-vm specific requirement."
- How the pool machine authenticates: "that's a disco-vm detail, keep
  discobox out of it."
- "Make an interface in discobox that discobox requires and leave out the
  things we don't need."

At `cbd4dde90`, with disco-vm pinned at `7fddeeda143a`, the Go type checker
lists every disco-vm object that the non-test code of `server` and
`pool-agent` uses. From that:

- **The driver surface is wider than what discobox uses.** discobox
  reaches 17 of `machine.Driver`'s 24 methods, some through the engine and
  some directly:
  - through the engine: `Create`, `Get`, `List`, `State`, `Start`, `Stop`,
    `Pause`, `Remove`, `Guest`, `Commit`, `Upgrade`, `URL`;
  - directly: `Driver.Instance`, `Driver.Listen`, `Driver.Capabilities`.

  It reads 12 of `Capabilities`' 18 fields.
- **discobox branches on capabilities that every linked driver reports the
  same way:**

  | Capability | What the drivers report | discobox's branch |
  | --- | --- | --- |
  | `Definition.Sizes` | `true` on every driver | no size fields, `provider.go:413` |
  | `Commit` | `true` | no snapshots, `machinesnapshot.go` `commits()` |
  | `Pause` | `true` | a sleep that stops, `machinepower.go:109` |
  | `GuestOS` | `[linux]` | the pool's OS, `PoolOSValidator` |
  | `Ports` | `false` | `held()`, `poolruntime.FenceBox` (tests alone) |
- **discobox builds the boundary from capabilities.** `PoolFencing`, the hop's
  two forms (`hopDirect`, `hopEdge`), `poolNetworks`, and the egress, strip
  and network of each sandbox machine. 077 moves those into disco-vm, which
  has built it (disco-vm 532 at its `00cdedc`). 077 §3 still has discobox
  choose a tunnel or a direct hop, and the agent's TLS, from the reach.
- **discobox chooses how the pool's engine authenticates** (080 §9):
  - `poolkey.go` (528 lines) places an issued key or a sentinel, or turns on
    in-machine auth;
  - the pool proxy swaps the sentinel (`proxyagent/enginesentinel.go`) under
    a grant built from the driver's `SecretSends`;
  - the server answers `resolve-driver-key`;
  - the pool's row holds `HostCredential`.
- **discobox classifies the drivers' transports**: `unreachable`
  (`poolmachine.go:1012`) reads gRPC codes and `net.Error`.
- **The Windows and macOS work never ran.** The hcs type is registered and
  refuses every pool. `hostAgent` answers "not staged" (#64). The shim
  re-exec (`shim.go`) serves only local drivers, which no pool reaches.
  A darwin pool (963 §9) and Windows (963 §13) are deferred, and so is 077
  §2's vz/hcs row.
- **The cache volume is dead.** The runtime asks for one keyed by the
  machine's own name, which nothing saves (`machine.go:1194`), and no
  linked driver attaches one.
- **`Upgrade` is dead for members.** boxd attaches no data volume and
  refuses it. Under 532, archil lists no volume for a pool with a host. The
  runtime already falls back to placing the machine again on its root.

## Decision

### 1. discobox's interface to disco-vm is its own, in one package

One package, `pool-agent/vmpool` (its name is the implementation's),
declares what discobox needs of disco-vm. The server's `discovm` provider and
the pool agent's machine runtime use it, and nothing else in discobox
imports `pkg/engine` or `pkg/machine` but the provider-type factory (§2).

- **`Host`**, the provider's engine, is how the server makes and keeps a
  pool's host: `Create`, `Get`, `List`, `State`, `Start`, `Stop`, `Remove`,
  `Guest`, `URL` (ingress), and the host access with its teardown (disco-vm
  520 §5).
- **`Members`**, the pool's engine, is how the pool agent makes and keeps
  its sandboxes' machines and snapshot builds: `Create`, `Get`, `List`,
  `State`, `Start`, `Stop`, `Pause`, `Remove`, `Guest`, `Commit`, `URL`
  (the host reaching a member), and `Reach` (a member reaching its host).
- **A guest** is `Exec`, `CopyTo`, `CopyFrom` and `Info`.
- **A create** sets:
  - for a member: `Name`, `From` (a committed snapshot), `CPUs`, `Memory`
    and `Start`;
  - for a host: those (no `From`), and its ingress URL asked on, strictly.

  Nothing else: no `Bare`, `Networks`, `Egress`, pool URL, `Data`, `Cache`
  or `Forwards`.
- **Each interface is a subset of `*engine.Engine`'s methods**, over
  disco-vm's own value types (`Instance`, `Reach`, `CreateOptions`). The
  engine satisfies it with no adapter, which a compile-time assertion
  holds. A test fake implements a dozen methods, not the driver's 24.
- **It is also the served allow-list.** When disco-vm serves the pool's
  driver to its host (§5), `served.Options.Allow` and `Fields` are written
  from `Members`, so what the host may ask is what discobox needs.

Out of discobox: `Upgrade`, `Boot`, `Install`, the windows, `Dial`, the
cache methods and volumes, the key methods, forwards, and every
`Capabilities` field but `MaxMachines`.

### 2. A disco-vm provider type is a driver that carries a pool, and discobox checks it once

- **discobox links boxd and archil**, as `drivers.go` does, and no longer
  links hcs: `drivers_windows.go` goes. A provider type is registered for
  each driver it links.
- **One check, disco-vm's.** At provider create and resolve, the factory
  runs `machine.CarriesPool` (disco-vm 520 §3) and refuses a provider it
  fails, naming what is missing. This replaces `fences`. No pool, agent or
  runtime asks again.
- **No capability branch after that.** Every disco-vm pool is sized (its
  size fields are always offered), commits snapshots, pauses a sleeping or
  suspended box, and runs Linux. Every branch for the opposite goes:
  `commits()`, the no-pause sleep, the no-`Sizes` path, the OS validator's
  choice, `held()`, `poolruntime.FenceBox`, `upgradeMachine` and the
  runtime's volume requests.
- **`MaxMachines` is the one figure discobox reads**, at `Check`, for the
  runtime condition, as today.

### 3. A disco-vm pool is Linux

Its host and its members are Linux. The darwin pool (963 §9) and Windows
(963 §13) are withdrawn, not deferred. A pool's OS on a disco-vm provider is
`linux`, and nothing else is offered. discobox's own `vz`, `libkrun` and
`wslc` provider types are not disco-vm, and are unchanged.

The local-driver path goes with it: `hostAgent`, `isLocal`, `localPool`,
the `__vm-shim` re-exec (`RunShimIfInvoked`, `ShimCommand`), and the state
root under the platform's data directory. A pool's host is always a machine
the provider's driver makes, as 963 §1 already says.

### 4. Isolation is disco-vm's, and discobox reaches every host one way

discobox makes a host or a member (077 §1, as disco-vm 532 builds it) and
knows nothing of how disco-vm holds the boundary between them. That amends
077 §3: discobox chooses no protocol from the reach.

- **A sandbox always reaches its host through the tunnel** (719), with the
  pool's mTLS inside (481 §3). It dials `Reach.URL`, at `Reach.Address`
  when there is one, and carries `Reach.Credential` when there is one,
  asking for a new reach by half its life or when the front refuses it.
  `TLSTerminated` is not read. A reach with no URL is refused when the
  member is made, since giving one is disco-vm's.
- **The server reaches the host the same way**: `URL` (ingress) is a
  `Reach`, and its credential is held and renewed as the members' is
  (`pooledge.go`). Whether there is a credential decides nothing else.
- **What goes:**
  - `PoolFencing`, `Fencing`, `fences`, `poolNetworks`;
  - the network and strip checks on adopting a host;
  - `hopDirect`, `reachedThroughEdge`, `poolHop.fencedBy`;
  - the egress, strip and network in `createOptions`, and the re-read of a
    found machine's fence (`fenced`);
  - the server's minting of the sandboxes' edge token.

  This is 077 §5's list, with the hop's forms added.
- **`MachineToken` and `HostCredential` go.** The pool shows nothing of how
  disco-vm isolates or authenticates it, and disco-vm's driver documents say
  it per driver. This amends 077 §4.

### 5. How the pool's engine authenticates is disco-vm's

discobox carries disco-vm's host access (520 §5) without reading it:

- **It places the files the access names** on the host, as `ProvisionBox`
  places the bootstrap, and places them again when the access changes. The
  access is in the placement's fingerprint, so a change hands over to a new
  agent as a moved bootstrap does.
- **It serves the driver on the pool's channel when the access asks for
  it**: disco-vm's `served.Handler`, over the provider's driver opened in
  the pool's scope, on 875's channel to that host alone, with §1's
  allow-list. That generalizes 963 §3 from held drivers to any driver whose
  access is served (archil).
- **It calls the access's teardown** when the pool is removed, before it
  empties the pool's scope.

What goes:
- `poolkey.go`'s three ways;
- `deliverProviderKey`'s remains, and the key file and `poolKeyRecord`;
- the pool proxy's sentinel swap and its `DriverKeySends` grant;
- the `resolve-driver-key` route;
- `inMachineField` and the bootstrap's `KeySentinel`.

### 6. discobox reads only disco-vm's errors

`unreachable` reads `machine.ErrUnavailable` and `ErrUnreachable` (disco-vm
520 §4) and nothing of gRPC or the network. `REVIEW.md`'s rule that a remote
driver on a new transport is added there goes. `ErrPoolNotReachable`,
`ErrPoolHostUnresponsive` and the repair rules of 26-12-01-798 are
unchanged.

## Alternatives rejected

- **Use disco-vm's interfaces directly, with a review rule naming what
  discobox may use.** Nothing in the build then says what discobox needs, so
  disco-vm cannot tell what it must keep, and a test fake implements every
  method.
- **An adapter with discobox's own types.** That is a second copy of
  `Instance`, `Reach` and the create's options, kept in step by hand
  (`CLAUDE.md`: no adapter layers). A subset interface that the engine
  satisfies directly bounds what discobox needs with one set of types.
- **Pick the hop's form and TLS from the reach** (077 §3). discobox would
  still act per driver, by the reach's fields instead of capabilities, and a
  new kind of reach would change discobox. The cost of one form is that
  boxd's direct path becomes a tunnel: one more framing hop on a path that
  carried mTLS already.
- **Keep showing `MachineToken`** (#1090). It is a fact about how a
  driver's host is isolated, which the owner put outside discobox, and
  discobox does nothing different because of it. disco-vm's boxd document
  states it.
- **Keep the darwin and Windows pools deferred.** They have been deferred in
  963 §§9 and 13 and again in 077 §2. Waiting for them shaped held drivers,
  ports, forwards, the shim and the local path, for pools that never ran.
- **Keep choosing the authentication way from the driver's definition**
  (080 §9). It puts the driver's key format, the hosts it is sent to and its
  in-machine endpoints in discobox. A new driver's way then changes the
  server, the bootstrap and the proxy.

## Consequences

- disco-vm 520 and 532 land first, then the pin bump to them.
- **Removed from `server/providers/discovm`**:
  - `drivers_windows.go`, `hostagent.go`, `shim.go`;
  - most of `poolkey.go`;
  - `fences`, `poolNetworks`, `held`, `isLocal`.

  `poolmachine.go` and `pooledge.go` lose their per-driver branches.
- **Removed from `pool-agent`**:
  - `sandboxruntime/fencing.go`;
  - the hop's direct form;
  - `proxyagent/enginesentinel.go`;
  - the runtime's volume, upgrade and no-commit and no-pause paths;
  - every direct `Driver` call.
- **The server gains** the access placement, the served handler on the
  pool's channel, and the teardown at pool removal.
- **A boxd pool's sandboxes** move from the direct hop to the tunnel when
  their machines are next made. A running one keeps its hop until then.
- **Persisted state**: the `HostCredential` and `poolKeyRecord` columns on a
  pool's row stop being written. A migration drops them once every pool has
  been placed again under the access, and issued keys an older server made
  are revoked by disco-vm's teardown, by name, as today.
- **Docs**, when it is built, describe the interface and the access in
  place of the ways:
  - `server/providers/discovm/DESIGN.md` and `REVIEW.md`;
  - `pool-agent/DESIGN.md` and `REVIEW.md`;
  - `server/providers/DESIGN.md`.

## Open, for implementation

- The package's name, and the names of the access calls (520 §5).
- How a pool reached at `controlPlaneUrl` (no channel, 875) is served on
  archil. It may need the channel whatever `controlPlaneUrl` says.
