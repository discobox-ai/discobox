package bridge

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// A client direction that ends in an error, not an EOF (a reset, or Close
// closing the client's side while the far side was still being dialed),
// closes the far side outright: the client is known to be gone, so splice
// does not wait on a far side that stays silent.
func TestSpliceClosesTheFarSideWhenTheClientDirectionFails(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	silent := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		silent <- conn
	}()
	var dialer net.Dialer
	remote, err := dialer.DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	farSide := <-silent
	t.Cleanup(func() { _ = farSide.Close() })
	local, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })

	done := make(chan struct{})
	go func() {
		splice(local, remote, func() error { return errors.New("client reset") })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("splice held a silent far side after the client's direction failed")
	}
	_ = farSide.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(farSide); err != nil {
		t.Fatalf("the far side read %v; want the bridge's close as an EOF", err)
	}
}
