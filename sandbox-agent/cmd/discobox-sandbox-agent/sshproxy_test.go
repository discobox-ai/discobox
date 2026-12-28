package main

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"golang.org/x/net/proxy"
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

// The hint says nothing where a key may be used: one the pool holds, or a raw
// key on a passthrough host, the only hosts the pool gives a raw key's routes
// on. Elsewhere it names the request and, when the box holds raw keys, that a
// raw key works only on a passthrough host it is routed to.
func TestSSHIdentityHintNamesARawKeyOnlyWhereItCannotWork(t *testing.T) {
	route := func(host string) []secretroute.Grant {
		return []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{host}, SSH: &secretroute.SSH{}}}}}}
	}
	now := time.Now()
	if got := sshIdentityHint(route("git.example"), nil, "git.example", 22, now); got != "" {
		t.Fatalf("pool key: hint = %q, want none", got)
	}
	if got := sshIdentityHint(nil, [][]secretroute.Grant{route("pass.example")}, "pass.example", 22, now); got != "" {
		t.Fatalf("raw key on its passthrough host: hint = %q, want none", got)
	}
	got := sshIdentityHint(nil, nil, "git.example", 22, now)
	if !strings.Contains(got, "holds no SSH key for git.example:22") || !strings.Contains(got, "--hosts git.example") || strings.Contains(got, "raw") {
		t.Fatalf("no key: hint = %q", got)
	}
	// A raw key whose route the pool gave on no passthrough host.
	got = sshIdentityHint(route("other.example"), [][]secretroute.Grant{nil}, "git.example", 22, now)
	if !strings.Contains(got, "holds no SSH key for git.example:22") || !strings.Contains(got, "works only for a passthrough host it is routed to") {
		t.Fatalf("raw key, terminated host: hint = %q", got)
	}
	if got := sshIdentityHint(nil, [][]secretroute.Grant{route("pass.example")}, "pass.example", 2222, now); !strings.Contains(got, "holds no SSH key for pass.example:2222") {
		t.Fatalf("raw key at a port its route doesn't name: hint = %q", got)
	}
}

// The SOCKS credential goes over the bridge connection the personality opened
// on the socket, and that connection serves one connect only.
func TestSOCKSCredentialGoesOverTheDialedBridge(t *testing.T) {
	client, bridge := net.Pipe()
	defer bridge.Close()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	_ = bridge.SetDeadline(time.Now().Add(10 * time.Second))
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 512)
		// Greeting: 05, the method count, the methods; username/password
		// among them.
		if _, err := io.ReadFull(bridge, buf[:2]); err != nil {
			got <- "no greeting"
			return
		}
		methods := make([]byte, buf[1])
		_, _ = io.ReadFull(bridge, methods)
		if !strings.Contains(string(methods), "\x02") {
			got <- "no username/password method"
			_ = bridge.Close()
			return
		}
		_, _ = bridge.Write([]byte{0x05, 0x02})
		_, _ = io.ReadFull(bridge, buf[:2])
		user := make([]byte, buf[1])
		_, _ = io.ReadFull(bridge, user)
		_, _ = io.ReadFull(bridge, buf[:1])
		password := make([]byte, buf[0])
		_, _ = io.ReadFull(bridge, password)
		got <- string(user) + ":" + string(password)
		_, _ = bridge.Write([]byte{0x01, 0x01}) // refuse; the test is what was sent
	}()
	auth := &proxy.Auth{User: sandboxconfig.SOCKSCredentialUser, Password: "credential"}
	dialer, err := proxy.SOCKS5("tcp", sandboxconfig.SandboxEgressListenAddress, auth, &dialedBridge{conn: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialer.Dial("tcp", "git.example:22"); err == nil {
		t.Fatal("a refused credential connected")
	}
	if sent := <-got; sent != sandboxconfig.SOCKSCredentialUser+":credential" {
		t.Fatalf("the bridge connection carried %q", sent)
	}
	if _, err := dialer.Dial("tcp", "git.example:22"); err == nil {
		t.Fatal("the socket's one connection served a second connect")
	}
}
