package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/discobox-ai/discobox/pkg/hostport"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/publicaddr"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// errOwnLoopback is a destination that resolved to this proxy's own loopback.
// The proxy runs in the pool's network namespace, beside services that listen
// there for the pool alone — the build registry among them — so a sandbox's
// egress never reaches it, whatever the allowlist says and however the name
// was spelled (ADR 26-10-29-160 §3). The pool's own services a sandbox may
// reach are its pool hosts, which the proxy forwards to itself.
var errOwnLoopback = errors.New("the destination is the pool's own loopback, which no sandbox reaches through its proxy")

// destinationDialer dials every upstream a client's request goes to, and
// refuses a connection whose resolved address is this host's own: loopback
// or unspecified, in either family or IPv4-mapped. It decides on the address
// the dialer actually connects to, after resolution, so a name that resolves
// to 127.0.0.1 is refused as surely as the literal.
//
// The upstream proxy (via) is the exception: it is this proxy's own next hop,
// not a client's destination, and in a pool nested in a sandbox it is that
// sandbox's forwarder on loopback. What goes through it is resolved there.
type destinationDialer struct {
	// allowLoopback turns the refusal off. Only tests set it, through
	// Config.AllowLoopbackDestinations, for upstreams they serve on loopback.
	allowLoopback bool
	// via is the upstream proxy's address as the transport dials it, or "".
	via      string
	httpsVia string
	// rule is the pool's limit on destinations, replaced whole while the
	// proxy runs; nil is none.
	rule atomic.Pointer[egress.Destinations]
	// lookup resolves a name bound for the upstream proxy. Nil is the
	// system's resolver; only tests set it.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// upstreamLookupTimeout bounds resolving a name bound for the upstream proxy.
const upstreamLookupTimeout = 5 * time.Second

// errPrivateDestination is a destination at an address that is not public, on
// a pool held to public ones (ADR 26-12-14-049 §6).
var errPrivateDestination = errors.New("the destination is not a public address, and this pool's sandboxes reach only public ones")

// refuseNamed refuses, on a pool held to public addresses, a destination that
// an upstream proxy is to connect to and is not public: an address that is not,
// localhost, no host at all, a name that is not written as a host name, or a
// name with an answer here that is not public. The upstream resolves the name
// again, so this cannot decide which address it reaches, and a name that does
// not resolve here is the upstream's to decide: behind a proxy, a pool may
// resolve no public name at all.
func (d *destinationDialer) refuseNamed(ctx context.Context, addr string) error {
	rule := d.rule.Load()
	if rule == nil || !rule.PublicOnly {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	if publicaddr.Listed(rule.Allowed, host, port) {
		return nil
	}
	refused := fmt.Errorf("%s: %w", addr, errPrivateDestination)
	// Read as the address the upstream may connect to: numeric and short
	// spellings, which its getaddrinfo resolves though Go's resolver does not,
	// and the mapped and NAT64 forms (proxy/REVIEW.md).
	name := hostscope.Normalize(host)
	if literal, err := netip.ParseAddr(name); err == nil {
		if !publicaddr.Is(literal) {
			return refused
		}
		return nil
	}
	if name == "localhost" || strings.HasSuffix(name, ".localhost") || !hostName(name) {
		return refused
	}
	lookup := d.lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamLookupTimeout)
	defer cancel()
	addrs, err := lookup(ctx, name)
	if err != nil {
		return nil //nolint:nilerr // Unresolved here is the upstream's to decide.
	}
	for _, resolved := range addrs {
		if !publicaddr.Is(resolved) {
			return refused
		}
	}
	return nil
}

// hostName reports whether name, in hostscope.Normalize form, is one Go's
// resolver asks about (net's isDomainName). It answers "no such host" for any
// other without asking, which says nothing of what the upstream's resolver
// makes of it: glibc resolves a-.10.0.0.1.nip.io. An upstream may read no host
// at all as its own.
func hostName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			return false
		}
	}
	return true
}

// errUpstreamDestination is a client naming the pool's upstream proxy as its
// destination, which would reach it under the exemption of this proxy's own
// hop.
var errUpstreamDestination = fmt.Errorf("the destination is the pool's upstream proxy itself: %w", errPrivateDestination)

// refuseHop refuses a destination a client named that is the upstream proxy's
// address, on a pool held to public addresses or for an upstream on loopback.
// The dialer exempts that address for this proxy's own next hop, which a
// client's request must not be able to borrow.
func (d *destinationDialer) refuseHop(addr string) error {
	if !sameAddress(addr, d.via) && !sameAddress(addr, d.httpsVia) {
		return nil
	}
	if rule := d.rule.Load(); rule != nil && rule.PublicOnly {
		return fmt.Errorf("%s: %w", addr, errUpstreamDestination)
	}
	if d.allowLoopback {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %w", addr, err)
	}
	if ip, err := netip.ParseAddr(host); (err == nil && ownAddress(ip)) || strings.EqualFold(host, "localhost") {
		return fmt.Errorf("%s: %w", addr, errOwnLoopback)
	}
	return nil
}

