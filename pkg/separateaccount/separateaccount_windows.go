package separateaccount

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procWTSQuerySessionInformationW = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// The WTS_INFO_CLASS values and the handles WTSQuerySessionInformationW takes
// for "this machine" and "this process's session".
const (
	wtsUserName             = 5
	wtsDomainName           = 7
	wtsCurrentServerHandle  = 0
	wtsCurrentSessionHandle = 0xFFFFFFFF
)

// current reads this process's token and the user signed in to its session.
// The session user comes from Remote Desktop Services, which an elevated
// process under Administrator protection still reports as the signed-in user,
// and which needs no rights to ask. Whatever cannot be read is left empty,
// for check to judge.
func current() identity {
	token := windows.GetCurrentProcessToken()
	id := identity{elevated: token.IsElevated()}
	if !id.elevated {
		return id
	}
	if user, err := token.GetTokenUser(); err == nil {
		id.processSID = user.User.Sid.String()
		id.processName = accountName(user.User.Sid)
	}
	name := sessionString(wtsUserName)
	if name == "" {
		return id
	}
	id.sessionName = name
	if domain := sessionString(wtsDomainName); domain != "" {
		id.sessionName = domain + `\` + name
	}
	if sid, _, _, err := windows.LookupSID("", id.sessionName); err == nil {
		id.sessionSID = sid.String()
	}
	return id
}

// accountName is DOMAIN\name for sid, as Remote Desktop Services names a
// session's user, or "" when it names no account Windows can find.
func accountName(sid *windows.SID) string {
	account, domain, _, err := sid.LookupAccount("")
	if err != nil {
		return ""
	}
	if domain == "" {
		return account
	}
	return domain + `\` + account
}

// sessionString is one string of this process's session, or "" when it
// cannot be read.
func sessionString(class uint32) string {
	var buffer *uint16
	var size uint32
	ok, _, _ := procWTSQuerySessionInformationW.Call(
		wtsCurrentServerHandle,
		wtsCurrentSessionHandle,
		uintptr(class),
		uintptr(unsafe.Pointer(&buffer)),
		uintptr(unsafe.Pointer(&size)),
	)
	if ok == 0 || buffer == nil {
		return ""
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buffer)))
	return windows.UTF16PtrToString(buffer)
}
