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
	"sync"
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

// errLinkLocalOrMetadata is a destination at a link-local address or a
// cloud's metadata address (publicaddr.LinkLocalOrMetadata). A cloud
// instance's metadata service answers at 169.254.169.254, or at another
// address the list names, and gives the pool's credentials to whoever asks, so no
// pool's sandbox reaches one. Private ranges stay reachable: a pool's own
// networks are on them.
var errLinkLocalOrMetadata = errors.New("the destination is a link-local address or a cloud's metadata address, which no sandbox reaches through its proxy")

// destinationDialer dials every upstream a client's request goes to, and
// refuses a connection whose resolved address is this host's own, loopback or
// unspecified, or link-local or a cloud's metadata address, in either family,
// IPv4-mapped or NAT64. It
// decides on the address the dialer actually connects to, after resolution,
// so a name that resolves to 127.0.0.1 or 169.254.169.254 is refused as surely
// as the literal.
//
// The upstream proxy (via) is the exception: it is this proxy's own next hop,
// not a client's destination, and in a pool nested in a sandbox it is that
// sandbox's forwarder on loopback. What goes through it is resolved there.
type destinationDialer struct {
	// allowLoopback turns the loopback refusal off; link-local and metadata
	// addresses are still refused. Only tests set it, through
	// Config.AllowLoopbackDestinations, for upstreams they serve on loopback.
	allowLoopback bool
	// via is the upstream proxy's address as the transport dials it, or "".
	via      string
	httpsVia string
	// rule is the pool's limit on destinations, replaced whole while the
	// proxy runs; nil is none.
	rule atomic.Pointer[egress.Destinations]
	// open is every connection this dialer made that is still open, by the
	// rule it was dialed under.
	openMu sync.Mutex
	open   map[*dialedConn]struct{}
	// lookup resolves a name bound for the upstream proxy. Nil is the
	// system's resolver; only tests set it.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// answers is what lookup said lately, so that a request through the
	// upstream proxy does not wait on a resolver each time.
	answersMu sync.Mutex
	answers   map[string]lookupAnswer
	// now is the clock the answers expire by. Nil is time.Now; only tests set it.
	now func() time.Time
}

// A lookup's answer, a failed one included, is kept this long, and at most
// this many names are kept.
const (
	lookupAnswerTTL = 30 * time.Second
	lookupAnswerMax = 1024
)

type lookupAnswer struct {
	addrs   []netip.Addr
	failed  bool
	expires time.Time
}

