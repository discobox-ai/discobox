package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/egress"
)

// With no destination rule, the dialer refuses link-local addresses in either
// family and IPv4-mapped, which hold a cloud's metadata service, and still
// dials private ones.
func TestDestinationDialerRefusesLinkLocalButNotPrivateByDefault(t *testing.T) {
	d := &destinationDialer{}
	for address, refused := range map[string]bool{
		"169.254.169.254:80":          true,
		"169.254.0.1:443":             true,
		"[::ffff:169.254.169.254]:80": true,
		"[fe80::1]:80":                true,
		"[fd00:ec2::254]:80":          true,
		"[fd00:ec2::253]:80":          false,
		"[fd20:ce::254]:80":           true,
		"100.100.100.200:80":          true,
		"100.64.0.1:443":              false,
		"10.0.0.1:443":                false,
		"172.17.0.1:443":              false,
		"192.168.1.1:443":             false,
		"[fd00::1]:443":               false,
		"93.184.216.34:443":           false,
	} {
		err := dialRefusal(t, d, address)
		if got := err != nil; got != refused {
			t.Errorf("dial %s: err = %v, want refused = %v", address, err, refused)
		}
	}
}

// dialRefusal dials address with d and answers the refusal, if the dialer
// refused it. A dial the dialer let through fails or connects on whatever
// network the test runs on, which says nothing here, so it is cut short.
func dialRefusal(t *testing.T, d *destinationDialer, address string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", address)
	if conn != nil {
		_ = conn.Close()
	}
	if errors.Is(err, errOwnLoopback) || errors.Is(err, errLinkLocalOrMetadata) {
		return err
	}
	return nil
}

// The NAT64 image of the metadata address reaches it on a DNS64 network, and a
// zone does not hide a link-local address.
func TestDestinationDialerRefusesLinkLocalAsNAT64OrZoned(t *testing.T) {
	for _, address := range []string{"[64:ff9b::a9fe:a9fe]:80", "[fe80::1%eth0]:80"} {
		if err := dialRefusal(t, &destinationDialer{}, address); !errors.Is(err, errLinkLocalOrMetadata) {
			t.Errorf("dial %s: err = %v, want errLinkLocalOrMetadata", address, err)
		}
	}
}

// Tests that allow loopback upstreams are still refused link-local ones: the
// setting lifts the loopback refusal alone.
func TestAllowingLoopbackStillRefusesLinkLocal(t *testing.T) {
	allowing := &destinationDialer{allowLoopback: true}
	conn, err := allowing.DialContext(t.Context(), "tcp", "169.254.169.254:80")
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, errLinkLocalOrMetadata) {
		t.Fatalf("dial the metadata address with loopback allowed = %v, want errLinkLocalOrMetadata", err)
	}
}

// An upstream proxy on a link-local address is still this proxy's hop, but a
// client naming that address is refused it, as for a loopback hop.
func TestALinkLocalHopIsRefusedAsAClientsDestination(t *testing.T) {
	for _, allowLoopback := range []bool{false, true} {
		d := &destinationDialer{via: "169.254.1.1:3128", allowLoopback: allowLoopback}
		if err := d.refuseHop("169.254.1.1:3128"); !errors.Is(err, errLinkLocalOrMetadata) {
			t.Errorf("allowLoopback %v: refuseHop = %v, want errLinkLocalOrMetadata", allowLoopback, err)
		}
	}
	private := &destinationDialer{via: "10.0.0.9:3128"}
	if err := private.refuseHop("10.0.0.9:3128"); err != nil {
		t.Errorf("a private hop with no rule: %v", err)
	}
}

