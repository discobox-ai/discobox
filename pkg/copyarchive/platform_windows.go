package copyarchive

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func readFlags() int     { return os.O_RDONLY }
func metadataFlags() int { return os.O_RDONLY }

var reopenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

func setTimes(f *os.File, a, m time.Time) error {
	defer runtime.KeepAlive(f)
	for _, stamp := range []time.Time{a, m} {
		if stamp.Nanosecond()%100 != 0 {
			return fmt.Errorf("windows cannot preserve sub-100ns timestamps")
		}
		if !time.Unix(0, stamp.UnixNano()).Equal(stamp) {
			return fmt.Errorf("timestamp is outside the supported preservation range")
		}
	}

	// Reopen the pinned object with attribute-write access, never by pathname.
	// ReOpenFile rejects directory handles, so reopen those through an empty
	// object name relative to the directory handle itself.
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var handle windows.Handle
	if info.IsDir() {
		name := &windows.NTUnicodeString{}
		attrs := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(f.Fd()), ObjectName: name}
		attrs.Length = uint32(unsafe.Sizeof(*attrs))
		err = windows.NtCreateFile(&handle, windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, attrs, &windows.IO_STATUS_BLOCK{}, nil, 0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
			windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
		if err != nil {
			return os.NewSyscallError("NtCreateFile", err)
		}
	} else {
		value, _, callErr := reopenFile.Call(f.Fd(), windows.FILE_WRITE_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
		handle = windows.Handle(value)
		if handle == windows.InvalidHandle {
			return os.NewSyscallError("ReOpenFile", callErr)
		}
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	at, mt := windows.NsecToFiletime(a.UnixNano()), windows.NsecToFiletime(m.UnixNano())
	return windows.SetFileTime(handle, nil, &at, &mt)
}

func accessTime(info fs.FileInfo) time.Time {
	v, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return info.ModTime()
	}
	return time.Unix(0, v.LastAccessTime.Nanoseconds())
}

func specialSource(info fs.FileInfo) bool {
	if info.Mode()&fs.ModeSymlink != 0 {
		return false
	}
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return (ok && attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0) ||
		(!info.IsDir() && !info.Mode().IsRegular())
}

func platformLinkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}

func sourceLinkKind(info fs.FileInfo) string {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return ""
	}
	if attrs.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return "directory"
	}
	return "file"
}

func relativeObject(parent *os.File, name string) (*windows.OBJECT_ATTRIBUTES, error) {
	relative, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := &windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(parent.Fd()), ObjectName: relative}
	attrs.Length = uint32(unsafe.Sizeof(*attrs))
	return attrs, nil
}

func windowsLinkError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// Root.Symlink inspects the target to decide whether to make a directory
// link. Use a rooted reparse point with the kind carried by the archive.
func makeSymlink(root *os.Root, target, name, kind string) error {
	if kind != "directory" && kind != "file" {
		return windows.ERROR_NOT_SUPPORTED
	}
	return withSymlinkPrivilege(func() error {
		return createRootedSymlink(root, target, name, kind == "directory")
	})
}

func createRootedSymlink(root *os.Root, target, name string, directory bool) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	attrs, err := relativeObject(dir, name)
	if err != nil {
		return err
	}
	var handle windows.Handle
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_OPEN_FOR_BACKUP_INTENT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if directory {
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	if err := windows.NtCreateFile(&handle, windows.SYNCHRONIZE|windows.FILE_WRITE_ATTRIBUTES|windows.DELETE, attrs, &windows.IO_STATUS_BLOCK{}, nil, windows.FILE_ATTRIBUTE_NORMAL, 0, windows.FILE_CREATE, options, 0, 0); err != nil {
		return windowsLinkError(err)
	}
	defer windows.CloseHandle(handle)
	target = filepath.FromSlash(target)
	units := utf16.Encode([]rune(target))
	const namesOffset = 20
	buffer := make([]byte, namesOffset+2*len(units))
	binary.LittleEndian.PutUint32(buffer, windows.IO_REPARSE_TAG_SYMLINK)
	binary.LittleEndian.PutUint16(buffer[4:], uint16(len(buffer)-8))
	binary.LittleEndian.PutUint16(buffer[10:], uint16(len(units)*2))
	binary.LittleEndian.PutUint16(buffer[14:], uint16(len(units)*2))
	if !filepath.IsAbs(target) {
		binary.LittleEndian.PutUint32(buffer[16:], 1) // SYMLINK_FLAG_RELATIVE
	}
	for i, unit := range units {
		binary.LittleEndian.PutUint16(buffer[namesOffset+i*2:], unit)
	}
	var returned uint32
	if err := windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &buffer[0], uint32(len(buffer)), nil, 0, &returned, nil); err != nil {
		const fileDispositionInformation = 13
		deleteFile := byte(1)
		_ = windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, &deleteFile, 1, fileDispositionInformation)
		return err
	}
	return nil
}

// Windows can grant a symlink privilege without enabling it by default.
// Enable it on this thread's impersonation token for just the reparse write.
func withSymlinkPrivilege(write func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		return write()
	}
	defer func() { _ = windows.RevertToSelf() }()
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, false, &token); err != nil {
		return write()
	}
	defer func() { _ = token.Close() }()
	privilege := windows.Tokenprivileges{PrivilegeCount: 1}
	privilege.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	name, err := windows.UTF16PtrFromString("SeCreateSymbolicLinkPrivilege")
	if err != nil {
		return err
	}
	if err := windows.LookupPrivilegeValue(nil, name, &privilege.Privileges[0].Luid); err == nil {
		_ = windows.AdjustTokenPrivileges(token, false, &privilege, 0, nil, nil)
	}
	return write()
}

func makeHardlink(source *os.Root, oldName string, destination *os.Root, newName string) error {
	from, err := source.Open(".")
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := destination.Open(".")
	if err != nil {
		return err
	}
	defer to.Close()
	attrs, err := relativeObject(from, oldName)
	if err != nil {
		return err
	}
	var file windows.Handle
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const options = windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT
	if err := windows.NtCreateFile(&file, windows.SYNCHRONIZE|windows.FILE_WRITE_ATTRIBUTES, attrs, &windows.IO_STATUS_BLOCK{}, nil, 0, share, windows.FILE_OPEN, options, 0, 0); err != nil {
		return windowsLinkError(err)
	}
	defer windows.CloseHandle(file)
	// FILE_LINK_INFORMATION holds a filename relative to the pinned handle.
	info := struct {
		ReplaceIfExists byte
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [128]uint16
	}{RootDirectory: windows.Handle(to.Fd())}
	name := utf16.Encode([]rune(newName))
	info.FileNameLength = uint32(copy(info.FileName[:], name) * 2)
	const fileLinkInformation = 11
	return windowsLinkError(windows.NtSetInformationFile(file, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), fileLinkInformation))
}