// resolveNamed answers what the pool resolves name to. A name that did not
// resolve answers failed.
func (d *destinationDialer) resolveNamed(ctx context.Context, name string) (addrs []netip.Addr, failed bool) {
	now := time.Now
	if d.now != nil {
		now = d.now
	}
	d.answersMu.Lock()
	cached, ok := d.answers[name]
	d.answersMu.Unlock()
	if ok && now().Before(cached.expires) {
		return cached.addrs, cached.failed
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
	// Only an answer, or the resolver's "no such host", is kept. A lookup that
	// ended on a canceled request, the deadline, or a resolver error ended on
	// something the caller can cause, and would make a private name pass the
	// check for as long as it is kept.
	var notFound *net.DNSError
	if err != nil && (!errors.As(err, &notFound) || !notFound.IsNotFound) {
		return nil, true
	}
	answer := lookupAnswer{addrs: addrs, failed: err != nil, expires: now().Add(lookupAnswerTTL)}
	d.answersMu.Lock()
	if d.answers == nil || len(d.answers) >= lookupAnswerMax {
		d.answers = map[string]lookupAnswer{}
	}
	d.answers[name] = answer
	d.answersMu.Unlock()
	return answer.addrs, answer.failed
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
//
// On every pool it refuses an address that is link-local or a cloud's
// metadata address, in any spelling the upstream may read as one. A name is not resolved for that: the upstream
// resolves it on its own network, which this proxy cannot see.
func (d *destinationDialer) refuseNamed(ctx context.Context, addr string) error {
	rule := d.rule.Load()
	publicOnly := rule != nil && rule.PublicOnly
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		if !publicOnly {
			return nil
		}
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	if literal, err := netip.ParseAddr(hostscope.Normalize(host)); err == nil && publicaddr.LinkLocalOrMetadata(literal) {
		return fmt.Errorf("%s: %w", addr, errLinkLocalOrMetadata)
	}
	if !publicOnly {
		return nil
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
	addrs, failed := d.resolveNamed(ctx, name)
	if failed {
		return nil // Unresolved here is the upstream's to decide.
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
// address, on a pool held to public addresses or for an upstream on loopback,
// a link-local address or a cloud's metadata address.
// The dialer exempts that address for this proxy's own next hop, which a
// client's request must not be able to borrow.
func (d *destinationDialer) refuseHop(addr string) error {
	if !sameAddress(addr, d.via) && !sameAddress(addr, d.httpsVia) {
		return nil
	}
	if rule := d.rule.Load(); rule != nil && rule.PublicOnly {
		return fmt.Errorf("%s: %w", addr, errUpstreamDestination)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %w", addr, err)
	}
	ip, err := netip.ParseAddr(host)
	if err == nil && publicaddr.LinkLocalOrMetadata(ip) {
		return fmt.Errorf("%s: %w", addr, errLinkLocalOrMetadata)
	}
	if d.allowLoopback {
		return nil
	}
	if (err == nil && ownAddress(ip)) || strings.EqualFold(host, "localhost") {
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
// proxy's own hop. It is SOCKS's dialer. SOCKS dials a name as the client
// wrote it, so the hop's exemption, keyed on the address string, is not given
// here at all: an upstream configured by a name that resolves to loopback is
// refused when dialed, as refuseHop cannot tell from the name (#2568).
func (d *destinationDialer) DialDestination(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := d.refuseHop(addr); err != nil {
		return nil, err
	}
	return d.dial(ctx, network, addr, false)
}

// DialContext is the transport's and CONNECT's dialer.
func (d *destinationDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.dial(ctx, network, addr, addr == d.via || addr == d.httpsVia)
}

// dial dials addr, exempting it as this proxy's own hop when isVia.
func (d *destinationDialer) dial(ctx context.Context, network, addr string, isVia bool) (net.Conn, error) {
	var dialer net.Dialer
	var controls []func(string, string, syscall.RawConn) error
	if !isVia {
		controls = append(controls, refuseLinkLocalAddress)
		if !d.allowLoopback {
			controls = append(controls, refuseOwnAddress)
		}
	}
	rule := d.rule.Load()
	if rule != nil && rule.PublicOnly && (!isVia || rule.CheckUpstream) {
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
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return d.track(conn, rule), nil
}

// dialedConn is a connection made under a destination rule.
type dialedConn struct {
	net.Conn
	d    *destinationDialer
	rule *egress.Destinations
}

func (c *dialedConn) Close() error {
	c.d.openMu.Lock()
	delete(c.d.open, c)
	c.d.openMu.Unlock()
	return c.Conn.Close()
}

// halfClosableConn is a dialedConn whose connection can half-close, which the
// relays check for (proxy/REVIEW.md): the wrapper has CloseWrite exactly when
// what it wraps does.
type halfClosableConn struct{ *dialedConn }

func (c halfClosableConn) CloseWrite() error {
	half, ok := c.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.ErrUnsupported
	}
	return half.CloseWrite()
}

// track records conn as made under rule. A rule that moved while it was dialed
// leaves it closed.
func (d *destinationDialer) track(conn net.Conn, rule *egress.Destinations) net.Conn {
	tracked := &dialedConn{Conn: conn, d: d, rule: rule}
	d.openMu.Lock()
	if d.open == nil {
		d.open = map[*dialedConn]struct{}{}
	}
	d.open[tracked] = struct{}{}
	d.openMu.Unlock()
	if d.rule.Load() != rule {
		_ = tracked.Close()
	}
	if _, ok := conn.(interface{ CloseWrite() error }); ok {
		return halfClosableConn{tracked}
	}
	return tracked
}

// closeStale closes every open connection made under a rule that is not the
// current one, a busy one included: an HTTP/2 connection with a stream open is
// reused by later requests with no dial, so no check of the address.
func (d *destinationDialer) closeStale() {
	current := d.rule.Load()
	d.openMu.Lock()
	var stale []*dialedConn
	for c := range d.open {
		if c.rule != current {
			stale = append(stale, c)
		}
	}
	d.openMu.Unlock()
	for _, c := range stale {
		_ = c.Close()
	}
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

// refuseLinkLocalAddress is a net.Dialer Control: it sees the address each
// attempt connects to, and refuses a link-local or metadata one.
func refuseLinkLocalAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("dial %s: %w", address, err)
	}
	if publicaddr.LinkLocalOrMetadata(addrPort.Addr()) {
		return fmt.Errorf("%s: %w", address, errLinkLocalOrMetadata)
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

// refuseDestination answers a request whose destination the destination
// dialer refused, the pool's own loopback, a link-local or metadata address, or one that
// is not public on a pool held to public ones, with a 403, audited once as
// blocked. Nothing was sent: the connection is what was refused.
//
// req is the request as the sandbox sent it, which is what is recorded;
// outbound is what was sent on, whose host is the one refused.
func (h *httpProxy) refuseDestination(req, outbound *http.Request, meta *requestMeta, cause error) *http.Response {
	why, reason := "resolves to the pool's own loopback, which no sandbox reaches through its proxy", "destination is the pool's own loopback: "
	switch {
	case errors.Is(cause, errLinkLocalOrMetadata):
		why, reason = "is a link-local address or a cloud's metadata address, which no sandbox reaches through its proxy", "destination is a link-local or metadata address: "
	case errors.Is(cause, errPrivateDestination):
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
		Admission:            meta.admission,
	})
	meta.span.End()
	return resp
}

// closeConnectionsMadeUnderOldRule closes the upstream connections made before
// the destination rule changed, busy ones too, and the pooled ones of every
// transport, so the rule just applied decides the next request.
func (h *httpProxy) closeConnectionsMadeUnderOldRule() {
	h.destinations.closeStale()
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
