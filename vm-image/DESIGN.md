# Pool VM Guest Image Design

One guest for every VM backend, and the kernel one backend cannot take from it.

This directory implements ADR 0062 §3, §4, §6 and ADR 0101. It is not a Go
module and is imported by nothing — its one Go binary, `discobox-vsock-guest`,
is compiled from `pool-agent` sources inside the build. What it produces are
boot artifacts, published to a registry on their own release lines and pulled
by `server/providers/guestimage`.

## What is here

| Path | Publishes | Release line | Booted by |
| --- | --- | --- | --- |
| `Dockerfile` | `vmlinux` (arm64 only), `initrd.img`, `root.ext4`, `packages.txt` | `vm/v*` → `discobox-vm`, `linux/arm64` + `linux/amd64` | `vz` (arm64), `libkrun` (amd64) |
| `kernel/Dockerfile` | `vmlinux`, `kernel.config` | `vm-kernel/v*` → `discobox-vm-kernel`, `linux/amd64` | `libkrun` |

Two builds, two workflows (`.github/workflows/vm-image.yml`, `vm-kernel.yml`).
The split is not bookkeeping: the kernel build compiles Linux, so a guest change
must not trigger it, and `vm-image.yml` excludes `vm-image/kernel/**` from its
paths for exactly that reason.

Publishing is tag-driven only: `vm:publish` / `vm:publish-kernel` push to
`ghcr.io` and report the digest to pin. The scheduled runs — weekly for the
guest, monthly for the kernel — build and verify but never publish. apt reads
resolute's live pockets, so a scheduled build installs today's updates and
proves what a release would ship; security fixes reach the guest with the next
release, no bump needed. The artifact's `packages.txt` records what it was
built from.

The server pins digests (`guestimage.DefaultVMImage` for the guest, libkrun's
`DefaultKernelImage` for the kernel), so the three lines — product, guest,
kernel — move independently in both directions.

Independently, but never behind: the product release refuses a tag whose pin
predates this directory (`release:check-vm-pins`,
`internal/cmd/discobox-vm-pins`). It follows each pinned digest to the
`vm/v*` or `vm-kernel/v*` tag that published it, and fails when that build's
inputs changed between the tag's commit and the release's: for the guest,
`vm-image/` but `kernel/`, plus `pkg/vsock`, the vsock guest it compiles in and
the apt setup every Ubuntu stage runs (`scripts/ubuntu-apt`); for the kernel,
`kernel/` and that apt setup. Notes and tests are not inputs. A pin no tag
published fails too. The owner can release anyway with a
`Release-Stale-VM-Pin: <reason>` trailer in the tag's annotation, which the
release notes record — a path diff cannot tell a comment-only change from a
real one.

`REVIEW.md` beside this file carries the pitfalls — the rules whose violation
is a guest that boots and then fails somewhere else.

## The scope rule

If something is not required to bring `dockerd` and the two VSOCK helpers up, it
does not belong here: no sandbox tooling, no language toolchains, no agents.
Everything the product does happens in containers on the daemon this image
boots.

That is what keeps the image small enough to ship from a registry on a machine's
first pool start, static enough to version on its own line, and small enough to
audit. The same rule applies to hardware: the guest's entire surface is virtio,
so the build deletes the driver classes Ubuntu ships for the rest of the world
and builds the initrd from a list rather than `MODULES=most`.

## Why one image

Two backends boot this, and nothing in it says so. The guest never learns which
hypervisor it woke up on, and the two places that could have told it are
deliberately answered the same way for both:

- **Networking is DHCP.** passt and Virtualization.framework's NAT attachment
  both serve it. The addressing a libkrun guest gets is still fixed and still
  the launcher's to choose — it is passed to passt as `--address`, `--gateway`,
  `--dns` — but the guest asks for a lease rather than restating it
  (ADR 0101 §2). The one thing the two hosts genuinely differ on is what the
  NIC is called: virtio-pci is `enp0s*`, libkrun's virtio-mmio NIC has no
  topology to name itself from and stays `eth0`, so the unit matches both.
  `vm:verify` asserts both, because an image that got either wrong would boot on
  exactly one backend and fail on the other as a guest that comes up and answers
  nothing.
