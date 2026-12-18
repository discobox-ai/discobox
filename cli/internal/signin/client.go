package signin

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// NewHTTPClient is the client a sign-in talks to a provider with (ADR
// 26-11-19-641 §3): it follows no redirect, so a request reaches only a host
// the person confirmed, and it connects to no private, loopback, link-local
// or other address that is not public, checked on the address it dials, so a
// name that resolves there is refused too. It uses no proxy from the
// environment, which would dial for it.
func NewHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: refuseNonPublic}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       60 * time.Second,
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// errNotPublic is a dial refused for its address.
var errNotPublic = errors.New("is not a public address")

func refuseNonPublic(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !Public(addr) {
		return fmt.Errorf("sign-in refuses to connect to %s: it %w", addr, errNotPublic)
	}
	return nil
}

// sharedAddressSpace is RFC 6598's carrier-grade NAT range, which is no more
// public than a private one.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// Public reports whether addr is an address a sign-in may connect to: a
// global unicast address outside every private, loopback, link-local and
// shared range.
func Public(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsValid() && addr.IsGlobalUnicast() && !addr.IsPrivate() && !addr.IsLoopback() &&
		!addr.IsLinkLocalUnicast() && !addr.IsMulticast() && !addr.IsUnspecified() &&
		(!addr.Is4() || !sharedAddressSpace.Contains(addr))
}
