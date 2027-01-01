# Sandbox Provider Design

This package contains concrete sandbox provider implementations and factory
registration. It consumes `server/internal/sandbox` for the Go-level provider
interface, provider manager, typed `PoolManager` control-plane surface, and
shared provider types. It also consumes server-owned persistence models and
the pool-agent package for pool host boot metadata. In development alone, the
Docker engine's image sync consumes `server/internal/devbundles`: in
build-mode it builds the bundles on a pool's daemon, which is a runtime
mechanic only it can perform, and hands each saved layout to that set
([Development Image Convergence](#development-image-convergence)). What a save
sets off — seeding the built-in harnesses onto it, resolving the platform
again — is the services', which the set notifies (`OnBuilt`).

Providers own runtime mechanics only; services own persistence, authorization,
orchestration, and API shape. `Provider.PullSource` forwards one immutable
source description and a request-scoped credential through the generated pool
client. The sandbox service records the returned delivery; the provider never
persists the credential (ADR 26-10-23-948).

A pool is its own runtime host (ADR-0006): a VM, a Docker host, or (later) a pod
runs the pool-agent container, and the pool's sandboxes run beside it on the
same Docker daemon — never nested inside it. A pool on a disco-vm driver's
type is the exception: its sandboxes are disco-vm machines (ADR
26-10-09-106), and none of the engine's Docker mechanics apply to it.

`providers.RegisterBuiltInSandboxProviderFactories` registers the portable
providers (`docker`, `libkrun`) everywhere, one
build-tagged platform provider (`vz` on macOS, `wslc` on Windows), and last a
type per linked disco-vm driver, by the driver's name (`boxd`, `archil`, and
`hcs` on Windows; ADR 26-11-11-080 §1), which panics on a taken name.
Where a provider's `Privileged` endpoint fields may point is the operator's
`providerEndpoints` (`sandbox.EndpointPolicy`), checked by the providers
service on a write and by each disco-vm driver's dialer on every connection.

## Runtime References

`SandboxRef` carries `project_id` and `sandbox_id`.

- `project_id` scopes provider placement, shared caches, VM selection, resource
  settings, and cleanup.
- `sandbox_id` identifies the managed runtime resource.

## Provider Layers

`poolruntime.RuntimeProvider` has two implementations. `dockerworker.Engine`
is every Docker backend: each ends with "run the pool-agent container in some
Docker daemon," and they differ only in VM CRUD, how to reach that daemon and
the pool-agent API, where the host's log lives, and what guest image (if any)
they boot. `discovm.Runtime` is the other: pools whose sandboxes are disco-vm
machines, on disco-vm's own drivers — see
[discovm/DESIGN.md](discovm/DESIGN.md).

```mermaid
flowchart TD
    pool["poolruntime.Provider\nimplements sandbox.Provider\nplacement gate · pool-agent API (docker-free)"]
    engine["dockerworker.Engine\nthe Docker poolruntime.RuntimeProvider\npool-agent container, networks, volumes, drift"]
    driver["dockerworker.Driver\nVM lifecycle · Docker and agent leases ·\nhost log · guest build spec"]
    local["docker.LocalDriver\nVM CRUD no-op · host socket ·\npublished loopback agent port"]
    libkrun["libkrun.Driver (Linux)\nre-executed launcher child ·\nregistry-seeded guest · Unix/VSOCK leases"]
    vz["vz.Driver (macOS)\nVirtualization.framework VM ·\nregistry-seeded guest · VSOCK leases"]
    wslc["wslc.Driver (Windows)\nWSL Containers VM ·\nrelay-multiplexed leases"]
    discovm["discovm.Runtime\nembedded disco-vm engine · machines, not the engine's containers"]
    dvdriver["disco-vm driver, one type each (boxd, archil, hcs)\nreached at its URLs: pool machine · held: host pool agent"]

    pool --> engine --> driver
    driver --> local & libkrun & vz & wslc
    pool --> discovm --> dvdriver
```

`server/providers/poolruntime.Provider` is the registered `sandbox.Provider`
for pool-backed provider instances. It owns sandbox placement gating (the
sandbox's pool must have fresh health and be schedulable — there is no candidate search
and no capacity check; sandboxes share their pool's CPU, memory, and storage
with no per-sandbox reservation, docs/adr/0029 §2), capacity waits — except
on a ready pool in service that its agent reports unschedulable with health
conditions that aren't ok (`Pool.HealthConditions`: a nearly full disk, a
host that can't write), where a create fails at once with their messages
(`sandbox.PoolUnschedulable`, ADR 26-11-26-003 §4), since no wait frees a
disk and a host's repair outlasts the wait —
the pool's maker (`PoolMaker`: its bootstrap, what its box is placed with,
its enrollment, and `RecordHost`, which saves the provider's record of the
pool's host on the pool's row mid-pass, for what the host's agent asks for
by it before the pass settles, a machine just made, or a repair's count
that a pass dying part way must not lose), pool runtime convergence
(`sandbox.PoolRuntime`), and user-sandbox operations through the
pool-agent API. Docker never appears at this layer or above: the boundary
contract downward is the `poolruntime.RuntimeProvider` interface, and the
runtime contract for sandboxes is the pool-agent HTTP API reached through
`transport.HTTPClientLease`.

