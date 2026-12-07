package tarlinks

import (
	"os"

	"golang.org/x/sys/windows"
)

func linkedInode(file *os.File, _ os.FileInfo) (inode, bool) {
	if file == nil {
		return inode{}, false
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil || info.NumberOfLinks < 2 {
		return inode{}, false
	}
	return inode{device: uint64(info.VolumeSerialNumber), number: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, true
}
