# Guest image review

- Check cold boot on both hypervisors. Keep networkd wait-online enabled
  explicitly and verify the unit and its target link with `go tool task vm:verify`.
  A working systemd preset can conceal a missing enable step.
- Check new devices against the driver's attachment order, kernel driver
  pruning and the explicit initrd module list. Root, data and cache must
  remain `vda`, `vdb`, `vdc`. Check the separate amd64 kernel with
  `go tool task vm:verify-kernel` and test that guest poweroff exits
  the libkrun launcher.
- Boot with an existing data disk. A store migration must preserve live
  containerd entries in shared Docker directories such as `containers/`
  and `buildkit/`. Check cleanup against the pinned Docker version.
- Exercise wake with a stale clock and boot without an RTC or host share.
  Keep the guest independent of hypervisor names.
- Track new build inputs in both workflow path filters for the affected
  artifacts and the [pin check](../internal/cmd/discobox-vm-pins/main.go).
  Include bind mounts as well as copied files. Check [Ubuntu pins](../DESIGN.md#ubuntu)
  when changing the base or apt setup.