// Behind an upstream proxy, the address a name reaches is resolved there, but
// a link-local address the client wrote is refused before it is handed on, on
// every pool and in every spelling the upstream reads as one. A name is not
// resolved here for it.
func TestALinkLocalLiteralIsNotHandedToTheUpstreamProxy(t *testing.T) {
	d := &destinationDialer{lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		t.Errorf("resolved %s with no destination rule", host)
		return nil, errors.New("no lookup")
	}}
	for addr, refused := range map[string]bool{
		"169.254.169.254:80":          true,
		"2852039166:80":               true,
		"0xa9.0xfe.0xa9.0xfe:80":      true,
		"[::ffff:169.254.169.254]:80": true,
		"[64:ff9b::a9fe:a9fe]:80":     true,
		"[fe80::1]:443":               true,
		"10.0.0.1:443":                false,
		"[fd00::1]:443":               false,
		"metadata.example:80":         false,
	} {
		err := d.refuseNamed(t.Context(), addr)
		if refused && !errors.Is(err, errLinkLocalOrMetadata) {
			t.Errorf("refuseNamed(%s) = %v, want errLinkLocalOrMetadata", addr, err)
		}
		if !refused && err != nil {
			t.Errorf("refuseNamed(%s) = %v, want it handed on", addr, err)
		}
	}
	// An operator's list of hosts a public-only pool may reach does not admit
	// a link-local one.
	d.lookup = nil
	d.rule.Store(&egress.Destinations{PublicOnly: true, Allowed: []string{"169.254.169.254"}})
	if err := d.refuseNamed(t.Context(), "169.254.169.254:80"); !errors.Is(err, errLinkLocalOrMetadata) {
		t.Errorf("a listed link-local address = %v, want errLinkLocalOrMetadata", err)
	}
}

// A sandbox asking for a cloud's metadata service, over plain HTTP, through a
// MITM'd CONNECT, or over SOCKS, is refused before anything is sent, and the
// HTTP request is answered 403 and audited as blocked for a link-local
// destination.
func TestPoolProxyRefusesTheMetadataAddress(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   dbPath,
		Recording:     RecordingConfig{Enabled: true, QueueSize: 16},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)
	client := gateClient(t, addr.String(), prepared.Clients["sandbox-1"])

	for _, target := range []string{"http://169.254.169.254/latest/meta-data/", "https://169.254.169.254/latest/meta-data/"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "link-local") {
			t.Fatalf("GET %s = %d %q, want a 403 naming a link-local address", target, resp.StatusCode, body)
		}
	}
	exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND blocked = ? AND status = ?", "sandbox-1", true, http.StatusForbidden)
	if !strings.Contains(exchange.BlockedReason, "link-local") {
		t.Fatalf("blocked reason = %q, want it to name a link-local address", exchange.BlockedReason)
	}

	// SOCKS dials with DialDestination. A connect to the metadata address
	// fails on a machine with no route there anyway, so the refusal itself
	// is what is checked, and then that the client sees a failure.
	refused, err := (&destinationDialer{}).DialDestination(ctx, "tcp", "169.254.169.254:80")
	if refused != nil {
		_ = refused.Close()
	}
	if !errors.Is(err, errLinkLocalOrMetadata) {
		t.Fatalf("DialDestination(169.254.169.254:80) = %v, want errLinkLocalOrMetadata", err)
	}
	conn := socksConnect(ctx, t, addr.String(), prepared.Clients["sandbox-1"], net.ParseIP("169.254.169.254").To4(), "80")
	defer conn.Close()
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read socks reply: %v", err)
	}
	if reply[1] == 0x00 {
		t.Fatal("SOCKS connect to the metadata address succeeded")
	}
}

// Behind an upstream proxy, a request for the metadata address by IP is
// answered 403 for a link-local or metadata address and never reaches the
// upstream, which would resolve and connect to it on its own network.
func TestPoolProxyDoesNotHandTheMetadataAddressToAnUpstreamProxy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var upstreamHits atomic.Int32
	upstream := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.WriteString(w, "via upstream")
	})
	defer upstream.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   dbPath,
		Recording:     RecordingConfig{Enabled: true, QueueSize: 16},
		UpstreamProxy: upstream.URL,
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)
	// The MITM'd leg of an https request trusts the MITM CA (gateClient).
	client := gateClient(t, addr.String(), prepared.Clients["sandbox-1"])

	for _, target := range []string{"http://169.254.169.254/latest/meta-data/", "http://2852039166/latest/meta-data/", "http://[fd00:ec2::254]/latest/meta-data/", "https://169.254.169.254/latest/meta-data/"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "metadata address") {
			t.Fatalf("GET %s = %d %q, want a 403 naming a metadata address", target, resp.StatusCode, body)
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("the upstream proxy was asked %d times", upstreamHits.Load())
	}
	exchange := waitForHTTPExchange(t, dbPath, "client_id = ? AND blocked = ? AND status = ?", "sandbox-1", true, http.StatusForbidden)
	if !strings.Contains(exchange.BlockedReason, "link-local or metadata") {
		t.Fatalf("blocked reason = %q, want it to name a link-local or metadata address", exchange.BlockedReason)
	}
}
