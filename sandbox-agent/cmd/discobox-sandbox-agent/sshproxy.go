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

// sshDialsDirect reports whether SSH to host is dialed from the box itself,
// not through the pool: localhost, and, as in the bridge's HTTP path, a
// literal loopback address or one in a directly connected subnet. The pool
// resolves every name on the SOCKS path.
func sshDialsDirect(host string) bool {
	if isLocalhost(host) {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	if addr.Unmap().IsLoopback() {
		return true
	}
	for _, cidr := range nestedbridge.LocalSubnets() {
		if prefix, err := netip.ParsePrefix(cidr); err == nil && prefix.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

func isLocalhost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), "localhost")
}

// dialSSHProxy dials host:port, through the pool's SOCKS proxy unless the
// host is this sandbox's own (localhost, a loopback or directly connected
// address), and says whether it went through the pool.
func dialSSHProxy(ctx context.Context, host, port string) (net.Conn, bool, error) {
	target := net.JoinHostPort(host, port)
	var direct net.Dialer
	if sshDialsDirect(host) {
		if isLocalhost(host) {
			target = net.JoinHostPort("localhost", port)
		}
		conn, err := direct.DialContext(ctx, "tcp", target)
		return conn, false, err
	}
	bridge, auth := socksEgress(ctx, &direct)
	dialer, err := proxy.SOCKS5("tcp", sandboxconfig.SandboxEgressListenAddress, auth, bridge)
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

// socksEgress is how this connect reaches the egress bridge, and what it
// presents there: the sandbox's SOCKS credential, which only the box's user
// reads and only this personality sends, on the connect it opens itself to
// the host it was given (ADR 26-12-12-398 §5). The pool spends a key held for
// the sandbox only on such a connect. The credential goes only over the
// bridge's socket, which only the box's user reaches, never to its loopback
// port, whose traffic a nested container sharing the box's network can
// capture. Without the credential (a pool that terminates no SSH), or when
// the socket can't be dialed (before the first delivery, a bridge that serves
// none), the connect goes to the loopback port and presents nothing: SSH
// still reaches the pool, and a pool that terminates it spends no key.
func socksEgress(ctx context.Context, direct *net.Dialer) (proxy.Dialer, *proxy.Auth) {
	auth := socksCredential()
	if auth == nil {
		return direct, nil
	}
	conn, err := direct.DialContext(ctx, "unix", sandboxconfig.SSHEgressSocket)
	if err != nil {
		return direct, nil
	}
	return &dialedBridge{conn: conn}, auth
}

// dialedBridge hands the SOCKS client the bridge connection socksEgress
// already opened on the socket, once, whatever address the client names.
type dialedBridge struct{ conn net.Conn }

func (d *dialedBridge) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *dialedBridge) DialContext(context.Context, string, string) (net.Conn, error) {
	if d.conn == nil {
		return nil, errors.New("the egress bridge's socket was dialed once already")
	}
	conn := d.conn
	d.conn = nil
	return conn, nil
}

// socksCredential reads the sandbox's SOCKS credential, or nil without a
// valid one.
func socksCredential() *proxy.Auth {
	data, err := os.ReadFile(sandboxconfig.SOCKSCredentialFile)
	if err != nil {
		return nil
	}
	credential := strings.TrimSpace(string(data))
	if !sandboxconfig.ValidSOCKSCredential(credential) {
		return nil
	}
	return &proxy.Auth{User: sandboxconfig.SOCKSCredentialUser, Password: credential}
}

func warnSSHIdentity(host string, port int) {
	var pool []secretroute.Grant
	var raw [][]secretroute.Grant
	readSSHHints(sandboxconfig.SSHIdentitiesFile, &pool)
	readSSHHints(sandboxconfig.SSHRawIdentitiesFile, &raw)
	if hint := sshIdentityHint(pool, raw, host, port, time.Now()); hint != "" {
		fmt.Fprintln(os.Stderr, hint)
	}
}

// readSSHHints reads a route-hint file the intake wrote into hints; one it
// can't read leaves hints empty, which grants nothing.
func readSSHHints(path string, hints any) {
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, hints)
	}
}

// sshIdentityHint is the line that says why SSH to host:port through the pool
// will find no key (ADR 26-12-12-398 §8), or "" when one may be used there: a
// key the pool holds, or a raw key on a passthrough host, the only hosts the
// pool gives a raw key's routes on. When the box holds raw keys and none
// reaches the host, the line says a raw key works only on a passthrough host
// it is routed to: the pool terminates SSH to any other and never spends one.
func sshIdentityHint(pool []secretroute.Grant, raw [][]secretroute.Grant, host string, port int, now time.Time) string {
	request := secretroute.Request{Host: host, Port: port, SSH: true}
	if allowed, _ := secretroute.DecideGrants(pool, now, request); allowed {
		return ""
	}
	for _, grants := range raw {
		if allowed, _ := secretroute.DecideGrants(grants, now, request); allowed {
			return ""
		}
	}
	ask := "discobox-access request"
	switch {
	case !sandboxconfig.SSHHostToken(host):
	case port != secretroute.SSHPort:
		// --hosts asks for port 22 alone: another port is a route of its own.
		ask = fmt.Sprintf("discobox-access request --ssh --name %s --route '%s ssh=auth:%d'", host, host, port)
	default:
		ask = fmt.Sprintf("discobox-access request --ssh --name %s --hosts %s", host, host)
	}
	hint := fmt.Sprintf("This discobox holds no SSH key for %s. Ask with %s.", net.JoinHostPort(host, strconv.Itoa(port)), ask)
	if len(raw) > 0 {
		hint += fmt.Sprintf(" A raw SSH key it holds works only for a passthrough host it is routed to, where the pool doesn't handle the SSH itself, and none is routed to %s as one.", host)
	}
	return hint
}
