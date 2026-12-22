# macOS vz Provider Design

This package implements ADR 0062. It is a `dockerworker.Driver`: the shared
engine still owns the pool-agent container and every Docker mechanic, while this
package owns one Virtualization.framework VM per pool and the connection leases
into it.

## The invariant

A Mac needs a codesigned `discobox-server` binary and network reachability to
the registry. Nothing else — in particular, no Docker daemon on the host, and no
VM image, hypervisor library, or launcher to install.

Everything is ordered off that:

1. `guestimage` fetches the guest image by digest through the server's image
   store and extracts its boot artifacts. A CLI that launched the server has
   staged it there already (ADR 0113), so on a first run this is local work.
2. The VM boots and its Docker daemon comes up.
3. The sandbox base image reaches that daemon. A release pulls its pinned
   image from the registry; in development, build-mode (`DevelopmentImageSync`)
   builds it, and the agent, pool, platform and harness bundles, on the
   daemon's own BuildKit, from the local checkout; the server saves each bundle
   and serves it to pools (ADR 26-10-16-423 §13).
4. The engine starts the pool's container and makes it a pool's box (ADR
   26-10-24-953 §2; see [providers](../DESIGN.md#pool-bundle)).

For the guest, the registry is load-bearing only for a machine's first fetch of
each pinned digest — made by the CLI before the server starts, when a CLI
launched it — and not at all once a locally built guest exists.

## Process boundary

There is none. Virtualization.framework is part of macOS and is used in
process through `Code-Hex/vz`, so unlike libkrun there is no launcher process,
no runtime lock, and no recorded process identity.

In process also means the framework shares the server's descriptor table.
`VZVirtioSocketConnection` owns its descriptor and closes it when the object is
destroyed, so the binding duplicates it and never closes the original. Upstream
`Code-Hex/vz` closes it, which lets the framework's own close land on whatever
reused the number — a connection the Unix listener just accepted, ending
`Serve` with `accept unix …: bad file descriptor`. The binding is therefore the
`discobox-ai/vz` fork, pinned by a `replace` in `server/go.mod`, and
`task test:vz-stress` is the reproduction: a Unix listener probed on fresh
connections while a real guest churns VSOCK.

A machine also outlives the server's last reference to it. The binding hands
the framework's state observer a cgo handle and deletes it when the
`*vz.VirtualMachine` is finalized, but the observer goes only when the
framework frees the native machine, which it does not while that machine is
running, stopping or hung. A state change after the finalizer panics the whole
server. So `vzvm` keeps every machine it has started reachable until the
framework reports it Stopped or Error, whatever `Close` or a failed `Start`
did, and logs one that has not settled 30s after `Close`. A machine that never
settles is held for the life of the process: one leaked hung VM is cheaper
than a crash that takes every pool down. The hold stands whatever the binding
does with the handle: a machine that can still change state is the server's
to keep.

`internal/vzvm` is the whole cgo/darwin surface, isolated exactly as
`wslc/internal/wslcsession` is, so the driver, its configuration, and its tests
compile and run on every platform. The bindings are built `darwin && cgo` —
`Code-Hex/vz` is an entirely cgo package, so a darwin build with cgo off has no
framework to call — and the stub covers `!darwin || !cgo`. Every stub entry
point that can fail returns `ErrUnsupported` wrapped with which build it is
(`Running` reports false, `Close` succeeds): off macOS the framework does not
exist, on macOS the binary was built `CGO_ENABLED=0`. That second build still
registers the provider, since `platform_darwin.go` is selected by GOOS alone,
so it fails at `NewDriver`'s `Supported` check — on first use, with the fix
named, rather than at init or silently.

A VM is an in-process object, so **the VM dies with the server** — a property,
not a policy. There is nothing to re-adopt after a restart. `StopVM` and
`DeleteVM` differ only in whether the disks survive: `StopVM` is what repair
uses, `DeleteVM` is reserved for an authorized pool deletion.

Codesigning is part of the build, not of packaging: creating a VM requires
`com.apple.security.virtualization`, and that entitlement exists only on a
signed binary. `task sign` re-signs after every build and is wired into
`build:server`, `release:binary`, and the watchnbuild dev loop. `go run` cannot
start a server that runs pools.

`discobox-server` is the only binary signed (`vz.entitlements`). The CLI runs
the server as a separate program it downloads (ADR 0099), so the server is the
process that creates the VM. The signature lives inside the Mach-O and the
release digest is taken after signing, so a staged server — verified against
that digest — arrives signed.

## Transport boundary

Every byte of Discobox control traffic is VSOCK, in both directions, and macOS
opens no TCP listener:

| Port | Direction | Purpose |
| --- | --- | --- |
| 3001 | guest → host | control plane; the driver accepts on a host-side listener and pushes into `carrierhub` |
| 3002 | host → guest | pool-agent API |
| 3003 | host → guest | orderly shutdown, before a hard stop |
| 3004 | host → guest | the guest's Docker socket |
| 3005, 3006 | guest → host | the pool's outbound HTTP and HTTPS proxy relays |

The numbering matches the libkrun guest, so one `discobox-vsock-guest` serves
both backends.

The pool-agent port (3002) is reached through one keep-alive HTTP client per
VM, owned by the VM rather than by a lease (`dockerworker.NewPoolAgentClient`):
every connection to it is a new VSOCK connection into the guest, and every
pool-agent call takes its own lease, so a per-lease client dialed the guest for
each proxied request and each poll of an attached console (#1335). A lease's
release leaves the client alone; stopping or replacing the VM drops its
connections, idle and in flight, and the VM that replaces it gets a client of
its own.

A guest that panics reboots inside the same VM, and nothing promises the host
side of the old boot's connections ends with it: on a Mac, requests sent just
after a panic waited past a 60s timeout (#1335; that run could not tell a kept
connection from a stalled dial). The first sign the host gets is the rebooting
guest refusing a new dial to the agent port, so the client drops every
connection it holds then, in flight included, and a request still waiting on
the old boot fails instead of waiting for its caller to give up. A dial the
rebooting guest neither completes nor refuses ends by its own bound, below.
That client is the only one that notices: the framing (below) has no liveness
of its own, and a failed write does not end a framed connection, so every
other connection into the old boot (3003, 3004, the accepted relays) lasts
until its reads end or the VM is stopped or replaced, as an unframed one would
(`pkg/vsock/REVIEW.md`).

**Every connection is framed** (ADR 26-11-17-182). Virtualization.framework
serves every VSOCK connection of a VM from one serial queue, delivering guest
data into the host with a blocking write: a host that stops reading any one
connection stops the queue, and the guest's CPU 0 with it, until the guest
panics. So each connection carries one yamux stream (`pkg/vsock`'s framing)
with a fixed 256 KiB window. A stalled reader blocks the guest's write on its
own stream, and the session under it keeps reading the socket.

- `vzvm.Connect` returns a framed connection whose session reads from the
  moment it exists; `vzvm.Listen` runs its own accept loop, so a connection is
  read before any consumer accepts it, and the loop never waits on a consumer,
  even to report an error: a connection the framework has handed over is a
  socket nobody reads until its session starts, and a guest write that
  overflows its 8 KiB blocks the queue.
- The guest frames its side because the host says so: the pool agent and the
  outbound relay by the `vsock+yamux` URLs the driver renders, and
  `discobox-vsock-guest` by `discobox.vsock=yamux` on the kernel command line.
- A guest that does not frame is refused, connection by connection, with a log
  line naming it: `Listen` logs a connection that opens no framed stream, and
  `Connect` one whose first reply is not a frame. There is no unframed
  fallback, which would be the stall.

A connection's `CloseWrite` is its framed stream's half-close (`pkg/vsock`;
ADR 26-11-18-067): the peer reads EOF after everything
written before it, and this side keeps reading until the peer ends its own, as
over TCP. The outbound relay ports need it, since they carry a sandbox's own
TCP and its clients half-close; a splice probing for the method finds it on
every vz connection, as it does on libkrun's plain VSOCK.

A host → guest dial ends with its context, with the VM, or after 30 s,
whichever comes first (`vzvm.(*VM).Connect`). The framework cannot cancel a
connect and may never complete one to a guest that has stopped answering, so a
dial that waited on the framework alone would outlive a replaced VM and hold
its HTTP handler with it (#1336). The bound is in `Connect` because the
dialers are `http.Transport` dialers, and a Transport dials with a context
detached from the request that wanted the connection: on the pool-agent
client, which lives as long as the VM, a request giving up would otherwise
leave its dial waiting until the VM closed. A connection that completes after
its dial has ended is closed in the binding.

VSOCK connect and listen failures in `NSPOSIXErrorDomain` expose the native
errno through a Go `net.OpError`, preserving the framework error and the VM
name and port. Callers can recognize a refused or reset connection with
`errors.Is` and use the same recovery path as other transports. Other NSError
domains retain their own meaning and are not translated to POSIX errors.

A dial ended by `Connect`'s bound while its caller's context is still live is
reported the same way, as a `net.OpError` with `Op` `dial` that does not
report a timeout: it is a dial that failed, not the caller's deadline passing.
Callers that wait out an unreachable guest and resend, such as the pool
runtime's create (`poolruntime.poolAgentUnanswered`), take it for what it is,
a request the agent never saw. A caller's own
cancel or deadline comes back unchanged, and a dial ended by its VM closing
says so.

The IP network exists only for the guest's own outbound traffic. It is the
framework's NAT attachment, which also serves DHCP and DNS; the guest takes its
address from the lease. Bridged networking is not used: it needs the
`com.apple.vm.networking` entitlement, which Apple grants by request, and it
would put pool guests on the user's LAN.

## Host filesystem boundary

The guest sees exactly one host directory: `/Users`, exported as a read-only
virtiofs share tagged `discobox-users` and mounted in the guest at `/Users` —
the same absolute path it has on the Mac.

No source delivery reads the share. Every source is delivered by a client into
the pool's cache of Git, and the pool agent serves a sandbox its namespace of
that cache
([ADR 26-10-10-545](../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)):
nothing clones from, or serves, a path on the Mac. The share, the engine's host
mount of it at `/host/Users`, and the guest's mount point are still made.

Read-only is the whole of the write policy: nothing in a pool or a sandbox may
write to files on the Mac. The host enforces it — the guest's `ro` in
`vm-image/fstab` is a second statement of the same thing, not the one that
counts.

The share stops at the pool. The guest and the pool-agent container see all of
`/Users`; a sandbox sees none of it — nothing is bound into a sandbox. Widening
the share therefore widens what the pool agent can read, not what a sandbox
can.

## Clock

The guest steps its clock to the host's every 30s (`vm-image`'s
`discobox-timesync.timer`), reading `/sys/class/rtc/rtc0/since_epoch` —
Virtualization.framework's PL031 RTC is the host's clock, live, so this needs
no NTP server and no network. The VZ driver also observes macOS's system wake
notification through IOKit and immediately steps each running VM's clock by
executing `date` in its privileged pool-agent container over Docker's VSOCK
connection. That connection has no time-bounded token, so it works even when
the pool-agent API rejects control-plane tokens because of clock skew. The
guest timer remains the fallback when wake notification or Docker exec fails.

It is not optional bookkeeping. Linux reads the RTC once at boot, and nothing
tells the guest that the Mac suspended, so a laptop that sleeps wakes a guest
believing no time passed. Every credential in the system is time-bounded: the
agent's assertions carry a five-minute lifetime, and the control plane's scoped
tokens are parsed with `NewParserForValidNow`. A guest hours behind the host
therefore mints tokens the control plane reads as long expired *and* rejects
control-plane tokens as not yet valid — both surfacing as bare 401s, in both
directions at once.

Two mechanics are load-bearing. `hwclock --hctosys` cannot do this: it waits for
an RTC update interrupt that PL031 never raises, times out, and exits without
setting anything. And the step has no upper bound — it skips only drift of 2s
or less, as jitter — because NTP daemons refuse a large offset without operator
intervention, which is precisely backwards here, since the offset is large
exactly because the Mac slept.

## Guest artifact boundary

Three artifacts, resolved by `server/providers/guestimage`: an uncompressed
kernel (`vmlinux`), an initrd (`initrd.img`, declared optional so a guest with
virtio built in still boots), and a read-only raw ext4 root (`root.ext4`).
Disks are attached in a fixed order the guest depends on — root, data, cache
become `/dev/vda`, `/dev/vdb`, `/dev/vdc` — each cached, with fsync
synchronization, as Lima, UTM and vfkit attach theirs. The framework's default
(automatic caching, full synchronization) corrupts ext4 on Apple silicon. A
guest flush still reaches the disk as an `fsync` of the image file.

The kernel command line carries `panic=`, so a panicked guest reboots. The
framework reboots it inside the same VM, on the same disks: the VM stays
running, the guest boots again, and its pool agent re-registers, with nothing
from the driver. Without it the kernel halts in place and the VM reports running
with nothing inside. libkrun needs no equivalent — its default command line
already carries `panic=-1`. vz's also carries `nmi_watchdog=panic`: the guest
kernel detects a hard lockup but only warns, leaving the VM running and wedged,
and this makes it a panic, so a reboot. Debian's arm64 kernel detected one with
the buddy detector; Ubuntu's, the guest's now, builds the perf detector, which
runs only where the guest has a PMU to take an NMI from (see REVIEW.md). It is on vz's command
line rather than a sysctl in the shared guest image because libkrun's kernel,
the image's other one, has no lockup detector, and it holds from boot.
`watchdog_thresh=30` goes with it. It was set for the buddy detector, which
read a vCPU the Mac descheduled for 1.2 thresholds as locked: at the default
10 that is a load spike, at 30 it is 36 s or more, while a real lockup never
ends. It stays for whichever detector runs, since a threshold past a load
spike is what keeps the reset for a real lockup. On a guest kernel with only
the perf detector and a vz guest with no PMU, no hard-lockup detector runs
and neither setting does anything; that is unverified for Ubuntu's kernel
(ADR 26-11-16-365's amendment). Soft lockups
and RCU stalls stay warnings for the same reason. A guest that is running but
broken without panicking is the engine's to catch, by its Docker daemon not
answering a repair.

Sizing comes from the host, not from constants: every vCPU, half the memory
(`vmsize.Host`, the rule every local VM provider shares, clamped by
`vzvm.Clamp` to the range Virtualization.framework reports), a 100 GiB data
disk, and a 50 GiB cache disk. A pool's own size or the provider's
`vcpus`/`memoryMiB` narrows the vCPUs and memory, and a running VM whose size
no longer matches is replaced (`server/providers/DESIGN.md`, Local VM Sizing).
None of it is a reservation — vCPUs are shared with macOS by the scheduler, the
guest has a memory balloon, and both disks are sparse, costing what the guest
has written and not yet trimmed. The guest trims both every 15 minutes
(`vm-image/DESIGN.md`); `data.raw` and `cache.raw` shrink only as far as
Virtualization.framework's disk attachment turns those discards into holes.

Disk sizes are therefore ceilings a pool can be given more of. `ensureDisks`
grows an existing image when the configured size is raised and never shrinks
one, and the guest runs `resize2fs` on each mount so the filesystem follows.

The root is shared read-only by every pool on the host. Each pool owns
`data.raw` and `cache.raw`, created sparse and formatted by the guest on first
boot. Only raw images exist here: Virtualization.framework has no QCOW2 path.

Everything lives under the XDG data home (`~/Library/Application
Support/discobox/vz`): `guest/` holds the artifacts extracted from each digest,
`guest/local/` is where a local guest build lands (`guestImageLocalDir`), and
`pools/<poolID>/` holds `data.raw`, `cache.raw`, and `console.log`.
`guestImageDir` bypasses resolution and boots a directory as-is, failing rather
than falling back.

The guest itself is not vz's. `vm-image/` builds one image for every VM
backend, and `vz` boots its `linux/arm64` variant while libkrun boots the
`linux/amd64` one (ADR 0101 §1); `vm-image/DESIGN.md` is where its scope rule,
its assembly, and its compatibility surface are described. Nothing in it names
either backend, and the one difference that could have — how the guest gets an
address — is answered the same way for both, because passt serves DHCP as
Virtualization.framework's NAT attachment does.

What is vz's is which artifacts it asks the resolver for and how it attaches
them, above.

## Progress and pool logs

`EnsureVM` resolves the guest outside the driver lock and reports
`PoolPhaseFetchingVMImage` — once up front, then restated with byte counts while
a pull moves bytes, never held. `PoolLogs` tails `console.log`, the serial
console the VM appends to across every boot, so a guest that never reached
Docker still leaves a record. The rules shared with other drivers are in
[`../DESIGN.md`](../DESIGN.md).

## Guest build loop

A Mac has no Docker daemon, so the only builder that can produce a guest image
is the one inside a pool VM — a VM booted from the guest image being replaced.
The engine's `BuildGuestImage` closes that loop (ADR 0062 §7) from the driver's
`GuestImageBuildSpec` — `vm-image/Dockerfile`, `linux/<host GOARCH>`, and the
resolver's local directory: the running guest builds its successor on its own
BuildKit, the artifacts come back over the same Docker transport as a `local`
export, and they land in `GuestImageLocalDir`, which the resolver already
prefers over the published image. An instance configured with `guestImageDir`
has no local directory to adopt into, so it reports
`ErrGuestImageBuildUnsupported`.

Three things make it work rather than merely run:

- **It needs the pool's Docker, not its agent.** The build is reached through
  the driver, like the console and the host log, so it answers on a pool whose
  agent never started — which is the pool a broken guest image produces, and
  therefore the only pool anybody would be trying to rebuild a guest from.
- **The artifacts are staged and swapped.** A pool may be booting from that
  directory at this moment; a build writing into it directly would replace a
  kernel underneath a VM reading it. A build that exports nothing is refused
  rather than published, because an incomplete local build is one the resolver
  skips in silence.
- **Publishing is adopting.** The resolver looks for a local build on every
  pool start (see `server/providers/DESIGN.md`, Guest Image Artifacts), so the
  next start boots the new guest with nothing to notify.

A running VM keeps the artifacts it started with, so adopting a new guest means
restarting the pool's host. `discobox admin pool build-guest --restart` does it
once the build lands: the engine calls `StopVM`, the disks survive, and the
pool's reconcile boots the new guest. It is opt-in because it stops everything
running on the pool.

## Release boundary

The guest image is built and released on its own line
(`.github/workflows/vm-image.yml`, tags `vm/v*`), not with the discobox release.
`DefaultGuestImage` is `guestimage.DefaultVMImage`, and the pin lives there
rather than here because the image is shared: one publish has to be one edit, or
a backend quietly keeps booting the release before last. Its inputs change when
Ubuntu, the kernel, or Docker changes rather than when Discobox does, so tying
the two would make a guest fix require a product release and a product release
imply a new guest.

It publishes as `discobox-vm`. The name carries no backend because the artifacts
are not vz's to own — libkrun boots the same image on amd64 — and it is not
called a pool image because that means the image a pool's container runs, the
sandbox base image (`dockerworker.DefaultSandboxBaseImage`), which runs on the
guest this boots.

The compatibility surface between the two lines is narrow by construction — the
VSOCK port map, the VSOCK framing (`vsock+yamux`, and `discobox.vsock=yamux` on
the kernel command line for the image's own services), the storage layout, the
`discobox-users` share tag and where the guest mounts it, and
`discobox-vsock-guest`, which is built from `pool-agent` sources into the guest
image. Keeping it narrow is what makes independent
versioning safe; a change to it is a coordinated release.

In development neither line is what runs: `task build:vm-guest` (or
`discobox admin pool build-guest`, on a Mac with no daemon) builds the guest
from the checkout and the local build wins over both. That is the intended way
to work on `vm-image/`, and to run a guest-side change without cutting a release
for it.

The share is the one place that ordering is not symmetric. A guest whose host
attaches nothing comes up with an empty `/Users` (`nofail`), but a server that
declares the host mount against a guest with no `/Users` at all cannot start a
pool container: Docker will not bind a source the daemon does not have. So a
change to a share ships guest first — a `vm/v*` tag and a re-pinned
`guestimage.DefaultVMImage` — and the provider's host mount lands with or after
it.