// sameAddress is whether two HOST:PORT strings name one address, read as every
// rule keyed by a destination host is: hostscope.Normalize and hostport.Port.
// A spelling must not decide what a client may borrow.
func sameAddress(a, b string) bool {
	aHost, aPort, aErr := net.SplitHostPort(a)
	bHost, bPort, bErr := net.SplitHostPort(b)
	if aErr != nil || bErr != nil {
		return false
	}
	aPort, aOK := hostport.Port(aPort)
	bPort, bOK := hostport.Port(bPort)
	return aOK && bOK && aPort == bPort && hostscope.Normalize(aHost) == hostscope.Normalize(bHost)
}

// DialDestination dials an address a client named, which is never this
// proxy's own hop. It is SOCKS's dialer.
func (d *destinationDialer) DialDestination(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := d.refuseHop(addr); err != nil {
		return nil, err
	}
	return d.DialContext(ctx, network, addr)
}

// DialContext is the transport's and CONNECT's dialer.
func (d *destinationDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var dialer net.Dialer
	isVia := addr == d.via || addr == d.httpsVia
	var controls []func(string, string, syscall.RawConn) error
	if !d.allowLoopback && !isVia {
		controls = append(controls, refuseOwnAddress)
	}
	if rule := d.rule.Load(); rule != nil && rule.PublicOnly && (!isVia || rule.CheckUpstream) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("dial %s: %w", addr, err)
		}
		// The operator's list names what is asked for; anything else is
		// decided on the address connected to, so a name that resolves
		// elsewhere between a check and the dial reaches nothing.
		if !publicaddr.Listed(rule.Allowed, host, port) {
			controls = append(controls, refuseNonPublicAddress)
		}
	}
	if len(controls) > 0 {
		dialer.Control = func(network, address string, c syscall.RawConn) error {
			for _, control := range controls {
				if err := control(network, address, c); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return dialer.DialContext(ctx, network, addr)
}

// refuseNonPublicAddress is a net.Dialer Control: it sees the address each
// attempt connects to.
func refuseNonPublicAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("dial %s: %w", address, err)
	}
	if !publicaddr.Is(addrPort.Addr()) {
		return fmt.Errorf("%s: %w", address, errPrivateDestination)
	}
	return nil
}

// refuseOwnAddress is a net.Dialer Control: it sees the address each attempt
// connects to.
func refuseOwnAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("dial %s: %w", address, err)
	}
	if ownAddress(addrPort.Addr()) {
		return fmt.Errorf("%s: %w", address, errOwnLoopback)
	}
	return nil
}

// ownAddress reports whether addr is this host's own: loopback, or the
// unspecified address, which a connect reaches the local host by.
func ownAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsUnspecified()
}

// proxyDialAddress is the address a transport dials to reach the proxy at
// upstream: its host and port, with the scheme's default port when it names
// none.
func proxyDialAddress(upstream *url.URL) string {
	if upstream == nil {
		return ""
	}
	if upstream.Port() != "" {
		return upstream.Host
	}
	port := "80"
	switch upstream.Scheme {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}
	return net.JoinHostPort(upstream.Hostname(), port)
}

// refuseOwnLoopback answers a request whose destination resolved to the
// pool's own loopback with a 403, audited once as blocked. Nothing was sent:
// the connection is what was refused.
//
// req is the request as the sandbox sent it, which is what is recorded;
// outbound is what was sent on, whose host is the one refused.
func (h *httpProxy) refuseOwnLoopback(req, outbound *http.Request, meta *requestMeta, cause error) *http.Response {
	why, reason := "resolves to the pool's own loopback, which no sandbox reaches through its proxy", "destination is the pool's own loopback: "
	if errors.Is(cause, errPrivateDestination) {
		why, reason = "is not a public address, and this pool's sandboxes reach only public ones unless the server's operator allows the host", "destination is not a public address: "
	}
	resp := refusalResponse(req, http.StatusForbidden, fmt.Sprintf("blocked by proxy: %s %s", outbound.Host, why))
	meta.answered = true
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
	h.audit.RecordHTTP(audit.HTTPEvent{
		Context:              meta.ctx,
		Time:                 time.Now().UTC(),
		ClientID:             meta.client.ID,
		ClientSubject:        meta.client.Subject,
		ClientSerial:         meta.client.Serial,
		Method:               req.Method,
		URL:                  meta.url(req),
		Host:                 req.Host,
		Status:               resp.StatusCode,
		Blocked:              true,
		BlockedReason:        reason + cause.Error(),
		AppliedRuleID:        meta.appliedRuleID,
		AppliedPattern:       meta.appliedPattern,
		AppliedHeaders:       meta.appliedHeaders,
		ForwardedURL:         meta.forwardedURL,
		SwappedSecretIDs:     meta.swappedSecretIDs,
		RedactRequestHeaders: meta.redactRequestHeaders(),
		RequestHeaders:       req.Header,
	})
	meta.span.End()
	return resp
}

// closeIdleConnections drops the pooled upstream connections of every
// transport, so a destination rule just narrowed decides the next request.
func (h *httpProxy) closeIdleConnections() {
	if h.proxy.Tr != nil {
		h.proxy.Tr.CloseIdleConnections()
	}
	if h.h2c != nil {
		h.h2c.CloseIdleConnections()
	}
	if table := h.trustTable(); table != nil {
		for _, pins := range table.byClient {
			for _, pin := range pins {
				pin.transport.CloseIdleConnections()
			}
		}
	}
}