- **`network-online.target` has to mean something.** `systemd-networkd-wait-online`
  is enabled, not masked, and that is deliberate: it is the only thing that
  gives that target a meaning under networkd, and `docker.service` orders itself
  after it. Masked, the target is reached vacuously and `dockerd` can start
  before the lease lands, with no resolver and no route, failing its first
  registry pull — on both backends, since both take their address from DHCP.
  `vm:verify` asserts the unit is unmasked and linked into
  `network-online.target.wants`. The drop-in narrows the wait to `--any` with a
  timeout, because `docker0` and the per-sandbox bridges are networkd-managed
  too and only exist once `dockerd` is already running, so waiting for every
  link would deadlock against the service waiting on it.
- **Docker keeps images in containerd's store.** `daemon.json` turns on
  `containerd-snapshotter`, as current Docker does by default and as a
  sandbox's nested Docker does. An image ID is then the index digest a sandbox
  is pinned by, whichever way the image arrived: pulled, loaded from the image
  cache, or copied from a developer's daemon by the development image sync,
  which the classic store would give a config digest and no registry digest.
  A pool whose guest moves from the classic store loses sight of everything
  that store held: its images, pulled again as its sandboxes need them, and
  its containers, the pool agent's and every sandbox's. Each sandbox is
  rebuilt on its pinned image the next time it starts, as a repair rebuilds
  one; its data, caches and sources are binds from the pool's state, not
  Docker's, and are kept, while what was installed outside them is gone. The
  classic store's data does not stay on the data disk: no daemon API, image
  reaper or cache clear can see it, so the guest removes it itself. On the
  first boot that finds it, `discobox-mount-storage` renames it aside before
  `dockerd` starts (that script says what marks it and what goes), and
  `discobox-remove-classic-store.service` deletes it in the background, so a
  large store costs no boot time. containerd's store also keeps
  each layer's compressed blob beside its unpacked snapshot, so the same
  images take more of the data disk than they did.
- **The host share is `nofail`.** `vz` attaches `/Users` over virtiofs; libkrun
  attaches nothing. A guest whose host shares nothing comes up with an empty
  `/Users` rather than dropping to an emergency shell. It also prints
  `FAILED Failed to mount /Users` on the way, on every libkrun boot: that line
  is expected, and it is the only failed unit this image tolerates — everything
  else that would fail on one backend is masked or conditioned, because the
  serial console is the one diagnostic a guest that never came up leaves behind.

**The guest trims both pool disks.** Each is a sparse file on the host, and a
block the guest frees is returned to the host only when the guest discards it.
Neither is mounted with online `discard`, which would make every delete pay for
it at journal commit. Instead `discobox-trim-storage.timer` runs `fstrim` on
both mounts 5 minutes after boot and every 15 minutes after that, so a removed
box's or image's space is back on the host within minutes. A repeat is cheap,
because ext4 skips the block groups that freed nothing since the last trim.
Whether the host file shrinks is the hypervisor's to decide: libkrun's
virtio-blk advertises discard and punches the hole in its raw file. The script
names the two mounts, never the disks: it trims each on whatever device the
mount table says is mounted there, so the disk order stays
`discobox-mount-storage`'s alone, and it trims nothing at a path with no mount,
where `fstrim` would trim the root. A disk that advertises no discard (a
`DISC-MAX` of 0) is logged to the journal and skipped, and one that refuses the
request is passed over, so the unit stays quiet on a backend that cannot take
it, rather than failing.
Nothing here depends on a purge being seen: the pool agent, in its container,
is not the guest's to trim from.

The clock timer is the same shape of tolerance: every 30 seconds it steps the
guest clock from a host-backed RTC, and its service is conditioned on that RTC
existing, so where there is none it never runs.

## Ubuntu resolute, and its kernel

