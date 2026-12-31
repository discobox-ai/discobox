# Pool VM guest image

[libkrun](../server/providers/libkrun/DESIGN.md) and
[vz](../server/providers/vz/DESIGN.md) share a Linux guest. The image
boots Docker and the VSOCK services needed to reach and stop the VM.
The pool agent and sandbox tools are delivered separately as containers
and bundles. Keeping those releases independent lets a service update
leave the guest alone.

## Boot contract

- Both hypervisors supply DHCP. Docker's first pull depends on a working
  route and resolver. Keep network readiness meaningful during boot.
- The root disk is shared read-only. [Storage setup](discobox-mount-storage)
  formats blank disks and mounts persistent data on `vdb` and disposable
  cache on `vdc`. Docker and containerd state must survive together.
- [fstab](fstab) tolerates a missing read-only `/Users` share. A host
  without that device can still boot the same guest.
- [Clock correction](discobox-sync-clock) uses the host-backed RTC where
  present. After host sleep the guest can be too far behind for ordinary
  clock slewing to restore token validity promptly.

## Assembly and publication

[Assembly](assemble-guest-image) runs inside the [image build](Dockerfile)
using `mkfs.ext4 -d`. It works without host loop devices, including when
BuildKit runs inside a pool VM. Both architectures publish `root.ext4`,
an initrd and a package inventory. Only the arm64 guest includes `vmlinux`.
On amd64, libkrun loads a separately published [patched kernel](kernel/Dockerfile).

The [guest](../.github/workflows/vm-image.yml) and
[kernel](../.github/workflows/vm-kernel.yml) have separate tag lines,
`vm/v*` and `vm-kernel/v*`. A scheduled build checks current inputs.
Shipping a change requires publishing the affected artifact and moving
the consuming digest. The [pin check](../internal/cmd/discobox-vm-pins)
compares the tagged build inputs with the product release.
