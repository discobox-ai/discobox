package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/sandbox-agent/nestedbridge"
	"golang.org/x/net/proxy"
)

func runSSHProxy(args []string) int {
	if len(args) != 2 || args[0] == "" {
		fmt.Fprintln(os.Stderr, "usage: discobox-ssh-proxy host port")
		return 2
	}
	port, err := strconv.ParseUint(args[1], 10, 16)
	if err != nil || port == 0 {
		fmt.Fprintln(os.Stderr, "discobox-ssh-proxy: invalid destination port")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, viaPool, err := dialSSHProxy(ctx, args[0], args[1])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "discobox-ssh-proxy:", err)
		return 1
	}
	defer conn.Close()
	// A host dialed directly never reaches the pool, whose keys it cannot
	// use (ADR 26-12-12-398 §7): asking for one would change nothing.
	if viaPool {
		warnSSHIdentity(args[0], int(port))
	}

	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		_ = conn.Close()
	}()
	if _, err := io.Copy(os.Stdout, conn); err != nil && !errors.Is(err, net.ErrClosed) {
		fmt.Fprintln(os.Stderr, "discobox-ssh-proxy:", err)
		return 1
	}
	return 0
}

// dialSSHProxy dials host:port, through the pool's SOCKS proxy unless the
// host is this sandbox's own (localhost, a loopback or directly connected
// address), and says whether it went through the pool.
func dialSSHProxy(ctx context.Context, host, port string) (net.Conn, bool, error) {
	target := net.JoinHostPort(host, port)
	var direct net.Dialer
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		conn, err := direct.DialContext(ctx, "tcp", net.JoinHostPort("localhost", port))
		return conn, false, err
	}
	// As in the bridge's HTTP path, only literal IPs in directly connected
	// subnets go direct. The pool resolves names on the SOCKS path.
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Unmap().IsLoopback() {
			conn, err := direct.DialContext(ctx, "tcp", target)
			return conn, false, err
		}
		for _, cidr := range nestedbridge.LocalSubnets() {
			if prefix, err := netip.ParsePrefix(cidr); err == nil && prefix.Contains(addr.Unmap()) {
				conn, err := direct.DialContext(ctx, "tcp", target)
				return conn, false, err
			}
		}
	}
	dialer, err := proxy.SOCKS5("tcp", sandboxconfig.SandboxEgressListenAddress, nil, &direct)
	if err != nil {
		return nil, true, err
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil, true, errors.New("SOCKS dialer does not support context cancellation")
	}
	conn, err := contextDialer.DialContext(ctx, "tcp", target)
	return conn, true, err
}

func warnSSHIdentity(host string, port int) {
	var grants []secretroute.Grant
	data, err := os.ReadFile(sandboxconfig.SSHIdentitiesFile)
	if err == nil {
		_ = json.Unmarshal(data, &grants)
	}
	if allowed, _ := secretroute.DecideGrants(grants, time.Now(), secretroute.Request{Host: host, Port: port, SSH: true}); !allowed {
		request := "discobox-access request"
		switch {
		case !sandboxconfig.SSHHostToken(host):
		case port != secretroute.SSHPort:
			// --hosts asks for port 22 alone: another port is a route of its own.
			request = fmt.Sprintf("discobox-access request --ssh --name %s --route '%s ssh=auth:%d'", host, host, port)
		default:
			request = fmt.Sprintf("discobox-access request --ssh --name %s --hosts %s", host, host)
		}
		fmt.Fprintf(os.Stderr, "This discobox holds no SSH key for %s. Ask with %s.\n", net.JoinHostPort(host, strconv.Itoa(port)), request)
	}
}