The guest is Ubuntu 26.04 LTS (resolute), on the repository's one Ubuntu pin
(see [Ubuntu](../DESIGN.md#ubuntu), ADR 26-11-16-365). `vz` boots the kernel
that comes with that root, `linux-image-virtual` from `resolute-updates` (a 7.x
kernel; Debian trixie's 6.12 was the guest of #1101's hard lockup). No apt pin
mixes releases; the kernel moves with the pocket, so a guest release takes the
newest one, and `packages.txt` names it. Ubuntu's default initramfs generator
is dracut; the guest installs initramfs-tools, whose module list builds the
initrd.

What the guest needs of that kernel is checked on every build. Assembly fails
on a kernel built without the soft and hard lockup detectors, which leave
with `/boot`. That proves a detector is built, not that it runs: Ubuntu's
arm64 kernel builds the perf hard-lockup detector, which runs only on a guest
with a PMU to take an NMI from, and whether vz gives the guest one is
unverified (ADR 26-11-16-365's amendment). Only the guest's boot log on a Mac
shows it (see [vz's REVIEW.md](../server/providers/vz/REVIEW.md)). `vm:verify` fails on an artifact whose kernel lost a module the
guest loads on demand: Docker's netfilter (nftables, conntrack, `nft_compat`)
and bridge, overlay, the VSOCK transport, and the virtio disk and NIC.

Docker is Docker CE from Docker's resolute suite, the sandbox base's daemon at
the sandbox base's pinned version (see [Ubuntu](../DESIGN.md#ubuntu)), without
its CLI, which nothing in the guest runs. A distribution's `docker.io` is not
an option: Debian's 28.5.2 build refused every archive copy into a container
whose bind crosses the `/var/run` link, and a pool's box is placed by one
(#1164).

## Why the kernel is not one of them

libkrun boots a kernel directly through libkrunfw's patched entry paths, so no
distribution kernel boots under it. `vz` is stock virtio and takes Ubuntu's,
which is why ADR 0062 §8 declined to build one at all.

`kernel/` is therefore a separate artifact with a separate release line, not a
stage of the guest build. Its build stage follows the Ubuntu pin, so a bump of the pin
rewrites `kernel/Dockerfile` and rebuilds it (`vm-kernel.yml` builds; it
publishes only on its own tag), though the kernel it builds does not change. The inputs move on unrelated clocks — this changes
when libkrunfw or upstream Linux does, the guest when Ubuntu or Docker does —
and folding them together would make every guest rebuild compile a kernel and
every kernel bump republish a userland (ADR 0101 §3).

It builds libkrunfw's patched Linux from a checksum-pinned libkrunfw commit and
kernel tarball, with resolute's toolchain: only the build stage follows the
Ubuntu pin, never the kernel. `configure-kernel` then builds in what libkrunfw's
compact nftables-only baseline leaves out and the guest needs — Docker's
`x_tables` / `iptables-nft` compatibility, `PACKET` for the DHCP client,
macvlan, ipvlan, VXLAN and 802.1Q — and turns off the one baseline setting the
guest cannot live with, `BASE_SMALL`, which caps `pid_max` at 32768 for the
whole pool VM (boots it at a few thousand) and fails `systemd-sysctl` on
the distribution's `50-pid-max.conf`. It fails the build if `olddefconfig` drops any
required setting or keeps `BASE_SMALL`. The output is an ELF `vmlinux`, which
libkrun loads with no initramfs, plus the `kernel.config` it was built from, so
what booted can be read back off the artifact.

Before configuring, it applies Discobox's own patches in `kernel/patches` on top
of libkrunfw's. libkrun has no power-off device and the kernel has no ACPI, so a
stock x86 poweroff halts the guest ("Power off not available: System halted
instead") and the VM runs on until the host kills it. libkrun ends the VM when
the guest resets its CPU through the i8042 (`reboot=k`, its default command
line), which is how libkrunfw's own init leaves. The patch registers a power-off
handler that does that reset, so a guest that powers off ends its VM at once,
whoever asked: the lifecycle service or a `poweroff` inside the guest. It lives
in the kernel, not in the guest image, because only libkrun needs it, and the
guest image must not know which backend booted it.

The guest build still installs `linux-image-virtual` on both architectures, so it
has no per-backend branch in it. Assembly publishes `vmlinux` only where it can
produce an uncompressed image a hypervisor will load, which today is arm64;
libkrun asks the resolver for `root.ext4` alone and never extracts the rest.

## Assembly

`assemble-guest-image` runs *inside* the build. `mkfs.ext4 -d` populates an
image file with no loop device and no privileges, which is what lets the same
Dockerfile be built by CI, by a Linux developer, and by BuildKit inside a
running pool VM (ADR 0062 §6, §7). There is no host-side `fakeroot`, `qemu-img`,
or loop mount to be missing on a machine with no Docker daemon of its own.

It lifts the kernel and initrd out of `/boot` into artifacts of their own — on
arm64, unwrapping an EFI stub's `.linux` section and an EFI zboot image
(Ubuntu's arm64 kernel is both, around a zstd-compressed `Image`), then
detecting whether what is left is already a raw `Image` or which compression
to undo — so the root filesystem never carries them twice. It writes `packages.txt`, every package in the root with
its version, beside them.

It also supplies the three files a container runtime provides and a VM does not
— `/etc/hostname`, `/etc/hosts`, and a `/etc/resolv.conf` that is not the
builder's — and sizes the root filesystem to its contents, because every byte of
slack is a byte pulled over the network on a machine's first pool start.

## Working on it

```
task build:vm-guest     # build and stage where this host's provider finds it
task build:vm-kernel    # libkrun's kernel, Linux only
```

Both stage into the provider's local build directory, which resolution prefers
over the published image when it is complete. `build:vm-guest` builds
`linux/arm64` into `vz`'s directory on macOS and the host's architecture into
libkrun's on Linux. Building one is the whole act of adopting it; deleting the
directory is the whole act of going back. Resolution is memoized per server
process, though, so a server that has already resolved a guest boots the new
build only after it restarts.

A host with no Docker daemon of its own builds the guest on a pool's instead:
`discobox admin pool build-guest` builds this Dockerfile on the pool VM's Docker
through the driver's `GuestImageBuildSpec`, exports the artifacts into the same
local directory, and drops the resolver's memo (ADR 0062 §7). `vz` and libkrun
both support it; the kernel is not buildable this way. See
[`server/providers/vz/DESIGN.md`](../server/providers/vz/DESIGN.md) and
[`server/providers/libkrun/DESIGN.md`](../server/providers/libkrun/DESIGN.md).

`task vm:build` / `vm:verify` are what CI runs, into `build/vm`, and
`vm:build-kernel` / `vm:verify-kernel` into `build/vm-kernel`. Verification is
not optional politeness: a guest that publishes a kernel the hypervisor cannot
load, or a root filesystem that will not mount, fails as a blank console with
nothing to read. `vm:verify` checks the kernel format per architecture, the root
label, the hostname, and the network properties above; `vm:verify-kernel`
checks the ELF header, the required config settings, that `BASE_SMALL` is
off, and that the power-off handler from `kernel/patches` is in `vmlinux`.

## Compatibility surface

The guest is released separately from the server, so what passes between them is
a contract:

- the VSOCK port map — 3001 control plane (guest → host), 3002 pool agent, 3003
  lifecycle, 3004 Docker;
- the VSOCK framing — with `discobox.vsock=yamux` on the kernel command line,
  `discobox-vsock-guest` carries each connection on 3003 and 3004 as one yamux
  stream, whose window is the guest's only flow control on vz (ADR
  26-11-17-182); without it, plain. The image never chooses: the host that
  boots it does;
- the storage layout — `/dev/vda` root read-only, `/dev/vdb` data at
  `/var/lib/discobox` (Docker's and containerd's state bind-mounted from it),
  `/dev/vdc` cache at `/var/lib/discobox/cache`. The host creates both writable
  disks empty and sparse; the guest formats them on first boot, grows each
  filesystem to its device, and trims both (below);
- the `discobox-users` virtiofs tag and the path it mounts at;
- `discobox-vsock-guest`, built here from `pool-agent` sources.

Keeping it narrow is what makes independent versioning safe. A change to any of
it is a coordinated release: the guest ships first, then the pin moves.
