package endpoint

import (
	"net"

	"golang.org/x/sys/windows"
)

// peerPID asks a named pipe's server end for its client's process. go-winio's
// pipe connection gives its handle out through Fd; nothing else this server
// accepts on Windows (TCP, iroh) has a client process to ask for.
func peerPID(conn net.Conn) (int, bool) {
	pipe, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(pipe.Fd()), &pid); err != nil || pid == 0 {
		return 0, false
	}
	return int(pid), true
}
