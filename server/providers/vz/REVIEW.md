# macOS VM review

For the macOS tests below, point `GUEST` at the directory containing
the arm64 `vmlinux`, `initrd.img` and `root.ext4`.

- Preserve the server's [entitlements](vz.entitlements) and signing step.
  Check ownership of native descriptors and pending callbacks on every
  error exit. Use `go tool task test:vz-teardown GUEST=build/vm` for lifetime changes.
- Keep every VM service on framed VSOCK. Check stalled readers, real
  half-close and canceled dials in [vzvm](internal/vzvm). The binding can
  leave a blocked accept after listener close, so avoid per-request
  listeners. Exercise `go tool task test:vz-stress GUEST=build/vm` on a real guest.
- A guest panic can reboot inside a running VM. Test reconnect with the
  native machine still alive and stale connections in the client pool.
- Keep root read-only and writable attachments cached with fsync forwarding.
  Exercise stop, repair, growth and deletion separately in [driver tests](driver_test.go).
  Validate pool IDs before building disk paths.
- Enforce read-only host shares on the host. Test a missing share and
  coordinate new mount points with the [guest release](../../../vm-image/REVIEW.md).
