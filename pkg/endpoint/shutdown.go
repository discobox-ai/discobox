package endpoint

import "net"

// ShutdownReasonHeader is the header a client asking a server to shut down
// (POST /shutdown) says why in, in words, for the server to log. A server
// that stops with exit 0 leaves nothing else behind to tell a user's
// "admin server shutdown" from a newer CLI replacing it or a second server
// taking its data directory over (#1792).
const ShutdownReasonHeader = "X-Discobox-Shutdown-Reason"

// PeerPID returns the process ID of the client at the other end of conn,
// when its transport knows it: a unix socket's peer credentials, or a named
// pipe's client process. It is false for every other connection (TCP, iroh)
// and wherever the platform cannot say.
func PeerPID(conn net.Conn) (int, bool) {
	return peerPID(conn)
}
