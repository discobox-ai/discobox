package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/publicaddr"
)

// EndpointPolicy is where a provider's Privileged endpoints may point: the
// hosts its secret fields are sent to, which the server dials from its own
// network (ADR 26-11-11-080 §3). Any project member may write a provider, so
// an endpoint is public and reached over TLS, unless the server's operator
// allows it, or it was carried from the server's own environment into the
// row (§8).
type EndpointPolicy struct {
	// Allowed are the endpoints the operator lets providers name, private
	// ones included: each a HOST, which allows every port, or a HOST:PORT.
	Allowed []string
	// Resolver resolves a name to check what it reaches; nil is
	// net.DefaultResolver.
	Resolver *net.Resolver
	// Proxy is the proxy a dial to addr goes through, or nil for none:
	// EnvironmentProxy, the server's own proxy settings, which a driver given
	// this dial no longer reads itself. Nil Proxy dials everything directly.
	Proxy func(addr string) (*url.URL, error)
}

// ErrEndpointRefused is what a refused endpoint, or a refused dial to one,
// wraps.
var ErrEndpointRefused = errors.New("endpoint refused")

// EndpointRule is CheckEndpoint's rule as the provider catalog states it,
// after the description of each Privileged field (the providers service's
// catalog): the provider's description says what the field names and in
// which form (a URL or a HOST:PORT), and this says which of those values a
// write may set (ADR 26-11-11-080 §3). It names no form, since each field
// takes one only, and it speaks of a write: a value carried from the
// server's own environment was never checked, and may be http. Change it
// with CheckEndpoint.
const EndpointRule = "A value set here must be reached over TLS, never http, at a public host unless the server's operator allows that host."

// CheckEndpoint refuses an endpoint value a write sets: a URL that is not
// https, or a HOST:PORT (which the driver reaches over TLS whatever it says),
// whose host is, or resolves to, an address that is not public, unless the
// operator allows it or carried is set.
func (p EndpointPolicy) CheckEndpoint(ctx context.Context, value string, carried bool) error {
	host, port, err := endpointHostPort(value)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrEndpointRefused, value, err)
	}
	if carried || publicaddr.Listed(p.Allowed, host, port) {
		return nil
	}
	addrs, err := p.resolve(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrEndpointRefused, value, err)
	}
	for _, addr := range addrs {
		if !publicaddr.Is(addr) {
			return fmt.Errorf("%w: %q reaches %s, which is not a public address; the server's operator may allow it (providerEndpoints)", ErrEndpointRefused, value, addr)
		}
	}
	return nil
}

