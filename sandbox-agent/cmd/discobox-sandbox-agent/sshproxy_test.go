package main

import (
	"net"
	"testing"
)

// A host of the sandbox's own is dialed directly, not through the pool, so
// no hint to ask for a key the pool would use is printed for it.
func TestSSHProxyDialsTheSandboxsOwnHostsDirectly(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	for _, host := range []string{"localhost", "127.0.0.1"} {
		conn, viaPool, err := dialSSHProxy(t.Context(), host, port)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		_ = conn.Close()
		if viaPool {
			t.Fatalf("%s went through the pool", host)
		}
	}
}