`poolruntime.RuntimeProvider` is the interface `Close`, `Check`,
`EnsurePool`, `RepairPool`, `RemovePool`, `AcquirePoolAgentClient`,
`AcquirePoolAgentChannelClient` (the lease the control-plane channel is dialed
on, which does not wait for the agent to be ready), `OpenConsole`, `OpenLogs`, `BuildGuestImage`, and `ResolveDriverKey` (what a
pool's proxy puts in place of the sentinel its host holds for the
provider's key; every runtime but a disco-vm pool machine's refuses,
[discovm](discovm/DESIGN.md)).
`dockerworker.Engine` implements it for every Docker backend, and
`discovm.Runtime` for disco-vm. The engine owns everything
Docker: launching the pool's container and making it the pool's box (see
[Pool Bundle](#pool-bundle)), its socket bind and host mounts, scoped volumes, the per-pool sandbox proxy network, health waits,
config-revision drift detection, and container replacement during repair. It
hands the pool's size (CPU/memory) to the driver in `VMSpec`, where it sizes
the VM layer (see Local VM Sizing), and sets no CPU or memory limit on the
pool's container. A sandbox container is limited by the pool agent, to the
sandbox's size (see [Box Size](#box-size)). The pool-agent container does not host sandboxes: it gets the
daemon's socket bound in and creates each sandbox container on that daemon, as a
sibling of itself in the daemon's cgroup tree. A limit on the pool-agent
container would therefore bound only the pool's own services — agent, BuildKit,
registry, proxy — and never the sandboxes they serve; it is a remnant of an
abandoned design in which the pool container nested its own Docker like a VM.
The engine obtains Docker access exclusively through the driver.

`dockerworker.Driver` is the backend seam, sized so a backend is added without
reading the engine:

- `Check`: what the first `EnsureVM` needs first (its API's account, the
  Docker daemon it is pointed at, the host's hypervisor), asked without
  making anything; nothing answering wraps `sandbox.ErrProviderNotReachable`
  — see [Provider Check](#provider-check).
- `EnsureVM` / `StopVM` / `DeleteVM` / `InspectVM`: idempotent VM lifecycle
  keyed by pool ID. `StopVM` preserves driver-owned persistent state for
  repair; `DeleteVM` removes it after pool deletion is authorized. The
  `VMInfo` a driver reports says whether the VM is `HostedHere` — run by this
  process and reached without a network — which decides whether repair may
  restart it for a Docker daemon that does not answer. The local
  Docker driver resolves every pool to the host and lifecycle is a no-op.
- `AcquireDockerClient`: a Docker API client lease for the daemon hosting the
  pool's containers. The lease states that daemon's `DaemonLocality`, which the
  driver passes to `NewDockerClientLease` and cannot omit: it is what decides
  whether an image is loaded from this machine's store or pulled by the daemon
  (ADR 0113 §4). `vz`, `libkrun` and `wslc` answer `DaemonOnThisMachine`;
  `docker` answers `DaemonLocalityForHost` of the host it was pointed at, which
  is the socket-transport rule the docker provider applies to bind mounts — the host socket locally,
  VSOCK terminated at a private Unix socket for libkrun, a VSOCK
  connection to the VM for `vz`, or a guest Unix-socket dial over the WSL
  session for `wslc`. Its context bounds the acquiring only; the lease
  outlives it. `NewDockerClientForDialer` adapts any `net.Conn` dialer.
- `AcquirePoolAgentClient`: an HTTP lease reaching the pool-agent API — the
  container's published loopback port locally, VSOCK (via a private Unix socket for libkrun, directly
  for `vz`), or the relay-multiplexed session for `wslc`.
- `AcquirePoolAgentChannelClient`: the lease the control-plane channel is
  dialed on, which must reach an agent that is not ready yet. A driver whose
  agent lease waits for nothing more than a listener hands out the same one;
  the local driver's skips the healthcheck its agent lease waits for
  ([Pool-agent client leases](#pool-agent-client-leases)).
- `PoolLogs`: the backend's own record of the host — see
  [Pool Host Logs](#pool-host-logs).
- `GuestImageBuildSpec`: which Dockerfile builds the guest this driver boots,
  its platform, and where a local build must land; drivers that boot no guest
  return `sandbox.ErrGuestImageBuildUnsupported` — see
  [Guest Image Artifacts](#guest-image-artifacts).

The engine owns Docker readiness waiting after `EnsureVM` (ping with a
deadline), so drivers never implement boot polling. The deadline bounds each
attempt as well as the polling: a wedged guest can accept a connection and
never answer it, and the reconcile context never ends, so an unbounded ping
would hold the pool in `waiting_for_docker` and never reach repair.

## VM Lifetime

Every VM-backed driver — `vz`, `wslc`, `libkrun` — obeys one rule: **the VM dies
with the server, the disks do not.** It is stated here rather than argued by
each driver, because it is one rule with three different reasons for holding.

For `vz` it is a property: a Virtualization.framework VM is an in-process
object. For `wslc` it is the session's. For `libkrun` it is arranged, because
`krun_start_enter` consumes its calling process and the VM therefore lives in a
child: the launcher is spawned with `PR_SET_PDEATHSIG` and a watchdog pipe whose
write end the server holds (ADR 0062 §9).

So nothing is re-adopted across a server restart, and no driver carries a
runtime lock, a recorded process identity, or an adoption protocol. What
survives is `StopVM`'s guarantee — the pool's data and cache disks — which is
sufficient, because the guest keeps all image, container, and volume state on
them. The cost is restart latency, not data.

A server shutdown keeps that guarantee. The `vz` and `libkrun` drivers' `Close`
stops every VM as their `StopVM` does — an orderly poweroff, escalating to a
hard stop only after its bounded wait — never a bare kill, because the guest's
Docker may be writing to its disks at that moment (a first box's pulled layers,
an unpacked bundle), and a dirty unmount there breaks every later box in the
pool. A driver stops its VMs all at once, and `ProviderManager.Shutdown` closes
every provider instance at once, so a slow guest costs the shutdown its own
wait, not one per pool. The death-with-the-server mechanisms are for a server
that crashes or is killed.

`Close` also runs when an instance's row changes and its provider is rebuilt.
The manager closes the previous provider before it publishes the new one, so
the new driver cannot boot a second guest on disks the old one still has
mounted; and a closed driver refuses to start a VM (`ErrPoolNotReachable`, so
the caller retries against the new provider), so a reconcile still holding the
old one cannot either.

`DeleteVM` is the only thing that removes a disk, and it is reserved for an
authorized pool deletion; `StopVM` is what repair uses.

## Reporting What Bringing a Pool Up Is Doing

A sandbox that no pool has taken yet can say only that it is waiting, and on a
cold machine that is the longest part of a create: a VM disk image is fetched
and extracted, a machine boots, Docker comes up inside it, and the pool-agent
image is pulled — none of which the sandbox knows anything about.

So the driver doing the work records it. `sandbox.PoolProgressReporter` is a
nil-safe sink on the engine's config, on the vz and libkrun drivers', and on
disco-vm's pool machine, which reports the same phases where its steps mean
the same ([discovm](discovm/DESIGN.md#what-bringing-it-up-reports)); every
provider builds one from its pool manager (`sandbox.PoolProgressReporterFor`).
Reports land on the pool row's `provisionProgress`, and a client reading a
pending sandbox asks its pool what it is doing instead.

The engine reports the phases every backend shares — starting the VM, waiting
for Docker, preparing the development images, pulling or loading the pool image,
and starting and waiting for the agent — around the
calls that perform them. A driver refines that from inside: `vz` and `libkrun` report
fetching the VM image, which the engine can only see as part of starting a VM.

A phase with a denominator reports it, and a phase without one is held
around the call that does it. A wait no call of the server's spans (a pool
machine's agent coming up with its boot, in discovm) is reported once. A pull
is its own heartbeat — the Docker pulls report as their stream advances, and
the guest image fetch reports on a ticker so a stalled download keeps the phase
fresh rather than aging out mid-fetch — so a pull is never held.

A refinement runs inside a held phase — the guest image fetch inside the
engine's `starting_vm` — so the hold carries it. `Hold` returns a context the
held call runs under, and its heartbeat restates the last report made through
that context for the pool, byte counts and retry included, so the fetch's quiet
stretches (a registry not answering yet, libkrun's unpack between its two
images) stay fresh without blanking it. The driver hands the line back by
reporting the held phase once its fetch is over. The engine runs every held
call under that context.

The guest image fetch also carries the image store's retry: while a layer whose
transfer ended early is fetched again, its pull progress names the layer, the
attempt, and the bytes kept (`retry`), and a retry starting, ending or moving
to another attempt is passed on with the store's first report of it rather than
held for the driver's reporting interval. A registry that sends the layer
whole again takes its bytes back off the count, and the retry is what says why.
`guestimage.Progress.PoolPull` is the one conversion both VM drivers report
through.

Phases exist wherever the wait does, including stretches with no Docker
mechanic behind them: the guest image fetch, which is hundreds of megabytes
before there is a VM at all, and the development image build, which runs on the
pool's own BuildKit after the machine is up and before its agent can be started.

Legacy placement and recovery waits also read this record. Their plain budget
(`poolCapacityWaitTimeout`) renews, up to `poolProvisionStallTimeout` at a time,
when the progress stamp moves, within the recovery ceiling. Eligible initial
bootstrap never counts this display timestamp: placement and compatible-client
acquisition share one attempt pin and consume authoritative executor counters
and fixed operation deadlines instead. Settled failures end either policy
immediately. See [Pool-agent client leases](#pool-agent-client-leases).

Two rules make it cheap enough to write from a hot path. Reports are a narrow
two-column update, so they never race the reconcile writing the rest of the row;
and an image pull, the one phase with a denominator, is throttled to the rate a
byte counter has to move to read as movement. A report that fails to store is
dropped rather than failing the reconcile that produced it. Readers poll: the
client for its status line, and ordinary readiness waits outside eligible
initial bootstrap (ADR 0081). Initial bootstrap uses its independent work
record, not these telemetry timestamps.

## Logging the Steps of Bringing a Pool Up

Progress is for a waiting client and is overwritten as it goes. The server's
log keeps the steps, so a restart's log alone says where the time between a VM
starting and its pool settling went. A pool provider times one reconcile pass
with `poolruntime.HostSteps`, and each step it ends is logged with the pool,
its own `duration` and the pass's `elapsed` time. The Docker engine's steps are
VM stopped to replace it (a repair), VM running, Docker ready, image ready,
container kept / removed / started, a stopped container started in place and
its agent up, box provisioned, or provisioned in place and its builder
restarted if the outbound routing moved, and container healthy or still
starting. discovm's are machine stopped to restart it (a repair), machine
removed to make it again (a repair after one that didn't hold), machine made or started, machine
reached, and box current or provisioned.

The drift scan walks the same steps every minute, so they log at info only
once the pass says it brings the host up (`BringingUp`): the engine says so
when `EnsureVM` started the VM (`VMInfo.Started`), when the daemon did not
answer its first ping (a driver that cannot tell it started the VM), or when
it makes, starts or replaces the container or applies moved bundles; discovm when it
makes or starts the machine or provisions it. A repair always does. Steps before that are held
and logged with it, and a pass that never says so logs its steps at debug.
After the host's steps, `poolruntime.Provider` syncs the agent's known pools,
best effort and with retries: a sync that failed, or that succeeded only after
retrying, logs its `duration` and `attempts`, so the time it took is not lost
between the last step and the settle. How the pass ended is the reconciler's
line ([pools](../internal/resources/pools/DESIGN.md)).

## Pool Image Acquisition

Docker does not fetch on container create: an image the daemon does not hold is
a plain "No such image" error. The engine therefore inspects the configured
sandbox base image, which the pool's container runs, and pulls it if it is
absent, before creating the pool's container or the console
(`Engine.ensureImage`). This is the same rule the pool agent applies
one level down to the sandbox image, and it is what makes a released binary work
on a machine that has never built anything.

Inspect-then-pull rather than pull-always, because the development path below
places images that exist on no registry.

When the configured image cannot be pulled and the daemon already holds another
tag of the same repository, the engine launches the newest such tag instead of
failing the reconcile (`Engine.fallbackPoolImage`). A pool whose agent is a
release behind still schedules sandboxes; a pool with no agent schedules
nothing, so a brief registry outage is not worth taking a working pool offline
over. Only the configured image's own repository is a candidate — no other
image substitutes for the pool agent.

The fallback is a waypoint, not a resting place. `Engine.resolvePoolImage`
re-resolves on every reconcile and the drift check compares the running
container against *that*, not against the configured image, so the pool
upgrades itself as soon as the registry answers and is left alone until then.
Comparing against the configured image instead would remove and recreate a
working pool agent on every reconcile for as long as the outage lasted.

An explicit release manifest in `ServerDefaults.Release` pins provider images
before constructing a driver or engine, including guest and kernel references.
VM resolvers bypass local guest builds in this mode. The manifest's image roles
also supply startup cache staging; see
[release manifests](../../pkg/releasemanifest/DESIGN.md).

## Sandbox Base Image

The Docker driver owns its sandbox base image
(`dockerworker/sandbox-image/Dockerfile`, ADR 26-10-16-423 §10): Ubuntu
26.04 LTS (resolute), systemd, Docker socket-activated, a uid-1000 `discobox`
login user and the tools exe.dev's and boxd's images share. It is the
repository's one Ubuntu ([Ubuntu](../../DESIGN.md#ubuntu)), and keeps its
fast-mirror apt sources, so a box's own `apt` reads them too. Docker CE comes
from Docker's resolute suite. Every sandbox container runs it,
with the platform's and its harness's features provisioned on top, and a
Docker pool's own container runs it too, provisioned as a pool
([ADR 26-10-24-953](../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§2), so a pool host pulls one image. It is also every archil machine's
default base, an earlier release's by digest
([`discovm`](discovm/DESIGN.md#drivers), `DefaultOCIBase`, ADR
26-11-16-619 §4), which boots it with systemd started in a PID and mount
namespace of its own, not as a container. That pin is in code and moved after
a release (`go tool task oci-base:pin`), where this driver's is linked at
release by tag: a release cannot link the digest of an image it builds
alongside its binaries, and a VM driver's provider pulls the image from its
own cloud, so a tag would leave what every pool's machines boot to whoever
pushes it. The pool's container has the host's
Docker socket bound where the image's `docker.socket` listens, so the engine
masks that unit there (`/dev/null` bound over its file) and the container boots
with no failed unit; sandboxes keep it. No harness is an image (ADR 26-10-16-423
§10). Its apt packages are installed in stages before application inputs
(ADR 26-11-06-664, ADR 26-12-02-547): the image's own first, then a head start
for the development tools, then one for the desktop and the browser's runtime
libraries, so a first box provisions those without apt. Feature declarations
remain portable requirements, and a test holds each head-start stage and the
features it names to each other; the provisioner checks the local package
database and skips satisfied apt work. Feature opt-outs skip configuration
without removing base software. Node and its npm are built in too, the exact
NodeSource package the node feature would install (ADR 26-11-19-780), so a
box's first run adopts them; the feature still selects them, owns pnpm and the
npm-global prefix, and installs Node on an image without it. The browser build
itself and harness installation remain feature provisioning.

It is released and staged under its own role, and resolves from the release
manifest's `Images.SandboxBase`, then a provider's
`sandboxBaseImage` setting, the server's `dockerSandboxBaseImage`, and
`dockerworker.DefaultSandboxBaseImage`, which a release overwrites at link
time (`EffectiveSandboxBaseImage`). Every provider that runs the pool agent in
Docker offers the setting. The resolved image is the pool container's
image and what every sandbox runs: the engine hands it to the pool agent as
`DISCOBOX_SANDBOX_BASE_IMAGE` (`sandboxruntime.EnvSandboxBaseImage`), so it is
part of the pool agent's environment and the pool's `configRevision`, and a
moved base image recreates the pool container (`pool-agent/DESIGN.md`,
ADR 26-10-16-423 §7).

## Pool Bundle

A pool is a box
([ADR 26-10-24-953](../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§2): its list of bundles is the pool bundle alone (what it holds is in
[pool-agent](../../pool-agent/DESIGN.md#the-pool-bundle)), placed with the
agent bundle, as a sandbox is. Each resolves from the release manifest
(`Bundles.PoolAgent`, `Bundles.Agent`), then the server's setting
(`poolAgentBundle`, `agentBundle`), and the pool bundle from
`dockerworker.DefaultPoolAgentBundle`, which a release overwrites at link time
(`EffectivePoolAgentBundle`, `EffectiveAgentBundle`). The server counts both
among the release's bundles in its asset store, so they are pulled with the
server's registry credentials and served from the blob store; the assets
service answers what a pool's box is placed with (`PoolBox`: the agent's layer
for the box's platform, the pool's pins, and their blobs for that platform), and a release that moves either
reconciles every pool.

Both pool providers make the box with `poolruntime.ProvisionBox`
(`poolruntime/box.go`), through `pool-agent/provisioner`, over the box as a
`machine.Guest` — the Docker engine's container (`dockerworker/poolbox.go`),
or a disco-vm driver's pool machine. When the placement asks
(`BoxPlacement.Fence`), its first step is the network fence (`FenceBox`,
`poolruntime/fence.go`; ADR 26-11-11-963 §6): it learns the box's network
devices (each with a `device` link), places `/etc/nftables.conf` — a table of
its own, `inet discobox_fence`, admitting on each device only replies, IPv6
neighbor discovery and its DHCP client's replies — and a prefix drop-in
holding every `discobox-*.service` to `nftables.service`, which the base
loads before `network-pre.target` on every boot; loads it and reads it back
as written. A fence that does not read back, or a base without `nft` or the
enabled unit, fails the box with nothing else placed. Only a disco-vm
driver's provider asks, for a held driver's pool machine, and no pool reaches that
today ([discovm](discovm/DESIGN.md#the-pools-box)); Docker and boxd pools
are not fenced this way (963 Deferred). Then it looks for systemd in the box
(`provisioner.RequireSystemd`: `/lib/systemd/systemd` or
`/usr/lib/systemd/systemd`), which runs every unit the pool bundle lays, and
refuses a base without it, naming the requirement, with nothing of the pool
placed (ADR 26-11-16-619 §4). It does so on every box, a Docker pool's
container and every re-apply included: a box running its units has it. Then
it places the agent, runs
`discobox-provision identity` and enrolls the public key it prints
(`PoolMaker.Enroll`), places the bootstrap and the agent's environment
(`bundle.BootstrapFile`, `bundle.EnvironmentFile`) together with every manifest
and layer of the pool's bundles the box's content store reads for its platform
(`PoolBox.Blobs`, read from the server's own asset store through
`PoolBox.OpenBlob` and streamed into the copy at `agentlayer.PlacedBlob`), and
runs `discobox-provision apply --wait`, which applies what was placed, dialing
nothing, and every feature of it (ADR 26-10-30-875 §5): one path for every
pool, however it reaches its control plane, and a machine pool runs what a
Docker pool runs (ADR 26-10-27-767). Each provider records what it
placed with the pool's runtime state (`poolruntime.BoxRecord`); a pool whose
pins or placement moved since — its bootstrap and environment, which carry the
provider's configuration and the pool's own settings, such as
`disableAgentEndpointTls` (`PlacementFingerprint`) — is provisioned again in
its running box, and the agent alone moving provisions nothing (§5). After
every apply, `ProvisionBox` runs `discobox-pool-agent units apply` in the box,
which restarts the agent and proxy when their bundle or placement moved, or,
on a pool whose placement says `HandOver`, starts new ones beside them and
drains the old (ADR 26-11-26-536; see
[pool-agent](../../pool-agent/DESIGN.md#handing-over)). A Docker pool's moved
outbound routing then restarts its builder (`RestartPoolBuilder`). What else a provider places for its agent
— a disco-vm driver's provisioning key — goes in first
(`poolruntime.PlaceBoxFiles`); see [discovm](discovm/DESIGN.md). A step of
either that fails on a filesystem gone read-only, or failing with I/O
errors, names that before the tool's own words (`filesystemFailure`, matched
on the kernel's text in what the error shows, the only thing that crosses the
guest boundary; ADR 26-12-01-848 §4). It names a filesystem, not the root: a
Docker pool's state trees are bind mounts.

## Development Image Convergence

The development image watcher publishes a versioned manifest of
content-addressed sandbox base image, and the agent, pool, platform and
harness bundles. When its explicit environment flag is enabled, server composition
gives one shared `dockerworker.DevelopmentImageSynchronizer` to every engine.
In build-mode it also builds each bundle no pool has built yet on the daemon
it converges, saves it from that daemon into the server's development bundles
(`server/internal/devbundles`) — the layout the asset API serves pools from —
and removes it from the daemon, which never holds a bundle a box runs.

After `EnsureVM` and Docker readiness, both `EnsurePool` and `RepairPool`
converge that manifest before reconciling the pool-agent container. The development
image progress phase is held only when destination inspection finds images to
build, transfer, or retag; disabled sync and already-current images emit no phase. The
synchronizer inspects the destination daemon by reference and image ID, retags
an already-present ID without transferring it, and otherwise streams one
compressed multi-image archive from the developer's Docker daemon into the
driver-provided Docker client. Calls for the same daemon ID and manifest
coalesce. Destination inspection is the durable truth; no synchronized-host
state is persisted.

An image ID belongs to its daemon's image store — the config's digest in the
classic store, the index's or manifest's in containerd's — so the same image has
two IDs when the developer's daemon and the destination's keep different
stores (a Linux host on Docker 29's containerd store, a remote host or a VM
guest from before `vm-image` moved to containerd's on the classic one). The manifest's ID is the developer's daemon's. A destination image
under the manifest's reference with another ID is compared with the source's:
by ID when the stores match, and by its config and its layers' diff IDs, which
neither store changes, when they do not. The same check verifies a load.

This is engine behavior, not a driver capability. Local Docker therefore
usually performs no transfer, while libkrun, vz and wslc receive the same
images over their existing VSOCK or relay transport. Synchronization failures fail pool reconciliation rather than
allowing a host with incomplete development images to become ready.

The manifest has a second form. On a host with no Docker daemon of its own —
Windows and macOS, where the daemon lives inside the pool's VM — the watcher
describes each image instead of building it, and the engine builds it on the
destination daemon's embedded BuildKit, streaming the repository as the build
context over the driver's existing transport. Copy-mode addresses images by
built image ID; build-mode addresses them by a reference content-addressed over
the image's inputs, which is its freshness key. This is what makes development
work at all on a host that never installs Docker, and it is the step the `vz`
backend depends on to build its sandbox base image after the guest boots.

## Image Reclamation

The engine also reclaims what it put on a daemon. Discobox images are labeled at
build time (`harness.ReclaimLabel`), and a labeled image is removed once no
container refers to it and it has been on the daemon longer than the retention
window. The rules live in `pool-agent/imagereap`, shared with the pool agent, which applies
the same pass to its own daemon; ADR 0040 covers why local arrival time rather
than the image's `Created` timestamp decides staleness. The classic image store
records no arrival for a load or a pull, so the engine's image cache load and
its pull of the sandbox base image stamp the image as it lands (`imagereap.Stamp`), and a pass stamps any labeled
image still without one (ADR 26-11-13-655).

The window is 24h, or 15m when `DevelopmentImageSync` is set — the image watcher
supersedes an image every few minutes, so the production window would reclaim
nothing before the disk filled. That field is the whole development signal;
there is no separate mode flag. The server's explicit `imageRetention` setting
(`DISCOBOX_IMAGE_RETENTION`, delivered as `dockerworker.ServerDefaults`)
overrides both, and the engine propagates whatever it resolves into the pool container's
environment, so one setting governs the host daemon and every pool daemon under
it. The sweep interval is derived from the window (half of it, clamped to
[1m, 1h]) rather than configured, which is also how a pool inherits the
development cadence: it is handed a retention, not a mode.

Reclamation runs from two places, because the two daemons are reached
differently. `EnsurePool` reclaims on the daemon behind the pool it just
reconciled, throttled to once per interval per pool: a VM backend has no
long-lived host Docker client for a standing loop to hold, and one superseded
sandbox base image per upgrade is exactly what an upgrade's own reconcile then clears.
The local Docker provider additionally runs a standing loop over the host
daemon, at that same derived interval, where development rebuilds deposit an
image per build with no pool activity required to notice.

`Engine.imageKeepReferences` is what the container check cannot infer: the
configured sandbox base image, which has no container while every pool is
stopped, and the development image set, whose sandbox base is what every
sandbox and pool container is created from, though no container may run it
yet.

That keep set is a startup snapshot, so it cannot be the only protection: an
image built after the server started is in no keep set at all. `imagereap` never
reclaims the newest image of a repository a keep reference names for exactly
this reason — see ADR 0040 §5. A repository no keep reference names has no such
floor (ADR 26-11-13-655 §3).

## Image Staging

A Docker pool's container runs the sandbox base image, so ensuring the pool's
image stages the one image its sandboxes run: loaded from the image cache when
it is staged there, pulled otherwise. A pool container already on it touches no
image. There is no separate image staging operation or periodic prepull.

### The Image Cache

An image absent from a pool's daemon is loaded from the image cache on this
machine before it is pulled (`Engine.loadFromCache`, `image_load.go`; ADR 0113).
The cache is the `imagecache.Layout` the CLI staged a release's images into.
`ServerDefaults.ImageCache` carries it from the server's `imageCacheDir` and
every provider puts it on its engine's `Config.ImageCache`. What decides a load
is the lease: an image is only loaded into a daemon whose lease says
`DaemonOnThisMachine`, because one elsewhere is closer to its registry than to
this disk. The driver answers for every client it hands over, so a docker
provider pointed at a remote host is pulled to rather than loaded into.

A load must arrive under the registry digest a sandbox is pinned to (ADR 0016
§6), and the two image stores get there differently. The containerd store
imports the archive's `index.json` as the registry's own index, so the digest
holds as the image lands. The classic store — a remote host's, or a VM guest's
from before `vm-image` moved to containerd's — records no digest for a load, so the engine follows it with a pull of
`repository@<index digest>`, which downloads no layer because the config is
already present and records the digest. The engine then checks the daemon
reports that digest; any failure removes what the load left and falls through
to the pull, so the cache never makes an image harder to get.

Both routes run through `ensureImageRef`, and each is reported as what it is:
`loading_pool_image` rather than `pulling_pool_image`.

A load reports two stretches under that phase. The first is the archive written
into the daemon; the second is the extraction, which the classic store only
starts once it has read the whole archive and which is most of a load's time.
The engine asks for the classic store's per-layer `Loading layer` messages and
places them by the image config's diff IDs, so a layer the daemon already holds
and skips without a word still counts as extracted
(`extracted`/`layersExtracted` on the pull progress). The containerd store
reports no layers during a load, so there the extraction counts only arrive
with the load's end.

## Pool Runtime Lifecycle

Pool runtime lifecycle is not the same as pool row deletion. The engine
replaces the pool-agent container (and a VM driver may replace the VM) for an
existing pool during reconciliation or repair, but the pool row and pool ID
are preserved: recovery is strictly in-place, and pool-local state survives in
the bind-mounted state trees. A pool container mounts no named volume: no
daemon runs in it (its agent drives the hosting daemon through the bound socket, and
BuildKit keeps its state in `PoolBuild`). Pools made before that carry an empty
legacy `discobox-pool-<id>-docker` volume once mounted at `/var/lib/docker`,
which the engine removes before it creates the pool's next container; dropping
the mount bumped the layout version in the config revision, so drift recreates
every older pool's container once. It runs the sandbox base image, whose
`VOLUME`s for container-runtime state
([ADR 26-11-23-993](../../docs/adr/26-11-23-993-container-runtime-state-is-on-the-boxs-root-never-on-a-declared-volume.md) §4)
give it, and every container on that image (the console, a state removal),
empty anonymous volumes; each removal passes `RemoveVolumes`. Pool row
deletion is intent-based and allowed only after
the control plane proves no sandbox is assigned to the pool.

`RemovePool` removes everything the engine made for the pool on its daemon.
`Engine.RemovePoolRuntime` is the runtime: the pool container, any console
container left behind, the
sandbox network, and an older pool's legacy volume (`RemoveVolumes` drops
anonymous volumes only). On a daemon not known to be the pool's own
(`DedicatedDaemon` false: the local Docker driver's, shared with other pools)
`RemovePool` first stops the pool container, so its agent starts nothing more,
then removes the sandbox and snapshot build containers that agent made
(`agentcontainers.RemovePool`,
[ADR 26-11-19-441](../../docs/adr/26-11-19-441-explicit-pool-deletion-cleans-up-its-shared-daemon-containers.md)),
then the pool's own state directories, `layout.PoolTrees` (data, cache,
proxy, identity), with a one-shot container on the pool container's image —
or, with no container left, an image already on the daemon, never pulled —
and only then the runtime, so a failed attempt still has the image on retry.
The deleting row's project and pool IDs are the authority: a container is
removed only when both labels match exactly and it is a sandbox
(`discobox.sandbox.managed`) or that pool's snapshot build (by name), so a
sibling pool's containers stay. Nothing else would remove any of it: the
agent's reaper of unknown pools needs a live agent of the same project, and no
reaper may enumerate identity keys (ADR 0063). The data goes at once, without the reaper's 24-hour retention
(ADR 26-10-01-876): that retention guards a reaper's inference, and this is an
explicit, authorized deletion of a pool that has no sandbox row. A dedicated
daemon's trees are on the disk `DeleteVM` destroys.

Removing a pool on a dedicated daemon does not require reaching it. A
*connection* failure is logged and skipped rather than returned: nothing about
retrying makes a daemon reachable, so failing there strands the pool row and
its disks permanently — which is exactly what a VM guest that boots without
bringing Docker up would cause. The skip leaks nothing, because `DeleteVM`
destroys the guest and everything in it. A daemon not known to be dedicated
is never skipped: the local driver's `DeleteVM` is a no-op, so a skip would
leave the agent's containers running there with nothing to remove them. A
connection failure there, like any other, fails the delete, and the pool
reconciler keeps the row and retries until the daemon is back (ADR
26-11-19-441). A daemon that answers and still refuses the removal is
reporting something a retry can fix, and that error keeps driving the
reconcile.

The local Docker provider also uses `RemovePool` for
[offline uninstall](../DESIGN.md#offline-uninstall-teardown). Its engine
runs without the drift watchers, and the confirmed uninstall authorizes
removal of the pool and its boxes while the serving process is down.

A pool container that is stopped but has not drifted (same image and
labels) is started in place, not rebuilt
([ADR 26-11-17-503](../../docs/adr/26-11-17-503-a-stopped-pool-container-that-has-not-drifted-is-started-in-place.md)):
a VM that stops with the server (`libkrun`, `vz`, `wslc`) comes back with its
pool container stopped, as does a Docker pool whose daemon restarted. The
start closes placement, marks the pool started, records a box start, starts
the container and waits for its agent, then carries on as for a running box:
only moved bundles or a moved placement are applied, and nothing is
re-enrolled. The wait is the container's healthcheck when it has one (an agent
listening on IP); without one (VSOCK on `libkrun` and `vz`) it is the agent's
unit reading `active` (`Type=notify`: the agent has said it is ready), for up
to a minute. It is rebuilt instead when it is not the container the runtime
state names, has no box recorded as provisioned in it, is `dead` or
`removing`, or the pass is a repair; and in the same pass when Docker refuses
the start, or the container ends the wait stopped, `unhealthy`, or with its
agent's unit not active. A healthcheck still `starting` at the bound is
`sandbox.ErrPoolNotReachable`, as for a running container.

`RepairPool` is the recovery hook for pools whose runtime is known to be
unhealthy, including a runtime whose agent never registered within the
registration timeout. The engine replaces the container and replaces the VM
only when it is missing or unhealthy: `InspectVM` reports it not running, or it
reports a running VM `HostedHere` whose Docker daemon does not answer within a
short check. The second case exists because a hypervisor's running state says
nothing about the guest — a guest whose storage never mounted, or whose kernel
is wedged, stays running for as long as the VM exists, and nothing but repair
would ever restart it. It is confined to VMs hosted here (`vz`, `libkrun`,
`wslc`), where nothing but the guest stands between the engine and the daemon.
A VM reached over a network can go silent because of the network, and a restart
would kill a healthy pool on every retry without fixing it; the local Docker
driver has no VM to restart at all.

`RepairPool` calls its `sandbox.HostStopped` once the engine has stopped the
VM to replace it, before `EnsureVM` starts a new one, with why (the VM was
gone, was not running, or its Docker daemon did not answer). The pool
reconciler records the restart there, on the pool and the boxes it stopped
(`server/internal/resources/pools/DESIGN.md`), so it is in place before the
new VM's agent can report a box. disco-vm repairs only the pool's own
machine, whose boxes are machines of their own, so it never calls it.

The control plane launches and provisions the pool's container over the VM's
Docker daemon on every backend; the bootstrap is placed in the pool's box by
the engine.

## Pool Host Console

`Engine.OpenConsole` runs an operator's command as root on the machine hosting
a pool: in a privileged container in the host's PID, IPC, network, UTS, and
cgroup namespaces, running the sandbox base image, with the host filesystem
bind-mounted at `/host` and the host's Docker socket in place. (The base
carries the Docker *client* for this: a console with the daemon's socket and
no client can inspect it only by hand.) It exists to debug the backends
themselves — a WSL or macOS VM that will not bring Docker up, an agent that
never registers — which is why it is engine-owned and reached through
`Driver.AcquireDockerClient` rather than through the pool agent: the agent is
one of the things a broken host is not running. It is exposed as
`sandbox.PoolRuntime.OpenConsole` and served at the control-plane edge (see
[server](../DESIGN.md#pool-host-console)).

A `ConsoleOptions` with `Terminal` runs the agent's console helper as the
container's command (ADR 26-12-11-469 §3). The console container is from the
pool image, which has no agent, so the agent is copied in before start from the
pool's own container (`ContainerName`, its `agentlayer.AgentPath` read through
the archive API, which resolves the `current` link inside it and reads a
stopped container too). A pool with no container, or none holding the agent,
has no terminal console (`sandbox.ErrPoolConsoleNoAgent`); a command still
runs there.

Otherwise the console runs one command, with no terminal (ADR 26-12-04-307): a
`ConsoleOptions` with neither `Command` nor `Terminal` is refused. Each command gets a temporary
container of its own, attached before start so short commands lose no output,
its output demultiplexed into `sandbox.Stream`'s stdout and stderr, with stdin
half-close and the container's exit status. Closing the stream removes the
container and releases the driver lease. `Stream.Signal` sends the client's
signal (Ctrl-C arrives as one, with no terminal) to the command's process
group, as a terminal's would reach its foreground group: the runtime makes the
command a process group leader, and a `kill` run in the console container,
which shares the host's PID namespace, signals that group. TSTP is carried as
STOP, since that group is orphaned, and a name the protocol does not carry is
refused.

The console is deliberately outside the pool's convergence machinery:

- There is no drift reconcile, no health wait, and no pool-readiness gate,
  because a console is asked for precisely when the pool is not healthy.
- It carries `LabelPoolConsole`, never `LabelPoolAgent`. Pool runtime drift
  detection reconciles and deletes containers carrying the pool-agent label,
  and a console is not a pool runtime. The pool agent's own reaping is keyed
  off `discobox.sandbox.managed`, which the console also does not carry.
- Nothing reconciles a console container away, so `RemovePool` removes every
  one the host still has, by label: a command's whose removal never ran, and
  the persistent console an earlier release kept, which carries the same
  labels.
- It gets no CPU or memory limit: the console is not workload, and an operator
  debugging a host that is out of memory should not be capped by the pool's
  share of it.

The host filesystem is bound at the daemon's default (private) propagation.
`rslave` would reflect mounts made on the host after the console started, but
the daemon refuses it unless `/` is already shared or slave, which it is not on
a stock host or a WSL distro. The console shares the host PID namespace, so
`nsenter -t 1 -a` reaches the host's live mount table anyway.

## Pool Host Logs

`sandbox.PoolRuntime.OpenLogs` is the console's companion for a host that
cannot be attached to at all. The console needs the host's Docker daemon; this
is what says why there isn't one. It is served at the control-plane edge (see
[server](../DESIGN.md#pool-host-logs)) and reaches the driver through
`RuntimeProvider.OpenLogs`, which the engine passes straight to
`Driver.PoolLogs` — the engine owns Docker, and the log worth reading here is
the one from underneath it.

There is no uniform pool host log, so the driver names what it opened and the
stream carries that description to the operator:

| Driver | Log | How |
| --- | --- | --- |
| `vz`, `libkrun` | guest serial console | the file the VM appends across every boot, in the pool's state (vz) or runtime (libkrun) directory |
| `docker` | Docker daemon journal | `journalctl` on the control plane's own machine |
| `wslc` | guest journal, else its kernel ring buffer | a guest process over the session, since the platform owns the guest's boot and the host captures no console |

A followed read waits for a log that does not exist yet rather than failing.
The console file is created when the VM starts, and everything before that — the
guest image fetch, the disks — is precisely the wait an operator opens the log
to understand; failing there answers "the VM has not started" to someone who
already knows. Without `--follow` there is nothing to wait for, so a missing log
is still an error.

Three properties are load-bearing:

- **The VM drivers read a file, not a live device.** The boot an operator needs
  is usually the one that ended, and a guest that panics before Docker starts
  leaves nothing else behind. Tailing (`dockerworker.TailFile`) scans backwards
  from the end, so a console log spanning weeks costs one read of its tail.
- **The docker driver declines rather than substituting.** Its "VM" is a
  machine, and a daemon reached over `tcp://` or `ssh://` keeps its journal on
  that machine, not this one. It checks the daemon is local and that
  `journalctl` exists, and otherwise returns `sandbox.ErrPoolLogsUnsupported`
  with the reason — an empty stream would read as a host with nothing to say.
  A daemon on this machine that keeps no journal answers with journalctl's own
  explanation, because stderr is part of the stream.
- **A non-zero exit ends the stream, it does not replace it.** The tools being
  run explain themselves on stderr, which is merged in, so what they said has
  already reached the operator by the time they fail.

## Provider Check

`sandbox.Provider.Check` asks whether a provider instance reaches what its
pools' first create needs, and makes nothing ([ADR
26-11-15-089](../../docs/adr/26-11-15-089-a-provider-instance-is-checked-on-request-without-making-anything.md)).
It is required at every layer: `poolruntime.Provider` delegates to
`RuntimeProvider.Check`; `discovm.Runtime` asks its disco-vm driver's `Check`,
the call `poolMachine.create` makes first (`checkDriver`, so both say the same
thing), and then refuses an account none of its pools could authenticate with
(see [discovm](discovm/DESIGN.md)); `dockerworker.Engine` asks `Driver.Check`. The server calls it only on
request (see [providers](../internal/resources/providers/DESIGN.md)).

An error wrapping `sandbox.ErrPoolNotReachable` or
`sandbox.ErrProviderNotReachable` is nothing answering (fix the server's
network); any other is a refusal (fix the instance's config). A check marks
what does not answer with the second: a check has no pool, and the first's
text names a pool agent. It is also what an error a provider's build returns
too must carry (the `docker` driver pings its daemon at build): a build error
reaches every resolver, and sandbox calls wait on `ErrPoolNotReachable` but
must fail at once on a provider that cannot be built. A pool's create runs the
same driver check (`checkDriver`) and marks its unanswered service
`ErrPoolNotReachable`, which the pool reconciler waits on.

| Driver | Checks | Unreachable when |
| --- | --- | --- |
| disco-vm (`boxd`, `archil`, `hcs`) | the driver's `Check`: boxd's account and region, a held driver's hypervisor; then that a pool could authenticate | `unreachable`: a dial or gRPC unavailability; `ErrProviderNotReachable` |
| `docker` | a ping of the daemon it is pointed at, the same one its build makes | the client cannot connect (not a socket it may not open); `ErrProviderNotReachable` |
| `libkrun` | `CheckHost` with KVM: libkrun, passt, `/dev/kvm` | never: no service |
| `vz` | `vzvm.Supported` | never: no service |
| `wslc` | Windows, and `EnsureInstalled` | never: no service |

## Pool Runtime Drift

Runtime drift detection is backend-owned. The local docker provider runs a
watcher over the shared daemon: it lists managed pool containers, compares
them with pool rows, and uses the engine's config revision
(`Engine.ShouldReconcileWorkerContainer`) for drift. For pool rows that still
exist it marks the pool dirty; the only direct side effect allowed is deleting
an orphan managed runtime with no pool row (`Engine.RemovePoolRuntime`: its
container, console, network and legacy volume, never its state trees, which a
row restored from a backup still needs). The scan lists containers before
pool rows, and reads the rows from the primary: a row commits before its
container exists, so the reverse order, or a replica that lags the row, would
remove the container of a pool created just before. VM-per-pool
backends get drift detection through `InspectVM` during normal reconciliation.

The server-created runtime (pool container, console, network, legacy volume)
is the watcher's / `RemovePool`'s job. A pool deleted through the control plane
has its agent's containers and its state directories removed by `RemovePool`
too, from the identity `agentcontainers` owns and the list `pkg/layout` owns
(`PoolTrees`). What a deletion never reached — a pool row gone without
`RemovePool`, its containers and trees — is the agent's: on each successful
`ReconcilePool`, the provider hands the now-ready agent the authoritative pool
set via the `pool-sync` API, and the agent reaps their data, cache and proxy
directories after its retention. No reaper removes an identity directory (ADR
0063), so a pool gone without `RemovePool` (its row deleted directly, or its
container cleaned up as an orphan) keeps its `agent.key` on a shared host until
an operator removes it. This is a no-op on isolated per-pool daemons.

The set is read before the agent scans, so a sibling pool committed in between
is missing from it; the agent spares what was made after the read
([pool-agent pool-sync](../../pool-agent/DESIGN.md#sandbox-state-channel)).
`syncKnownPools` reads the set from the primary (`ControlPlane.ListPools`),
takes the time just before, and sends its age to an agent that declared
`poolSyncListAge`, any other the bare set. What the agent declared is read again
from the primary on each attempt, and an attempt whose pool has no status
report yet is retried. `poolSyncRetryBackoff` caps the waits between attempts
(about 15s in all) and `poolSyncAttemptTimeout` (a minute) caps each attempt,
so a pass whose agent answers slowly can hold the set for minutes, and the age
it sends says so. Waiting for a first report is bounded by the backoff alone:
past it that pass syncs nothing and logs `pool-sync failed`, and the next
reconcile tries again.

The watcher's initial drift scan and its event loop both run in the
background: provider initialization starts the watcher and returns
immediately. The initial scan is best-effort — its failures are logged, never
fatal. Drift detection is only about pool host runtimes: it must not inspect,
reconcile, or delete user sandbox containers hosted inside a pool; those
belong behind the pool-agent sandbox runtime API. It must never delete a
persisted pool row.

## Pool Failure and Recovery

The `failed` phase is reserved for pools whose *initial create* never
succeeded, and is retried, not terminal. A pool is stateful once its runtime
has completed create and its agent registered (`Pool.EverCreated()`, keyed off `RegisteredAt`): it may own
runtime volumes and assigned sandboxes, so the control plane makes every
effort to reconcile it back to health instead of abandoning it.

- A failed reconcile of a never-created pool shows the `failed` phase and
  clears ready/schedulable. `failed` means the last attempt failed, not that
  the pool is abandoned: the reconciler starts a new bootstrap attempt after
  a backoff, beginning with `RepairPool`
  (`server/internal/resources/pools/DESIGN.md`, "Initial bootstrap waits").
  A provider error the reconciler waits on rather than fails with
  (`sandbox.ErrPoolNotReachable`: a service or host that does not answer) is
  kept on the attempt, and an attempt that expires names it, `… (last
  waiting on: …)`, so the pool's error says why it made no progress (ADR
  26-11-15-089 §5).
  A created pool keeps its state and records the failure as its error
  message against that generation; it reads `offline` only when its agent's heartbeat is also stale, since `offline` is a
  liveness verdict. Either way it is re-driven (`SchedulePoolRepair` bumps the
  generation so schedulers can tell a pending retry from a settled failure).
- A reconcile failure while sandboxes are assigned repairs the runtime in
  place rather than recording the failure.
- A registered pool whose host is broken is repaired, with no sandbox
  needed. That is either a pool silent past a bound with evidence against
  its host, or one whose agent reports that its host can't write its disk
  ([ADR 26-12-01-798](../../docs/adr/26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md),
  `server/internal/resources/pools/DESIGN.md`, "A broken host is
  repaired"). A provider's part is the evidence. A failure that its service
  answered is a plain error. A host it reports up that doesn't answer
  carries `sandbox.ErrPoolHostUnresponsive` beside `ErrPoolNotReachable`.
  `poolruntime` marks that error itself when the server dials an offline
  pool's agent and gets no answer. A service that doesn't answer is
  `ErrPoolNotReachable` alone, and is only waited on.
- The docker watcher re-marks a created but failed/offline pool even when its
  container is gone, so a missing runtime is recreated.
- A running pool whose moved bundles or placement do not resolve or apply is
  never failed for it: it keeps the box it last provisioned (ADR 26-10-24-953
  §5) and the reconcile settles cleanly. Every place a provider keeps the
  box this way reports it with `sandbox.ReportBoxKept` from the reconcile's
  context — the only way the server learns the pool still runs its previous
  agent, which its health waits on after an upgrade (ADR 26-11-14-624 §1).
  It is a report, not an error, because an error is a pool failure: it ends
  every start waiting on the pool and repairs a pool with sandboxes. The
  reconciler counts the reports on the pool (`Pool.ApplyFailure`). A failure
  to place the box's own tree on a filesystem that refuses it (EROFS, EIO;
  `provisioner.PlaceError`) is the host's: `poolruntime` marks it
  `sandbox.ErrPoolHostFilesystem`, and the reconciler repairs such a pool.
  A step's output saying the same is never marked: the step may have made
  that mount read-only itself
  ([ADR 26-12-08-241](../../docs/adr/26-12-08-241-a-pool-whose-in-place-apply-keeps-failing-is-recorded-and-one-failing-on-its-host-is-repaired.md)).
- Every place a provider makes or starts a pool's box, or may restart the
  agent in a running one, reports when with `sandbox.ReportAgentStarted`, as
  soon as it does, so the upgrade watch counts the new agent's first report:
  a box start (`AgentStartBox`) just before a Docker pool's new or stopped
  container starts, or a VM pool's machine is created or started (ADR 26-11-15-294
  §1); an in-place start (`AgentStartInPlace`) once placement is closed and
  before the apply that may restart the running agent, on a Docker pool's
  running container and on any machine the pass did not create
  (ADR 26-11-15-602 §1). One in-place start covers whatever the apply's
  units restart or hand over to.

## Pool Agent HTTP Routing

Transport leasing is represented by `server/internal/transport.HTTPClientLease`.
The provider obtains pool-agent connectivity from
`RuntimeProvider.AcquirePoolAgentClient` and attaches per-request token
providers to the lease so credentials are minted close to use and are not
cached as driver or lease state.

The provider-facing logical URL space for a pool agent is:

```text
https://pool/api/project/{project_id}/pool/{pool_id}/...
```

The `https://pool` authority is a stable logical authority, not necessarily a
real DNS name. Drivers translate it into something that reaches the in-guest
pool-agent HTTP server. The pool agent validates that `{project_id}` and
`{pool_id}` match its bootstrap identity before performing any operation, and
sandbox routes require a short-lived scoped bearer token signed by the control
plane.

## Sandbox Pool API

The pool-agent HTTP server owns sandbox runtime operations inside one pool.
The control plane still owns persistence, authorization, events, and desired
state; calling the pool API must be done from reconciliation or provider
operations after intent has already been accepted and stored. The exception is
operator maintenance the pool agent owns end to end and answers synchronously,
which has no intent to store: `cache/clear` is forwarded straight from the
API request and the caller waits for the agent's answer. Reads are the same:
`audit/http`, `audit/socks` and `audit/dns` relay the pool proxy's audit, and
`ListHTTPAudit`, `ListSOCKSAudit` and `ListDNSAudit` put the sandbox a read names into the `audit:read` token as
well as the query, so the agent narrows by what the control plane signed. `OpenHTTPAuditArtifact` reads a
recorded body over the agent's hand-wired `audit/http/{id}/{artifact}` route the
way `ExportTree` reads a tree: the lease is released when the body is closed,
not when the call returns. The canonical
contract is `pool-agent/api/openapi/pool.yaml`; operation endpoints are
synchronous from the pool's perspective.

Every error the agent's handlers return is `application/problem+json`, and
`mapPoolClientError` classifies it by status and RFC 7807 type (`archived`,
`image unavailable`). An error status in any other form came from outside the
handlers — above all the router's plain-text 404 for a route an older agent
does not have, and its generated server's JSON 400 for a request it cannot
decode or validate — and `contractClient` reports it with its status instead
of leaving the generated client to fail decoding it. The 404, and the 400 whose
decoder names an unexpected field (`refusesAnUnknownField`), are
`sandbox.ErrPoolAgentUnsupported`, never `ErrNotFound` or a plain failure: the
agent is behind, not the resource missing or the request wrong. Every upgrade
has that window, because the server restarts first and a pool's agent is
replaced after it; compatibility across it is not kept, only convergence once
both are current. The generated server's other 400s, a value its validators
refuse, can come from a current agent and stay plain failures.

### The Durable Tree

`Provider.ExportTree` and `Provider.ImportTree` (`poolruntime/tree.go`) reach
the pool agent's `GET`/`PUT .../sandboxes/{id}/tree` outside the generated
client: the body has no schema, it is unbounded, and both ends stream it. They
are required methods on the core interface rather than an optional capability —
every backend stores a sandbox's durable state the same way, through the pool
agent, so there is no runtime variation for optionality to express.

Neither reads its pool out of runtime state alone, for the same reason: runtime
state is only written once a create has returned a runtime sandbox.
`ImportTree` names its pool because the row does not exist yet (ADR 0123 §3);
it resolves and waits for a schedulable pool the way a create does, and returns
the pool the tree landed on so the row created afterwards names where the data
actually is. `ExportTree`, `Archive`, `Remove`, `AcquireHTTPClient`, `Update`, `PowerDown` and the
power instructions (start, stop, restart, suspend, ensure-running) prefer runtime state
when there is any and fall back to the pool on the sandbox's row
(`agentClientForSandbox`; `placedPoolClient` for `Remove`). A sandbox whose create failed before its agent
reported has no state; it is exactly the one somebody wants to export, broken
where it is with a tree on the pool the row still names, and a delete of it
must still reach that pool: answering not-found from the empty state lets the
row go while the container stays. So must an archive: a create the archive
intent superseded made its container but never wrote its state, and an archive
answered not-found settles `archived` with the container still running. So
must a power-down and a power instruction: a create that failed or lost its
answer after the agent made the sandbox leaves it running and reporting through
that pool, and a power-down answered not-found from the empty state settles the
power reconcile while the sandbox never stops (#2251); an update (egress
policy, secrets, a harness change's reservation) answered so is settled too,
and never reaches it. An archive, an update, a power-down
and an instruction wait on that pool as one with state does, so an unreachable
pool is reported as such, which keeps a wake rather than spending it. The agent's delete finds the container by
its labels, so asking it with no state removes whatever it made. That delete
does not wait for its pool, though, as one with state does: a pool that
cannot be reached at once, or whose agent then does not answer the delete,
answers not-found and the row goes, since a pool
that never came up could otherwise hold its sandboxes and itself forever. What
it made is its own reaper's once it is back
([pool-agent](../../pool-agent/DESIGN.md)).

The agent's refusals survive the hop as statuses — "it is running", "this pool
already holds that sandbox" — because both are answers a person acts on, not
facts about a pool the caller never asked about.

## Control Plane Reachability

A pool agent reaches the control plane over a URL it dials; on a Docker or
remote provider with no `controlPlaneUrl` that URL is a socket the agent serves
itself, over a channel the server opens to it (below), so the server needs no
address its pools can reach and no TCP port (HTTP is opt-in, see
[server](../DESIGN.md#listen-endpoints)):

| Backend | Agent reaches the control plane by |
| --- | --- |
| `libkrun` | VSOCK to the host CID |
| `vz` | VSOCK to the host CID, accepted by the driver's own listener |
| `wslc` | `unix://` socket served by the in-guest relay, bound into the pool container from the guest (`Config.RelaySocketDir`) |
| `docker` | `controlPlaneUrl` when one is configured; otherwise `unix://` the agent's own socket, over the [control-plane channel](#the-control-plane-channel) |
| disco-vm on a remote driver (`boxd`, `archil`) | `controlPlaneUrl` when one is configured; otherwise `unix://` the agent's own socket, over the [control-plane channel](#the-control-plane-channel) |

A Docker pool container binds from the host only its state trees, the Docker
socket it drives, the `/dev/null` mask over `docker.socket` and the operator's
`hostMounts`
([ADR 26-12-02-625](../../docs/adr/26-12-02-625-a-docker-pool-reaches-its-control-plane-over-the-channel-and-binds-only-state-from-the-host.md)).
A new bind of any other host path needs a reason of that kind; transport is
never one.

The Docker provider's channel is dialed on the port the pool's container
publishes on `127.0.0.1`, as every other call to the pool is, on a lease that
does not wait for the agent's healthcheck
([Pool-agent client leases](#pool-agent-client-leases)). That needs
no address the pool can reach and nothing the server listens on, whatever the
daemon, but it does need that port reachable from the server, as every
server-to-agent call already does: a daemon on another machine, reached over
`ssh://` or `tcp://`, runs pools the server cannot call either way.

Of several servers sharing one database, only the holder of a pool's
`pool-channel/<pool>` lease dials its channel, for a Docker pool as for a
pool on a remote disco-vm driver (ADR 26-12-08-417 §3).

### The Control-Plane Channel

[ADR 26-10-30-875](../../docs/adr/26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md):
a Docker or remote provider whose `controlPlaneUrl` is empty is built with the
server's carrier hub (`poolruntime.ControlPlaneStreams`), so the server needs no
address its pools can reach. A local Docker daemon's pool is dialed on the
agent port its container publishes on `127.0.0.1`, the same lease every other
call uses.

```mermaid
sequenceDiagram
    participant H as poolruntime channel holder
    participant A as pool agent front
    participant S as agent socket
    participant P as agent / proxy unit
    participant C as carrier hub
    H->>A: GET .../control-plane-channel, WebSocket discobox-control-plane.v1, server token (pool:control-plane-channel)
    A-->>H: 101
    H->>A: TLS 1.3 in binary messages, pinned both ways
    Note over H,A: cpmux session inside the TLS
    P->>S: unix:///run/discobox/control-plane.sock
    S->>H: cpmux stream "control-plane"
    H->>C: Push(poolID, stream)
```

- **Who holds it.** `poolruntime.Provider` (`controlPlaneChannels`) holds one
  per pool from `ReconcilePool`/`RepairPool`, *before* the runtime's
  `EnsurePool`, because the agent cannot make its first report, which the
  runtime waits on, until a channel is open; it redials with backoff and
  releases on `RemovePool` and `Close`. A channel that had lasted and dropped
  is redialed every second for 30 seconds before the backoff starts
  (`channelRedialGrace`): such a drop is a hop between the ends that comes
  back within seconds, and doubling from the first failed dial left the pool
  unreached for twice as long as the hop was down. It dials the agent on the
  runtime's channel lease (`AcquirePoolAgentChannelClient`), which reaches an
  agent that is not ready yet, since the agent is ready only once the channel
  is open; it uses the lease's transport rather than its client, so no client
  timeout cuts it.
- **Which server holds it.** When several servers share the database
  ([ADR 26-12-08-417](../../docs/adr/26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  §3), only the holder of the cluster lease `pool-channel/<pool>` dials: the
  agent keeps only its newest channel, so two dialing would replace each
  other's on every redial. Every server's provider, from its `Initialize`,
  lists its pools every third of the lease's TTL and asks for each pool's
  lease as often; a holder that loses it closes its channel, and
  one that stops releases it before `Close` returns, so the next holder dials
  within a poll. A server that finds the pool's row gone or being removed,
  before each try for the lease or after a dropped channel, stops holding it
  and dials it no more: only the server whose reconcile removes it is told,
  and a peer taking the lease it let go would redial a pool mid-teardown.
- **How it crosses a front.** A binary WebSocket, asked for over HTTP/1.1
  ([ADR 26-10-31-152](../../docs/adr/26-10-31-152-the-control-plane-channel-is-a-websocket.md)):
  a hosted edge (boxd's) forwards WebSockets, not an upgrade to a protocol of
  its own.
- **What keeps it live.** Each end of the `cpmux` session pings the other every
  15 seconds, even with no open streams. The ping travels inside the pinned TLS
  as WebSocket data, so intermediaries see traffic without a second WebSocket
  heartbeat. A ping unanswered for 30 seconds closes the session and lets the
  holder redial. A stream's write that can't be sent for 30 seconds fails, and
  leaves the session open. The timeout is that long because the path through a
  provider's edge stalls for many seconds and recovers. It is no longer because
  a pool whose status has not arrived for 90 seconds is taken to have stopped
  answering: a dead channel is noticed after up to 45 seconds, and the next
  status follows within 30.
  Some failures of a single stream are handled apart from that timeout. A
  stream that names no target within 30 seconds is closed alone. A stream that
  can't be acknowledged within 30 seconds closes the session, because nothing
  else would end the request waiting on it. A stream that is not acknowledged
  within 75 seconds closes the session too, which is yamux's limit.
  A dropped channel closes its streams; new pool connections wait for the
  replacement channel. The separate create stream recovers an unanswered
  request through fresh protocol discovery and a retry of the same sandbox
  ID (`poolruntime.createOnPool`), rather than replaying bytes on a new channel.
- **What a stall leaves behind.** Each end logs a ping still unanswered after 5
  seconds, a late reply, and a write blocked for 5 seconds. The error that ends
  a channel says how long the peer had been silent, how long a write had been
  blocked, and how many streams were unanswered and for how long. During a
  stall each end also writes a goroutine dump, at most one a minute and keeping
  20: the server into `channel-stalls` under its state directory, the pool
  agent into `/var/lib/discobox/channel-stalls`.
- **What it trusts.** The TLS is the channel's own whatever the front is (an
  edge that terminates HTTPS sees cleartext): the agent presents the pool's enrolled
  key, which the server checks against the pool row, and the server presents
  its pool-agent issuer key (`PoolManager.AgentIssuerKey`), which the agent
  checks against its bootstrap's `controlPlanePublicKey`. No CA.
- **What reaches the server.** Each stream is pushed to the carrier hub as the
  pool's, so it reaches only that pool's routes
  ([auth](../internal/auth/DESIGN.md#authentication)).
- **The bootstrap** says `controlPlaneChannel` and names the agent's socket
  (`poolagent.ControlPlaneChannelURL`) as its control-plane URL; providers
  fill in their own URL only when the maker left it empty. The VM backends
  (`libkrun`, `vz`, `wslc`) pass no hub to `poolruntime.New` and hold no
  channel; `vz` and `wslc` hand the hub to their drivers only for the
  connections their guests dial inward.

The pool end is [`pool-agent/cpchannel`](../../pool-agent/DESIGN.md#startup-flow).

## Pool Boot Metadata

The bootstrap — control plane URL, project/pool identity, control-plane trust
key, agent listener — is the pool maker's (`PoolMaker.Bootstrap`), completed
with the engine's transport URLs, and placed in the pool's box as
`bundle.BootstrapFile` by the engine, uniformly on every backend. It holds no
credential: the box makes its own key, which its maker enrolls (ADR
26-10-24-953 §4). VM drivers only need their platform's Docker bring-up; they
carry nothing of a pool in VM user data.

## Pool Policy

`poolruntime.PoolPolicy` is the configuration every provider instance carries
whatever backend it runs pools on. Each provider's own `Config` embeds it
anonymously, so its fields flatten into that provider's JSON and appear in that
provider's catalog through `PoolPolicyConfigFields`. One declaration, and no
backend that can quietly be missing a setting the catalog claims it accepts.

The split is what the setting describes. Anything about how a pool treats what
it holds — its own disk, the sandboxes it hosts — belongs here; anything about the machine a pool happens to run on
— image, region, socket, disk sizes — stays in the provider's own `Config`.

Values reach the pool beside its bootstrap, as the agent's environment file
(`bundle.EnvironmentFile`) the provider renders (`PoolPolicy.Env`, which the
Docker engine's `poolPolicyEnv` adds its own to). An unset policy field
must serialize away entirely: `Config` is hashed into `configRevision`, so
materializing a default would recreate every pool already running at upgrade
for a policy nobody asked for. `ProxyAuditRetention` follows that rule, and so
does the engine's `ImageRetention`, which comes from the server's setting rather
than from `PoolPolicy`.

`ProxyAuditRetention` governs how long the pool proxy keeps an audit row and
the recorded body or upgraded stream it names
([proxy/DESIGN.md](../../proxy/DESIGN.md#retention)).
It does not govern the proxy's response cache, which is content-addressed and
bounded by bytes rather than time.

`proxyAuditMaxSize`, `proxyAuditMaxPercent` and `proxyAuditBodyHead` are the
pool proxy's spool budget
([proxy/DESIGN.md](../../proxy/DESIGN.md#spool-budget)). They are declared once
as `proxyagent.AuditLimits` and embedded in both `PoolPolicy` and the
Docker engine's `Config`. `proxyAuditMaxSandboxSize`, declared with them, is the
most one sandbox's audit records may hold of the proxy's database, past which
its requests are refused ([proxy/DESIGN.md](../../proxy/DESIGN.md#client-bound)). Each value is validated when a provider configuration
is read, kept as written, and passed verbatim to the pool container's
`DISCOBOX_PROXY_AUDIT_*` environment. The pool agent copies those variables into
`proxy.env`, which the proxy unit reads (`forwardedEnvironment`). That keeps an unset field (serialized
away, so revisions are unchanged) distinct from an explicit `0` (which drops
that term from the budget, or turns the sandbox bound off).

`SandboxIdleTimeout` is how long a sandbox on the provider's pools runs with
nothing happening in it before it is powered down (ADR 0108, ADR 26-10-16-337).
The pool agent reads it from `DISCOBOX_SANDBOX_IDLE_TIMEOUT` and delivers it in
the sandbox's runtime-config document as `agent.idleTimeout`; whether the
sandbox is idle is the sandbox-agent's decision, and the power-down that
follows is the control plane's. Unset, the sandbox-agent's
default of 30 minutes applies. Like every pool policy field, a change reaches a
pool at its next reconcile; saving the provider instance does not trigger one.

## Box Size

A box may ask for `cpuVcpus` and `memoryBytes` at create, and its pool's are
its default, field by field, except where the pool's size sizes the VM its
boxes share: there an unset box has the whole VM
([ADR 26-11-23-445](../../docs/adr/26-11-23-445-a-box-may-ask-for-a-cpu-and-memory-size-and-its-pools-size-is-the-default.md)).
The sandbox service resolves and stores the size
([sandboxes](../internal/resources/sandboxes/DESIGN.md#box-size)), and
`poolruntime` sends it in the create request's `size`, omitted when the box
has none. The pool agent applies it as sent: a container's Docker limits, or
a machine's size ([pool-agent](../../pool-agent/DESIGN.md#a-boxs-size)).

Which size fields a provider acts on is its `ProviderDefinition.SizeFields`,
declared next to the code that honors it: every `dockerworker` provider
declares CPU and memory (`dockerworker.SizeFields`), since each of its boxes
is a container the pool agent limits; vz, libkrun and wslc also set
`BoxesInPoolVM`, so a box larger than a size its pool sets for the VM is
refused, and the pool's size, which the driver may clamp (vz to the host's
cores), is never copied to a box. A disco-vm provider
declares CPU and memory where disco-vm declares that its driver sizes a
machine, and none where it does not
([discovm](discovm/DESIGN.md#drivers)); with them, on a remote driver,
whose pool has a machine of its own, it declares `poolMachineCpuVcpus` and
`poolMachineMemoryBytes`, that machine's size, which is no box's and waits
for the machine's next create (ADR 26-11-23-445 §8); where one is unset, the
pool's `cpuVcpus`/`memoryBytes` stands in for it (ADR 26-11-29-024 §1). No `dockerworker` provider declares those: its pool
VM is sized by `cpuVcpus`/`memoryBytes`.
The pool and sandbox services refuse any non-zero field the provider does not
declare (`ProviderDefinition.CheckSize`), so a size is never stored only to
be ignored. Nothing is checked against what a pool reports as available
(ADR 0029 §2).

## Local VM Sizing

Every provider that runs one VM per pool on the server's own machine — vz,
libkrun, wslc, which declare `ProviderDefinition.PoolVMOnServerHost` — sizes
it by one rule, `server/providers/vmsize`, from the machine's memory as
`server/internal/hostmemory` reads it. The same package says when that machine
is critically short of memory, which every such pool carries as
`hostMemoryPressure` (see `server/internal/resources/pools/DESIGN.md`):

1. The pool's own size (`Pool.CPUVCPUs`, `Pool.MemoryBytes`), when set.
2. Otherwise the provider instance's `vcpus`/`cpuCount` and `memoryMiB`.
3. Otherwise the host: every logical CPU and half of physical memory.

Each field falls through on its own, so a pool that names only its memory still
takes its vCPUs from the provider or the host. The host default is not a
reservation on any backend: vCPUs are scheduled against the host's own work, and
memory is the hypervisor's to hand back. vz and libkrun guests balloon unused
memory back; a wslc VM's memory is Windows's to manage, and discobox adds no
reclaim of its own there, so the guest's page cache can stay with the VM (owner
decision on #1799); a pool's own size is how a user bounds it. Each backend
clamps the result to what it accepts — Virtualization.framework's reported
range, libkrun's 255 vCPUs and 1024 MiB floor, a 1 vCPU / 1 GiB floor on
wslc, which publishes no range — and clamps rather than refusing, because the
value is rarely one anybody typed for that backend: a host bigger than it
supports, or a pool size set without the backend's floor in mind.

Validation refuses fewer configured provider values than the backend clamps.
It refuses a negative vCPU count or memory size on every backend, more than 255
vCPUs on vz and libkrun, and memory under 512 MiB on vz or under 256 MiB on
libkrun. Any other configured value outside the backend's range is clamped
without an error, so libkrun and wslc raise a configured 512 MiB to 1024 MiB.

The pool's size reaches the driver in `VMSpec`, where it sizes the VM layer;
it is no box's default here, and a box with no size of its own has the whole
VM (see [Box Size](#box-size)). `vmsize.FromPool`
converts it with both
fields rounded up, since the pool's size is fractional vCPUs and exact bytes while a
VM is whole vCPUs and MiB, and a pool asking for 1.5 vCPUs should get 2 rather
than 1. Unset sizing is passed through unset from provider config to
driver — a number filled in at the provider layer would outrank the host default
it only stood in for, which is how every wslc VM once came out at 2 vCPUs and
4 GiB.

A VM cannot be resized in place, so each driver's `EnsureVM` compares the size a
running VM was started with against the resolved size and replaces it when they
differ, through that driver's own stop: vz's ordered guest shutdown, libkrun's
`StopVM` with its disks kept, wslc's session close. `EnsureVM` is the only
lifecycle call an ordinary reconcile makes, so a size that took effect only at
some later restart would be a setting nobody could rely on. Each driver records
the size it started a VM with, which is enough: the VMs of all three belong to
the server process and die with it. Replacing a VM stops the pool's containers;
images and volumes survive on its persistent disks.

## Guest Image Artifacts

`server/providers/guestimage` resolves the boot artifacts a VM driver needs —
kernel, initrd, root filesystem — from an OCI image, with no Docker daemon on
the host (ADR 0062 §5). It fetches through the image store the server hands its
providers (`ServerDefaults.ImageCache`, an `imagecache.Layout`; ADR 0113 §5),
extracts one directory per digest, and accepts a local override directory
instead. A provider never learns the store's layout: it asks for an image for a
platform and reads the blobs back through the store, which verifies them.

The store is also where the CLI staged the guest before starting the server
(on macOS, and on linux/amd64 together with libkrun's patched kernel), so a first pool extracts from
local blobs without a registry request; a guest nothing staged is downloaded
into the store on the way, for the next pool and the next stage to find. For a
digest-pinned reference the extracted directory is checked first, so a machine
that already has its guest asks nothing. A tag is revalidated on every
resolution, and the server's registry keychain authorizes a private one.

It is provider-neutral on purpose, and both VM backends use it. `vz` and
`libkrun` resolve the same published guest image — one build, two architectures
(ADR 0101 §1) — and `libkrun` resolves a second image for the libkrunfw-patched
kernel, which is the one artifact a shared guest cannot carry for it.

Resolution is by platform, and a stated mismatch is refused. Selecting a child
of an index does nothing to a single-architecture manifest, so with one image
name carrying two architectures the image's own config is what gets checked;
the alternative is a VM that starts and panics on its first instruction.

Two properties are load-bearing rather than incidental:

- The extraction cache is content-addressed by manifest digest, so a new guest
  release lands beside the old one and an interrupted extraction is never
  mistaken for a complete one — extraction stages into a temporary directory and
  renames it.
- Only the artifacts a driver names are extracted. The guest image is a release
  artifact, not a tree to search.

A guest built from local sources is booted from the resolver's local build
directory, not the override directory: an override names the artifacts outright
and is never built into. A complete local build wins over the published image,
and the resolver looks for it on every `Resolve` rather than memoizing it, so a
build made under a running server — by a pool, or `task build:vm-guest` — is
what the next pool start boots, and deleting it goes back. Only the override
and the published image are memoized for the life of the process; nothing
changes those under a running server.

`Engine.BuildGuestImage` (`sandbox.PoolRuntime.BuildGuestImage`, reached by
`discobox admin pool build-guest`) produces one: it takes the Dockerfile,
platform, and destination from the driver's `GuestImageBuildSpec`, builds on the
pool's own Docker daemon through the daemon's embedded BuildKit, which it
connects to as development image builds do (`connectBuildKit`), and streams the
final `FROM scratch` stage back to the local build directory. That is what closes the
bootstrap loop — the registry seeds the first VM on a machine, and from then on
a pool VM is the builder for its own successor (ADR 0062 §6, §7).

## macOS (vz) Driver

`server/providers/vz` gives each pool one Virtualization.framework VM. The
framework is part of macOS, so this backend ships no launcher, no hypervisor
library, and no VM image to install: a Mac needs a codesigned `discobox-server`
and a network, and in particular no Docker daemon. See
[vz/DESIGN.md](vz/DESIGN.md).

## Windows (wslc) Driver

`server/providers/wslc` gives each pool one WSL Containers VM, driven through
the WSL COM session manager rather than a CLI (`wslc/internal/wslcsession`).

The component it drives is not part of Windows yet: `wslc` ships in the WSL
**prerelease** channel, so a plain `wsl --update` leaves a machine without it
and reports success. Nothing can ask whether the COM class is registered
without activating it, and activation on a host that lacks it fails with a bare
`REGDB_E_CLASSNOTREG` — so the presence of the `wslc` CLI, installed by the same
package, is what `wslc.EnsureInstalled` checks, and the error it returns names
`wsl --update --pre-release`.

That check is a **startup precondition**, not a per-pool one, because wslc is
the platform default provider on Windows (`sandbox.PlatformDefaultProvider`): a
host without it can run no pool at all, so the server refuses to serve rather
than letting every sandbox create rediscover it one HRESULT at a time.
`providers.EnsurePlatformPrerequisites` is the seam — a no-op on Linux and
macOS, whose backends need nothing installed alongside discobox. A server
with `installDefaultProvider` off does not call it: that setting says the
server drives remote providers, so a wslc pool it keeps or is given later
discovers a missing component at its first create, as the check exists to
prevent.

**Presence is the only thing that refuses a host.** The version is read for the
log and a program that is found but will not run is logged, not refused: the
COM class is what a pool needs, this program only stands in for it, and a
stand-in that invents a failure the real thing would not have is worse than no
check. Not finding it at all is the one condition strong enough to act on.

The server's `wslcCommand` setting (`DISCOBOX_WSLC_COMMAND`, passed as
`FactoryOptions.WSLCCommand`) names the program the check looks for, and skips
the install-directory fallback when it is set. Naming
something that does not exist is how the refusal gets exercised on a host that
does have WSL Containers, which is the only host anyone develops this on; a full
path is how a wslc installed somewhere unexpected is accepted. It must be set
for the server process, and the CLI passes its own environment to a server it
autolaunches — so exporting it is enough, once an already-running server has
been shut down rather than reused.

### A Winsock LSP in the server is explained, not refused at startup

A guest process's stdio comes back from the service as Winsock sockets, and COM
unmarshals them inside `discobox-server.exe`, through that process's Winsock
catalog. A third-party layered service provider there (VPN and proxy tools
install them; WSL exempts only its own executables) can refuse them, and every
guest exec then fails with `HRESULT_FROM_WIN32(WSAEOPNOTSUPP)`. The pool fails
and is retried with the ordinary reconcile backoff; there is no attempt cap.

`hrErr`, which every COM failure goes through, explains that code: it names it,
and reads the catalog (`winsockError`) to name the layered providers and the
fix. The catalog is read only when the error happens. It is not a startup
precondition like `EnsureInstalled`: not every LSP refuses these sockets, and
refusing a host for one that would not is the invented failure the rule above
forbids. Exempting the server is ADR 26-11-24-372's.

### A VM left by a killed server is ended, not waited out

A wslc session is not persistent: its VM ends when the process that created it
does. But not at once when that process is killed rather than closed — and
`task dev` restarts the server with a forced kill (`taskkill /T /F`; Windows has
no signal to send), so every development restart leaves the old VM holding
`discobox-<poolID>` until the service notices the dead process, which takes
seconds to minutes. `CreateSession` refuses a taken name (`0x800700B7`,
`wslcsession.ErrSessionExists`).

The driver sets `wslcsession.Options.ReplaceExisting`: on that collision
`NewSession` opens the session registered under the name
(`WSLCSessionFlagsOpenExisting`), terminates it, and creates its own. The name
is free about 350 ms after a forced kill, and a replacement boots on the same
`storage.vhdx` about two seconds after it (`TestReplaceExistingE2E`). It is
opt-in because the service hands back any session of that name, a live
process's included; the driver can take it because the name is the pool's and
`server.lock` gives one server a data directory.

A collision that survives the takeover — the old VM could not be ended, or the
name was taken again — is retried for five seconds (`newSessionAfterStale`) and
only then reported, with the `hcsdiag list`/`hcsdiag kill` diagnosis for a VM
that has really been abandoned.

### One guest program, streamed in over stdin

The guest gets exactly one program from the host: `discobox-cp-relay`, cross
compiled for Linux, embedded in the server binary (`guestrelay`), and installed
at `/tmp/discobox-cp-relay` each time `EnsureVM` starts a VM. It runs in two modes —
`--socket`, the long-lived multiplexer whose stdio carries the control plane,
and `--dial <target>`, one connection spliced to this process's stdio, which is
how every Docker Engine call reaches the guest's dockerd. Docker stays off the
mux deliberately: image loads and build contexts would head-of-line block the
pool agent behind them.

Installing it is a guest `sh` reading its own stdin (`installGuestBinary`), and
the guest echoes back the SHA-256 of what it received — a short write would
otherwise surface much later as a mux handshake that never completes.

Every short-lived exchange with a guest process goes through `runGuestCommand`,
which bounds it at one minute. A `guestConn`'s deadlines are deliberate no-ops,
and these calls run inside `EnsureVM` while it holds the driver mutex, so a
guest that starts and then wedges would otherwise take the whole driver down for
every pool with no error anywhere. Closing the connection is what returns a read
already parked in `recv`.

A guest that cannot *exec* the relay is the one failure with no natural alarm:
the mux is a separate, still-running process, so the VM keeps reporting healthy
while every new dial fails, and each reconcile would be handed the same broken
session forever. `condemnOnGuestExecFailure` closes the relay when a dial fails
with a `*GuestExecError` carrying a positive guest errno. A VM whose relay has
ended reports stopped from `InspectVM`, and `EnsureVM` replaces it rather than
returning it: an ordinary pool reconcile calls only `EnsureVM`, and reaches
`RepairPool` only when that fails. The
same type with errno `-1` is the service's own failure and condemns nothing:
replacement restarts the VM and stops every sandbox container in the pool, and
keeps images and volumes only when `StorageDir` persists `/var/lib/docker`.

The stock guest also lacks things every other Linux host has, so guest setup
supplies them each time `EnsureVM` starts a VM: the directories the engine bind-mounts
(`prepareGuestDirs`), and a tmpfs at `/dev/shm` (`mountGuestSharedMemory`), which
Docker requires before it will start a container with `--ipc=host` — the pool
console's shape on every backend. The mount is checked first, and failing it is
logged rather than fatal: only the console needs it, and a pool with no console
beats no pool.

### Storage grows to the configured maximum, and never shrinks

With `StorageDir` set, a pool's `/var/lib/docker` is `storage.vhdx` under
`<StorageDir>/<poolID>`, dynamically expanding up to `maxStorageMiB` (default
100 GiB). wslc reads that maximum only when it creates the disk and never grows
the filesystem on it, so on its own a raised setting would reach new pools
only. Each `EnsureVM` therefore does both halves itself (`storageGrowth`):
before boot it raises the VHDX's virtual size through `virtdisk.dll`
(`growStorageDisk`), and after boot it runs `resize2fs` on the guest's
`/var/lib/docker` device, a quick no-op on a filesystem that already fills it.
A lower maximum than the disk's size is ignored rather than shrunk, since
shrinking would risk the pool's images and volumes.

Neither half is fatal: both log and carry on, because a pool on a smaller disk
than configured still works, while one that will not start over a resize does
not.

The host half cannot grow a disk a VM still has attached, and the host half
runs at two moments when one can. A VM a killed server left holding the disk is
ended only by creating the new session (`ReplaceExisting`), after the resize —
in development, every restart. And `Session.Close` returns before wslc has
finished tearing a VM down, so a replacement, a repair, or a provider update
that retires the driver can reach the resize while the closed VM still holds
the disk. Either way the resize fails, the pool keeps its size, and in practice
a raised maximum lands on the next server start after a clean shutdown. This is
accepted rather than reordered or waited out: WSL's own distro resize likewise
refuses an attached disk, and a raised maximum is rare enough to wait for one
clean start. `TestStorageGrowsWhenMaximumIsRaisedE2E` covers the held-disk boot
still starting, the raise once the stopped VM has released the disk, and the
lowered maximum.

Nothing is shared into the VM from Windows: the guest's only program arrives
over stdin, and the session makes exactly one private COM call
(`CreateRootNamespaceProcess`) (docs/adr/0120).

## Placement

Placement is a gate, not a search: `SchedulablePoolForSandbox` verifies the
sandbox's pool is desired present, unrevoked, not `offline`, and agent-reported
ready and schedulable. No capacity is gated (docs/adr/0029). When the gate fails, the provider
kicks the pool reconcile and waits bounded time for the agent to report
schedulable, surfacing a settled pool failure (latest intent attempted and
lost) with its recorded cause instead of a bare capacity error.

## Pool-agent errors

`mapPoolClientError` turns a pool-agent HTTP failure into a `sandbox` contract
error. Status alone is not enough at 409: the agent answers "already exists",
"archived", and "no container" with it, and they call for different responses
— the first says the caller's create is done, the second that nothing will run
until someone unarchives the sandbox, the third that nothing will run until
someone repairs it. The agent therefore stamps the last two with the RFC 7807
`type` in `poolapimodel.ErrorTypeSandboxArchived` and
`poolapimodel.ErrorTypeSandboxNoContainer`, mapped to `sandbox.ErrArchived` and
`sandbox.ErrNoContainer`; that type is the only part of an error body this
package treats as a contract, and title and detail are prose for people.
Collapsing archived into already-exists let the create path — which treats
`ErrAlreadyExists` as success — swallow a create the agent had refused,
settling a sandbox with no container as converged and `ready`.

## Pool-agent client leases

A `poolAgentClient` wraps one `transport.HTTPClientLease`, and the call it is
made for consumes it. The lease carries the transport that makes `https://pool`
mean this pool's agent, so a client built without one dials that name for real
and fails to resolve it. Acquire a client per call — a retry loop included —
and let `poolClient` refuse a spent one rather than degrading to a client that
cannot reach anything.

A create waits for the host it was placed on. Placement trusts the agent's
last-reported `Ready`/`Schedulable`, which outlive its container until the agent
is noticed gone, so a pool whose container is being replaced or restarted is
still handed out. When the lease cannot be acquired, the create marks the pool
for reconcile and polls the driver on the placement wait's budget, ending early
on a settled failure and at `poolAgentWaitCeiling` for recovery, since routine
reconciles stamp progress too. The ceiling ends one attempt, not the create: an
attempt that ends with the host still not answering reports the driver's last
error, `sandbox.ErrPoolNotReachable` for a host that is not there. What the
sandbox reconciler does with it depends on the pool, as below
([sandboxes](../internal/resources/sandboxes/DESIGN.md), ADR 26-12-10-666).
A created
pool whose reconcile or repair fails keeps its runtime and its state, with an
`ErrorMessage` against the generation, and goes on serving, so a create waits
it out on the budget and ceiling rather than settling the box with the pool's
message while the box runs (#1300). A create's wait that runs out on a pool that
has served before (`EverCreated`: re-registering after a server restart, its
agent handed over, its box re-applied) returns `sandbox.PoolComingBack`
around its error, from placement, the host wait, or a create the agent kept
leaving. The sandbox reconciler retries such a create rather than settling it,
up to its own cap (`resources/sandboxes`, #2281). On a pool that never registered
it is retried with no ceiling when its attempt ends as `ErrPoolNotReachable`,
and otherwise settles. Eligible initial bootstrap instead uses durable executor
work evidence as described below. It polls the driver, not the row: the mark is drift, which
bumps no generation, so the row reads converged throughout. Every other
operation does not wait for the host: it retries once, after any reconcile the
pool's pending intent already owes, because proxied traffic must not hang on a
missing host and a remove must not hold a reconcile slot for one.

A create also outlasts a host that leaves while the create is in it
(`createOnPool`). A replacing create removes the old container before it builds
the new one, so an agent replaced under that request leaves the sandbox with no
container and an error that says only that the connection closed. A create the
agent was not there to answer (`poolAgentUnanswered`: refused, reset, or closed
under the request, or refused by an edge in front of the agent with the
server's credential, `sandbox.ErrPoolEdgeRefused` — not a certificate or
address failure, and not a client timeout, under which the agent may still be
building) is sent again once the host is back; after an edge's refusal, on a
lease that carries the credential the server asked for on it
([discovm](discovm/DESIGN.md)). One deadline, `poolAgentWaitCeiling` from the first request lost,
bounds the host wait and the start of every further attempt, never an attempt
in flight: an agent whose channel dropped under the first create is still
running it, and the attempt sent again waits behind it on the sandbox's lock
for as long as a machine takes to boot. Cutting it at the deadline recorded the
create failed while the first finished, leaving a running sandbox with no state
(#2251). Attempts back off to `poolAgentResendMaxInterval`, since most drivers'
acquires cannot see an agent that is not answering yet. A host that is not back
by the deadline is reported as `sandbox.ErrPoolNotReachable` with the lost
request's transport error (`poolAgentLostError`), so the sandbox reconciler
retries the create: under its cap on a pool that has served before, with no
ceiling otherwise. Any answer the agent gives is
still the create's one verdict.

A power instruction (start, stop, restart, suspend, ensure-running) is sent
once. One the agent was not there to answer is reported as
`sandbox.ErrPoolNotReachable`, not as the bare transport error: a server upgrade
replaces every pool's agent just as a person's first start after it arrives,
and that start is the pool not being there, which the attach wait waits out and
a power instruction's caller reports as "try again shortly" (409). It is not
resent here, because every caller would then wait: the power reconciler's wake
start, which must not land after a stop sent while it waited, holding a
reconcile slot; and a restart, which is two steps.

A teardown (archive, remove) the agent was not there to answer is reported the
same way, and is not resent here either: the sandbox reconciler leaves it
unsettled and the engine retries it with backoff. The exception is a remove of
a sandbox with no state, which answers not-found (above), so its delete never
waits on the pool. A libkrun pool's agent is a
VM the server boots again after every restart, and an archive accepted just
before a shutdown has been seen reset there with only "connection reset by
peer" to say why.

These writes to a sandbox, when the agent takes one and does not answer in
time, are reported the same way: a teardown, a remove of a sandbox with no state
included, an update (sentinels, proxy policy, secret environment, a harness
change's reservation), a power instruction, an ensure-running and a
power-down. "pool P did not answer the update of sandbox S within 5m0s"
([ADR 26-11-24-783](../../docs/adr/26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md),
[ADR 26-12-05-248](../../docs/adr/26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)).
A call that can start the sandbox (start, restart, ensure-running) has
`poolAgentStartDeadline` (30 minutes): a machine pool boots under the request
and stops the machine when it ends, with up to 10 minutes of its own for each
boot, after a stop, and boots twice when the placement moved, so
a shorter bound would fail a slow healthy start on every retry. Every other one has `poolAgentCallDeadline` (5
minutes). The create (its own budgets) and the tree import (streamed under its
importing request's context, which holds no slot) are not under either. Each
bounded call waits on a lock of the sandbox's on the agent — a power call or
a harness-change reservation on its power lock, a push of egress, gateways,
sentinels or the secret environment on its proxy-record lock (ADR
26-12-10-861) — and one the agent
(or an edge in front of it) took and never answered would otherwise keep its
reconcile, and a slot of its type, until the server stopped: with a few such
teardowns no box was created, and with four such updates to one pool no
credential reached any box on the server (#2085). A remove with no state is
retried here too, not answered not-found as it is when the agent went away:
this agent took it and may still finish the create it waits behind, which
would leave a box running that nothing deletes. The deadline is told apart by
its context cause, so a reconcile cancelled by its caller stays that, and no
other timeout is read as the pool not answering (`poolAgentUnanswered` still
excludes them, for a create the agent may still be working on). Cutting the
call ends the agent handler's request, which is what abandons its wait for the
lock: every lease transport in this repository closes the agent's connection
when the server's request ends (Docker over TCP, libkrun's unix socket to
vsock, vz's framed vsock, wslc's relay stream), while the discovm edge is
outside it. So the agent does not
rely on it: each bounded call carries the time left on its deadline in
`X-Discobox-Call-Budget-Ms` (`withCallDeadline` marks the context,
`contractClient` sends it, `pkg/callbudget`), and the agent ends the call
itself just before the server would, answering 503 typed
`call-budget-spent`, which the provider reads as its own deadline expiring
(`errAgentBudgetSpent`, `expiredCallError`; when the budget sent was a
shorter caller deadline, the caller's own end, waited for, instead), so a call cut here is never left
queued on the lock to land after its retry
([ADR 26-12-05-248](../../docs/adr/26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md) §3).

A 503 typed `operation-running` is the agent answering that it accepted a
start, restart or ensure-running and goes on with it, though the call's
budget ran out; `behind-operation` is a stop, archive or removal that waited
behind such an operation until its budget ran out, and did nothing.
`mapPoolClientError` reads each before any other 503, as
`sandbox.ErrPoolOperationRunning` (which does not wrap `ErrPoolNotReachable`:
the pool answered, so no wait for a pool to come online runs on it) and
`sandbox.ErrPoolBehindOperation` (which does, so a teardown reads it as not
answered and retries). `expiredCallError` returns the first as it is, never as
the call's deadline expiring. Its sites: a wake keeps its wake and a retry
joins the start or reads its outcome; an explicit start and an action's
ensure-running are retried by the attach wait, which reports "starting on the
pool" and starts no pool-host ceiling; an explicit restart is not sent again,
since a restart never joins; an explicit stop is one attempt and tells the
person a start is still running
([ADR 26-12-12-825](../../docs/adr/26-12-12-825-a-pool-agent-owns-the-power-operations-it-accepts-and-a-retry-joins-the-one-in-flight.md) §3).

A 503 typed `operation-stalled` is the agent answering that it lost sight of
a power operation and does not know how it ended. `mapPoolClientError` reads
it before any other 503, as `sandbox.ErrPoolOperationStalled` with the
agent's account, and it does not wrap `ErrPoolNotReachable`: the pool
answered, so nothing that waits for a pool to come back runs on it, and the
sandbox paths record or retry it as a stall
([ADR 26-12-12-853](../../docs/adr/26-12-12-853-a-power-operation-fails-on-silence-not-elapsed-time-and-an-unknown-outcome-is-stalled-not-failed.md) §3).

Only a driver whose acquire can see the pool container can refuse it. The
local driver inspects the container for its port anyway, and refuses one that
is not running or whose healthcheck is still starting
(`dockerworker.PoolAgentUnreachable`); that reason is the error when the wait
runs out. A host the acquire cannot find at all is refused the same way:
`dockerworker.Engine.AcquirePoolAgentClient` (and its channel lease,
`AcquirePoolAgentChannelClient`) turns a driver's
`sandbox.ErrNotFound` (no VM, the pool container removed for a replacement)
into `sandbox.ErrPoolNotReachable`, as discovm does for a pool with no machine,
and libkrun refuses a running VM that has not bound its agent's socket yet. A
missing host is the pool reconciler's to bring back, never the sandbox having
no runtime (#893). The refusal wraps `sandbox.ErrPoolNotReachable`, so the operations
that do not wait here still let their caller wait: the action wait
([sandboxes](../internal/resources/sandboxes/DESIGN.md#an-action-waits))
treats it as "not yet". Once their host is up, the VM drivers
return a lease without touching the container, so on those backends a create landing on a container
being replaced still fails on its first call to the agent.

The engine reports the same condition from the other direction. A drift
re-check of an existing container whose healthcheck has not passed yet
(`ensurePoolContainer`) reports `sandbox.ErrPoolNotReachable` rather than a
plain readiness failure, because a failed reconcile of a pool with sandboxes
assigned repairs it — removing and recreating that container, and restarting
the healthcheck whatever is waiting on the pool is waiting for. The pool
reconciler requeues on it instead
([pools](../internal/resources/pools/DESIGN.md)).

That is also why a failed acquire marks the pool at most once per
`poolReconcileMarkInterval`. The mark exists to notice a host nobody else has
noticed, and a caller polling this acquire — the attach wait, twice a second —
would otherwise queue a reconcile per pass, each one re-running the host's
drift checks and re-stamping the progress that the caller's own stall budget
reads as movement.

The control-plane channel is dialed on a lease of its own
(`AcquirePoolAgentChannelClient`), which the local driver refuses only for a
container that is not running (`dockerworker.PoolContainerNotRunning`): an
agent reached over the channel answers its healthcheck only once the channel
is open, so a channel that waited for the check opened only after the check
had failed, and every new pool container was repaired just as its agent came
up (#2265). Every other call keeps the lease that waits.

Legacy placement and recovery waits allow two minutes without progress,
including time for a post-restart heartbeat. Advancing display progress renews
that silence budget within the recovery ceiling. Eligible initial bootstrap
instead consumes authoritative executor evidence and fixed operation deadlines;
display progress never renews that allowance.
Expiry reports "timed out waiting for the pool agent to become ready" with the
pool ID; settled runtime failures retain their concrete cause. A previous-run
failure is not terminal during startup: its `ReconciledAt` must be at least the
pool's `HealthCheckStartedAt` before it may end the wait.

### Create compatibility

Every create first opens `createprotocol` on the driver's ordinary lease,
under the bounded pool wait. Legacy discovery 404, startup 503 and unknown
revisions schedule pool reconciliation and wait without sending a create
body. Authentication failures and malformed discovery fail immediately. The
resulting inner HTTP lease stays on that WebSocket and cannot reconnect. Its
logical URL is HTTP even when the outer driver reaches an HTTPS edge.
Bootstrap and reads retain ordinary transport leases.

`CheckCreateCompatibility` is a single probe for an explicit start awaiting
an upgrade: it releases proof immediately and reports a typed pool protocol
transition. It grants no authority to the reconciler's later create, which
probes independently. See ADR 26-11-05-143.

## Pool outbound delivery

`VMSpec.Outbound` carries the server-resolved schemes, bypasses and CA bytes.
The required driver `PoolOutbound` returns container-reachable routing and the
boot revision actually applied. Provider code does not read ambient proxy
variables. The shared `poolruntime.BoxPlacement` stages revisioned private
material, installs additional trust before any package step, and supplies the
resolved environment on provisioning execs independently of container creation.
`DISCOBOX_PROXY_ENVIRONMENT=managed` suppresses enclosing runc injection;
provisioning rejects unexpected proxy/trust injection at the actual exec boundary.

Local Docker resolves a bootstrap's logical enclosing-forwarder endpoint through
the published dynamic Docker bridge. libkrun and vz expose two per-pool private
VSOCK byte relays, one to each configured upstream; they carry no configuration
or command protocol. The relay dials the URL the driver renders: plain `vsock`
on libkrun, `vsock+yamux` on vz, whose every connection is framed (see
`vz/DESIGN.md`). The engine imports the server's embedded static guest helper
as a temporary Docker image, starts a privileged command container, and copies
the helper, private settings and install script through Docker. Host commands
run through that container, as they do in the host console. No registry fetch,
agent, or outbound service is required on the guest beforehand.

A direct boot configuration — no proxy and no additional trust — has nothing to
install, so the engine skips the host step. Otherwise the relay goes under the
engine's host state root (`<HostStateRoot>/host-outbound`, `/var/lib/discobox`
on vz and libkrun), the one directory every backend guarantees executable; the
install log, result markers, overlays and private settings stay boot-local in
`/run/discobox-host-outbound`, which may be `noexec`.
The install runs under guest systemd so it survives restarting Docker. It creates
boot-local trust overlays over the shared read-only root, starts loopback and
Docker-bridge byte relays, installs proxy/trust settings and restarts Docker
before any development build or pool image fetch. The engine reads the result
through Docker copy and removes the temporary command container. The helper
image contains no secrets and is reused. The embedded helper also serves WSL's
existing control-plane channel (`guestrelay`); development can bootstrap before
any bundles are built. The published VM image and its protocol remain unchanged.
Changing boot material on a running VM reports restart required and keeps its
applied material. No dockerd is required on the server.
Hosted machines reject host-local upstreams without a relay.
Operator-owned Docker daemons remain responsible for their own registry proxy
and trust; container settings cannot configure that earlier hop.

WSL Containers currently has no pre-daemon delivery surface in its session API;
non-direct/additional-trust configuration is refused before session creation,
with a capability diagnostic. It must not claim that container environment
configured its daemon.

Outbound rotation on Docker pools restarts the agent and proxy first, waits for
the agent to render the new builder environment, then drains the mediator
before restarting BuildKit and its registry. The mediator resumes only after
those consumers have returned; sandbox workloads, disks and build caches stay.

## Initial pool bootstrap execution

Before initial readiness, the reconciler's context carries an attempt-fenced
executor reporter. Image transfer/extraction reports advance independent
high-water counters per identified operation; display phase holds never do.
`ProvisionBox` records a fixed deadline before dispatch and reuses it across
worker restarts, bounded by its existing fifteen-minute apply limit. Completion
starts the fixed first-registration allowance exactly once.

Placement and compatible-client acquisition consume `BootstrapWait` facts
from the primary. Initial bootstrap has a two-minute silence budget, replaced
by a fixed deadline during bounded apply. Recovery and incompatible-protocol
transitions retain the five-minute ceiling; unanswered dispatched creates
retain their separate resend budget. Legacy rows have no new entitlement.
Unsupported stages without executor evidence use the silence budget.
