//go:build linux

package hostmemory

import (
	"os"

	"golang.org/x/sys/unix"
)

func totalBytes() (uint64, bool) {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0, false
	}
	// Totalram is counted in units of Unit bytes, which is 1 on most machines
	// and larger on hosts whose memory would overflow the field otherwise.
	//nolint:unconvert // Totalram is uint64 on 64-bit Linux but uint32 on 32-bit.
	return uint64(info.Totalram) * uint64(info.Unit), true
}

func read() (Verdict, bool) {
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return Verdict{}, false
	}
	// Absent on a kernel built without PSI, or with it off (psi=0), and then
	// available memory alone is read.
	psi, _ := os.ReadFile("/proc/pressure/memory")
	return judgeLinux(meminfo, psi)
}
