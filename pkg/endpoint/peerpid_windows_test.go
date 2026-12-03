package endpoint

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// The server reads its local client's process off the named pipe, through the
// handle go-winio's accepted connection gives out. A go-winio that stopped
// giving it out would log every Windows shutdown request as from an
// unidentified client, so this holds it to the method peerPID asks for.
func TestPeerPIDNamesTheNamedPipeClient(t *testing.T) {
	pipe := fmt.Sprintf(`\\.\pipe\discobox-peerpid-%d-%d`, os.Getpid(), time.Now().UnixNano())
	listener, err := winio.ListenPipe(pipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- err
			return
		}
		defer conn.Close()
		if pid, ok := PeerPID(conn); !ok || pid != os.Getpid() {
			accepted <- fmt.Errorf("PeerPID() = %d, %v; want %d, true", pid, ok, os.Getpid())
			return
		}
		accepted <- nil
	}()
	client, err := winio.DialPipeContext(t.Context(), pipe)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
}
