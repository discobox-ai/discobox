# Linux libkrun pools

The [driver](driver.go) owns a microVM per pool. The shared
[Docker engine](../DESIGN.md#provider-layers) manages containers inside it.
On Linux amd64 the host supplies KVM, passt and a libkrun build with block
and network support. See [installation](../../../README.md#libkrun-on-linux).

## Process boundary

Entering libkrun consumes the calling process. The [launcher](launcher.go)
re-executes the server binary in a private mode before normal server startup.
Only the child loads the native library. The same boundary lets a disposable
probe check dependencies without booting a guest or exposing the server to
native initialization faults.

The launcher watches a pipe whose writer belongs to the server. EOF
covers server death between fork and arming the parent-death signal.
A surviving launcher could keep the pool's writable disks open.

A versioned [manifest](internal/krunvm/config.go) carries the boot configuration.
Remove stale VM-owned sockets before launch. Their return depends on guest
device activation and can lag native setup. Heartbeats and console activity
distinguish a slow boot from an inactive launcher. Socket availability alone
cannot prove that Docker or the agent is ready.

## Transport boundary

Explicit VSOCK mappings bridge guest services to private Unix sockets and
guest-initiated connections to host services. Keep implicit host networking
through TSI disabled. Each VM uses its own passt process for outbound
traffic and DHCP. Reuse the agent transport across leases within a VM and
discard it when the VM stops.

## Guest artifact boundary

The [shared guest](../../../vm-image/DESIGN.md) supplies a read-only
`root.ext4`. The kernel comes from the separate libkrunfw build. Attach
root, data and cache in the order the guest mounts them. Stop preserves the
writable disks so repair can boot the same pool again.
