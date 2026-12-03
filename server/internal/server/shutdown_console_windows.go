package server

import (
	"sync/atomic"

	"golang.org/x/sys/windows"
)

// watchConsoleEvents registers a console control handler of the server's own,
// so the shutdown line can name the event Go folds into SIGINT or SIGTERM.
// Windows calls the most recently registered handler first, and the Go
// runtime registered its own at startup, so this one sees each event before
// Go does. It only records it: returning FALSE passes the event on to Go's
// handler, which raises the signal as it always has.
func watchConsoleEvents() func() string {
	var last atomic.Uint32
	var seen atomic.Bool
	handler := windows.NewCallback(func(event uint32) uintptr {
		last.Store(event)
		seen.Store(true)
		return 0
	})
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler")
	if ok, _, _ := proc.Call(handler, 1); ok == 0 {
		return func() string { return "" }
	}
	return func() string {
		if !seen.Load() {
			return ""
		}
		return consoleEventName(last.Load())
	}
}

func consoleEventName(event uint32) string {
	switch event {
	case windows.CTRL_C_EVENT:
		return "Ctrl+C in the server's console"
	case windows.CTRL_BREAK_EVENT:
		return "Ctrl+Break in the server's console"
	case windows.CTRL_CLOSE_EVENT:
		return "the server's console was closed"
	case windows.CTRL_LOGOFF_EVENT:
		return "the user logged off"
	case windows.CTRL_SHUTDOWN_EVENT:
		return "Windows is shutting down"
	}
	return ""
}
