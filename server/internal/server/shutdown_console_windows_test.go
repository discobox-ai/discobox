package server

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestConsoleEventNameNamesEachEvent(t *testing.T) {
	for event, want := range map[uint32]string{
		windows.CTRL_C_EVENT:        "Ctrl+C in the server's console",
		windows.CTRL_BREAK_EVENT:    "Ctrl+Break in the server's console",
		windows.CTRL_CLOSE_EVENT:    "the server's console was closed",
		windows.CTRL_LOGOFF_EVENT:   "the user logged off",
		windows.CTRL_SHUTDOWN_EVENT: "Windows is shutting down",
		99:                          "",
	} {
		if got := consoleEventName(event); got != want {
			t.Errorf("consoleEventName(%d) = %q, want %q", event, got, want)
		}
	}
}
