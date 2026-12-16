package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/elazarl/goproxy"

	"github.com/discobox-ai/discobox/proxy/egress"
)

// A pool held to public addresses refuses the others on the address connected
// to, but for what the operator allows.
func TestDestinationDialerHoldsAPoolToPublicAddresses(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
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
	addr := listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	dial := func(d *destinationDialer, addr string) error {
		conn, err := d.DialContext(context.Background(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}

	// Loopback refusal is off, so that only the pool's rule decides here.
	d := &destinationDialer{allowLoopback: true}
	if err := dial(d, addr); err != nil {
		t.Fatalf("with no rule: %v", err)
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true})
	for _, target := range []string{addr, net.JoinHostPort("localhost", port)} {
		if err := dial(d, target); !errors.Is(err, errPrivateDestination) {
			t.Fatalf("dial %s = %v, want it refused", target, err)
		}
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true, Allowed: []string{addr}})
	if err := dial(d, addr); err != nil {
		t.Fatalf("an allowed address: %v", err)
	}

	// An upstream proxy resolves the names it is given again, so what is
	// refused is what is not public as it is written or as it resolves here. A
	// name that does not resolve here is the upstream's.
	d.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "intranet.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1")}, nil
		case "example.com":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return nil, errors.New("no such host")
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true})
	for target, refused := range map[string]bool{
		"10.0.0.1:443": true, "169.254.169.254:80": true, "localhost:80": true, "[::1]:443": true,
		"example.com:443": false, "93.184.216.34:443": false, "only.upstream.example:443": false,
		"intranet.example:443": true, "Intranet.Example.:443": true,
		"2130706433:80": true, "127.1:80": true, "0x7f.0.0.1:80": true, "[64:ff9b::a00:1]:80": true,
		// Go answers "no such host" for these without asking, and another
		// resolver may not.
		"a-.10.0.0.1.nip.io:443": true, "-a.example:443": true, "a..b:443": true, "a%41.example:443": true, ":8080": true,
	} {
		if got := d.refuseNamed(t.Context(), target) != nil; got != refused {
			t.Errorf("refuseNamed(%s) = %t, want %t", target, got, refused)
		}
	}
}

// The proxy's own next hop is dialed for the proxy's sake. A client that names
// it gets no such exemption.
func TestAClientCannotNameTheProxysOwnHop(t *testing.T) {
	const hop = "10.0.0.9:3128"
	d := &destinationDialer{via: hop}
	if err := d.refuseHop(hop); err != nil {
		t.Fatalf("with no rule: %v", err)
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true})
	if err := d.refuseHop(hop); !errors.Is(err, errUpstreamDestination) {
		t.Fatalf("refuseHop = %v, want it refused", err)
	}
	if err := d.refuseHop("93.184.216.34:443"); err != nil {
		t.Fatalf("another address: %v", err)
	}
	loopback := &destinationDialer{via: "127.0.0.1:3128"}
	if err := loopback.refuseHop("127.0.0.1:3128"); !errors.Is(err, errOwnLoopback) {
		t.Fatalf("a loopback hop = %v, want it refused", err)
	}
}

// Another spelling of the hop's address is the hop's address.
func TestAnotherSpellingOfTheHopIsRefused(t *testing.T) {
	for via, spellings := range map[string][]string{
		"corp-proxy:3128": {"CORP-PROXY:3128", "corp-proxy.:3128", "ｃorp-proxy:3128", "corp-proxy:03128"},
		"10.0.0.9:3128": {
			"10.0.0.9.:3128", "[::ffff:10.0.0.9]:3128", "[::ffff:a00:9]:3128", "167772169:3128",
			"10.9:3128", "012.0.0.011:3128", "0xa000009:3128", "[64:ff9b::10.0.0.9]:3128",
		},
	} {
		d := &destinationDialer{via: via}
		d.rule.Store(&egress.Destinations{PublicOnly: true})
		for _, addr := range spellings {
			if err := d.refuseHop(addr); !errors.Is(err, errUpstreamDestination) {
				t.Errorf("refuseHop(%s) behind %s = %v, want it refused", addr, via, err)
			}
		}
		if err := d.refuseHop("corp-proxy:3129"); err != nil {
			t.Errorf("another port behind %s: %v", via, err)
		}
	}
}

// Plain HTTP reaches an upstream naming the Host header, so that is read as
// the URL is: inside a CONNECT tunnel the two can differ by port.
func TestAnUpstreamIsNotToldAPortThePoolDoesNotAllow(t *testing.T) {
	h := &httpProxy{proxy: goproxy.NewProxyHttpServer(), destinations: &destinationDialer{}}
	applyUpstreamProxy(h, &url.URL{Scheme: "http", Host: "upstream.example:3128"}, nil, "")
	h.destinations.rule.Store(&egress.Destinations{PublicOnly: true, Allowed: []string{"10.0.0.5:9443"}})
	for host, refused := range map[string]bool{
		"10.0.0.5:9443": false, "10.0.0.5:22": true, "10.0.0.5": true, "a-.10.0.0.1.nip.io:9443": true,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://10.0.0.5:9443/", nil)
		req.Host = host
		if _, err := h.proxy.Tr.Proxy(req); (err != nil) != refused {
			t.Errorf("Host %s: %v, want refused %t", host, err, refused)
		}
	}
}
