//go:build darwin

package hostmemory

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

func totalBytes() (uint64, bool) {
	// hw.memsize is the machine's physical memory. There is no portable Go way
	// to ask, and shelling out to sysctl(8) to learn a constant would be worse.
	memory, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, false
	}
	return memory, true
}

func read() (Verdict, bool) {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return Verdict{}, false
	}
	return judgeDarwin(level, swapUsedBytes()), true
}

// swapUsedBytes is vm.swapusage's xsw_usage.xsu_used: struct xsw_usage
// begins with xsu_total, xsu_avail and xsu_used, each a 64-bit count in the
// machine's byte order, which is little-endian on every Mac Go builds for.
// Zero where it cannot be read, which the reason then leaves out.
func swapUsedBytes() uint64 {
	raw, err := unix.SysctlRaw("vm.swapusage")
	if err != nil || len(raw) < 24 {
		return 0
	}
	return binary.LittleEndian.Uint64(raw[16:24])
}
