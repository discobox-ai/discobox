package main

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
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

// ssh-proxy.conf offers the pool certificate only where --via-pool exits 0,
// which is where dialSSHProxy goes to the pool: never a host of the
// sandbox's own, which could relay the signature to the pool as the box.
func TestSSHProxyNamesThePoolOnlyForHostsItSendsThere(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST.", "127.0.0.1", "::1", ""} {
		if code := runSSHProxy([]string{"--via-pool", host, ""}); code == 0 {
			t.Errorf("--via-pool %q = 0, want a host of the sandbox's own refused", host)
		}
	}
	for _, host := range []string{"github.com", "git.example.com", "203.0.113.7"} {
		if code := runSSHProxy([]string{"--via-pool", host, ""}); code != 0 {
			t.Errorf("--via-pool %q = %d, want 0", host, code)
		}
		// Behind a ProxyJump the hop never runs discobox-ssh-proxy: the jump
		// host, perhaps a nested container, carries it wherever it likes.
		if code := runSSHProxy([]string{"--via-pool", host, "dev@172.17.0.2"}); code == 0 {
			t.Errorf("--via-pool %q behind a ProxyJump = 0, want refused", host)
		}
	}
}
