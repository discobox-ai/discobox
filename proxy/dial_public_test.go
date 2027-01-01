package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"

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
	applyUpstreamProxy(h, upstreamRoute{http: &url.URL{Scheme: "http", Host: "upstream.example:3128"}})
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

// A connection that is busy when the rule narrows is closed, not left for
// later requests to reuse with no dial and no check of the address.
func TestANarrowedRuleClosesAConnectionMadeUnderTheOldOne(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	d := &destinationDialer{allowLoopback: true}
	conn, err := d.DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	server := <-accepted
	defer server.Close()

	// The rule is the same one: the connection stays.
	d.closeStale()
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatalf("a connection made under the current rule was closed: %v", err)
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true})
	d.closeStale()
	if _, err := conn.Write([]byte("x")); err == nil {
		t.Fatal("a connection made before the rule narrowed is still open")
	}
}

// A name bound for the upstream proxy is looked up once in a while, not on
// every request, and a name that did not resolve is remembered too.
func TestANamedDestinationIsLookedUpOncePerWhile(t *testing.T) {
	now := time.Now()
	lookups := map[string]int{}
	d := &destinationDialer{
		now: func() time.Time { return now },
		lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			lookups[host]++
			if host == "gone.example" {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			if host == "slow.example" {
				return nil, context.DeadlineExceeded
			}
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		},
	}
	d.rule.Store(&egress.Destinations{PublicOnly: true})
	for range 3 {
		if err := d.refuseNamed(t.Context(), "internal.example:443"); !errors.Is(err, errPrivateDestination) {
			t.Fatalf("a name that resolves to 10.0.0.1 = %v, want it refused", err)
		}
		if err := d.refuseNamed(t.Context(), "gone.example:443"); err != nil {
			t.Fatalf("a name that does not resolve here = %v, want the upstream to decide", err)
		}
	}
	if lookups["internal.example"] != 1 || lookups["gone.example"] != 1 {
		t.Fatalf("lookups = %v, want one each", lookups)
	}
	// A lookup that ended on something else is asked again, never kept.
	for range 2 {
		if err := d.refuseNamed(t.Context(), "slow.example:443"); err != nil {
			t.Fatalf("a name whose lookup timed out = %v, want the upstream to decide", err)
		}
	}
	if lookups["slow.example"] != 2 {
		t.Fatalf("lookups = %v, want a failed lookup asked again each time", lookups)
	}
	now = now.Add(lookupAnswerTTL + time.Second)
	_ = d.refuseNamed(t.Context(), "internal.example:443")
	if lookups["internal.example"] != 2 {
		t.Fatalf("lookups = %v, want a new one after the answer expired", lookups)
	}
}

// A connection the dialer made half-closes where the one it wraps does, which
// the relays decide what to wait for by.
func TestADialedConnectionHalfClosesAsTheOneItWrapsDoes(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_, _ = io.Copy(io.Discard, conn)
		}
	}()
	d := &destinationDialer{allowLoopback: true}
	conn, err := d.DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	half, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("a TCP connection the dialer made cannot half-close")
	}
	if err := half.CloseWrite(); err != nil {
		t.Fatal(err)
	}
}
