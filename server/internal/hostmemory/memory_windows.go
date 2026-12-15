//go:build windows

package hostmemory

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// memoryStatusEx mirrors MEMORYSTATUSEX. x/sys/windows has no wrapper for
// GlobalMemoryStatusEx, and it is the documented way to read installed physical
// memory, and what is free of it, as the OS reports them.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memoryStatus() (memoryStatusEx, bool) {
	status := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if ok, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status))); ok == 0 {
		return memoryStatusEx{}, false
	}
	return status, true
}

func totalBytes() (uint64, bool) {
	status, ok := memoryStatus()
	if !ok {
		return 0, false
	}
	return status.TotalPhys, true
}

// read takes TotalPageFile and AvailPageFile for what they are: the commit
// limit and the commit still available, physical memory and page files
// together.
func read() (Verdict, bool) {
	status, ok := memoryStatus()
	if !ok {
		return Verdict{}, false
	}
	return judgeWindows(status.AvailPhys, status.TotalPhys, status.AvailPageFile, status.TotalPageFile)
}
