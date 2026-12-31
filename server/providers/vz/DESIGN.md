# macOS Virtualization.framework pools

The codesigned server runs one VM per pool in process. Docker runs in
the guest. The [shared engine](../DESIGN.md#provider-layers) reaches
it through driver leases. Building or operating a pool on a Mac must
remain possible without a host Docker daemon.

## Process boundary

[The native binding](internal/vzvm/vm_darwin.go) shares the server's
descriptor table. Virtualization.framework owns the original VSOCK
descriptor. Closing it from Go can cause a later native close to hit an
unrelated listener that reused its number. The binding duplicates the
descriptor for Go.

The framework can deliver state callbacks after a Go caller abandons
startup or shutdown. Keep started machines reachable until a terminal
native state releases the observer safely. A guest reboot can also leave
the same native machine running. Invalidate guest connections across boots.

## Transport boundary

A stalled host reader on a raw VSOCK stream can block the device queue
shared by the whole VM. Frame both directions and signal the choice on
both sides through `vsock+yamux` URLs or the guest kernel command line.
A dial has its own timeout because an HTTP transport can detach it from
the initiating request.

## Host filesystem boundary

The optional read-only `/Users` share uses the same absolute path in host
and guest. Keep virtiofs exports and Docker mounts derived from the same
list. Source delivery uses its own protocol. An added mount needs a
[guest](../../../vm-image/DESIGN.md) with the mount point already present
on its immutable root.

## Guest artifact boundary

The guest image supplies the kernel, initrd and shared read-only root.
Each pool keeps its own data and cache disks. The driver requests orderly
shutdown before hard stop. Server wake triggers guest clock correction
because a suspended VM can resume outside the validity window of its tokens.