// Dial is next, checked: a connection to a HOST:PORT that carried names, or
// the operator allows, is dialed as it is; any other is resolved, refused if
// any address it reaches is not public, and dialed at the address checked, so
// a name that resolves elsewhere between the check and the dial reaches
// nothing. Where Proxy names a proxy for it, the connection goes through the
// proxy by name, which the proxy resolves: what an operator's proxy reaches
// is its policy, not the server's. Only a non-public address written as one,
// in any spelling, localhost, and no host at all are refused there.
func (p EndpointPolicy) Dial(carried []string, next func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if next == nil {
		var d net.Dialer
		next = d.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: dial %q: %w", ErrEndpointRefused, addr, err)
		}
		allowed := publicaddr.Listed(p.Allowed, host, port) || slices.ContainsFunc(carried, func(value string) bool {
			h, pt, ok := carriedHostPort(value)
			return ok && strings.EqualFold(h, host) && pt == port
		})
		if allowed {
			return p.dialVia(ctx, network, addr, next)
		}
		if p.Proxy != nil {
			proxyURL, err := p.Proxy(addr)
			if err != nil {
				return nil, err
			}
			if proxyURL != nil {
				// The proxy resolves the name, and what it lets the server
				// reach is the operator's policy to enforce, not this one's:
				// the name goes to it as named. Only what no one has to
				// resolve is checked here.
				if ownOrPrivate(host) {
					return nil, fmt.Errorf("%w: dial %q, which is not a public address", ErrEndpointRefused, addr)
				}
				return dialProxy(ctx, proxyURL, addr, next)
			}
		}
		addrs, err := p.resolve(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("%w: dial %q: %w", ErrEndpointRefused, addr, err)
		}
		for _, a := range addrs {
			if !publicaddr.Is(a) {
				return nil, fmt.Errorf("%w: dial %q reaches %s, which is not a public address", ErrEndpointRefused, addr, a)
			}
		}
		// Any other is dialed at the address checked, so a name that
		// resolves elsewhere between the check and the dial reaches nothing.
		var errs []error
		for _, a := range addrs {
			conn, err := next(ctx, network, net.JoinHostPort(a.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
}

// ownOrPrivate reports whether host says by itself that it is not a public
// destination: empty, localhost, or a non-public address in any spelling a
// proxy's resolver reads as one (hostscope.Normalize).
func ownOrPrivate(host string) bool {
	name := hostscope.Normalize(host)
	if literal, err := netip.ParseAddr(name); err == nil {
		return !publicaddr.Is(literal)
	}
	return name == "" || name == "localhost" || strings.HasSuffix(name, ".localhost")
}

// dialVia dials addr as named: through the proxy Proxy names for it, or
// straight.
func (p EndpointPolicy) dialVia(ctx context.Context, network, addr string, next func(ctx context.Context, network, addr string) (net.Conn, error)) (net.Conn, error) {
	if p.Proxy != nil {
		proxyURL, err := p.Proxy(addr)
		if err != nil {
			return nil, err
		}
		if proxyURL != nil {
			return dialProxy(ctx, proxyURL, addr, next)
		}
	}
	return next(ctx, network, addr)
}

func (p EndpointPolicy) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr.Unmap()}, nil
	}
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrs, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%s resolves to no address", host)
	}
	for i := range addrs {
		addrs[i] = addrs[i].Unmap()
	}
	return addrs, nil
}

// carriedHostPort is a carried endpoint's host and port, whatever its
// scheme: a carried value is the operator's, which the old driver took over
// http to a loopback address too.
func carriedHostPort(value string) (host, port string, ok bool) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, "://") {
		host, port, err := net.SplitHostPort(value)
		return host, port, err == nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return u.Hostname(), port, port != ""
}

// endpointHostPort is an endpoint's host and port: an https URL's, at 443
// when it names none, or a HOST:PORT's. Any other scheme is refused.
func endpointHostPort(value string) (host, port string, err error) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, "://") {
		host, port, err = net.SplitHostPort(value)
		if err != nil || host == "" {
			return "", "", errors.New("not an https URL or HOST:PORT")
		}
		return host, port, nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" {
		return "", "", errors.New("not a URL")
	}
	if u.Scheme != "https" {
		return "", "", fmt.Errorf("scheme %q: an endpoint is https", u.Scheme)
	}
	port = u.Port()
	if port == "" {
		port = "443"
	}
	return u.Hostname(), port, nil
}

// Transport is an HTTP transport that dials only what the policy lets the
// server reach on a person's word: a redirect, a token endpoint, and a blob
// address are each checked as the first address is (ADR 26-12-14-049 §5).
func (p EndpointPolicy) Transport() *http.Transport {
	transport := &http.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	// Dial goes through the policy's proxy itself.
	transport.Proxy = nil
	transport.DialContext = p.Dial(nil, nil)
	return transport
}

// CheckAddress refuses a HOST:PORT that is, or resolves to, an address that
// is not public, unless the operator allows it. It is what a write is held to
// for an address a person gives that the server does not dial itself.
func (p EndpointPolicy) CheckAddress(ctx context.Context, host, port string) error {
	if publicaddr.Listed(p.Allowed, host, port) {
		return nil
	}
	addrs, err := p.resolve(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrEndpointRefused, host, err)
	}
	for _, addr := range addrs {
		if !publicaddr.Is(addr) {
			return fmt.Errorf("%w: %q reaches %s, which is not a public address; the server's operator may allow it (providerEndpoints)", ErrEndpointRefused, host, addr)
		}
	}
	return nil
}
