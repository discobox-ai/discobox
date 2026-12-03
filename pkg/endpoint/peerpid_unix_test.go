//go:build linux || darwin

package endpoint

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// A server reads its local client's process off the unix socket, to log who
// asked it to shut down.
func TestPeerPIDNamesTheUnixSocketClient(t *testing.T) {
	dir, err := os.MkdirTemp("", "dbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(dir, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := new(net.Dialer).DialContext(t.Context(), "unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()

	if pid, ok := PeerPID(accepted); !ok || pid != os.Getpid() {
		t.Fatalf("PeerPID() = %d, %v; want %d, true", pid, ok, os.Getpid())
	}
}

func TestPeerPIDDoesNotKnowATCPClient(t *testing.T) {
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := new(net.Dialer).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()

	if pid, ok := PeerPID(accepted); ok {
		t.Fatalf("PeerPID() = %d, true; want false for TCP", pid)
	}
}
