package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/hostport"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/cache"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"github.com/elazarl/goproxy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type httpProxy struct {
	proxy *goproxy.ProxyHttpServer
	// destinations dials every upstream a client's request goes to, and
	// refuses the pool's own loopback (destinationDialer).
	destinations *destinationDialer
	// dialUpstream dials an address through the upstream proxy, when one
	// is configured for it: via is false when the address goes direct.
	dialUpstream func(ctx context.Context, addr string) (conn net.Conn, via bool, err error)
	certs        *CertificateBundle
	filter       *filter.Filter
	// gateways is each client's gateways (ADR 26-10-16-470), replaced whole
	// by ApplyConfig.
	gateways map[string]*gateway.Table
	// resolver is how a gateway's header values are asked of the control
	// plane, and gatewayValues what it answered; nil asks nothing.
	resolver      SecretResolver
	gatewayValues *gatewayValues
	// swapper is the proxy's one Swapper, set at construction and
	// reconfigured in place (ADR 26-10-14-482 §1); nil swaps nothing.
	swapper       *secrets.Swapper
	cache         *cache.Cache
	audit         *audit.Recorder
	mitmConnect   *goproxy.ConnectAction
	rejectConnect *goproxy.ConnectAction
	// reports carries a refused credential back to the resolver; see
	// credentialreport.go.
	reports *credentialReporter
	mu      sync.RWMutex
	// servers are the servers of the client connections being served, which
	// a drain tells to stop keeping connections alive; draining says one
	// has begun. Both under mu.
	servers  map[*http.Server]struct{}
	draining bool
	// trusts is the pins in force (ADR 0149), replaced whole by ApplyConfig.
	trusts *trustTable
	// h2c is the transport for requests the sandbox sent as cleartext HTTP/2;
	// see cleartextHTTP2Transport.
	h2c *http.Transport
	// poolHosts answers the hosts the pool serves its sandboxes itself — its
	// Git origins and its bundle assets; nil answers none. Set once, before
	// the proxy serves.
	poolHosts *poolHosts
	// recording counts the exchanges whose row is written when their body
	// stream finishes, which can be after the goroutine serving the
	// connection has moved on (an upgrade's relay, an h2 stream).
	// Server.Close waits for it before it closes the recorder.
	recording inFlight
}

type requestMeta struct {
	ctx      context.Context
	span     trace.Span
	start    time.Time
	client   clientIdentity
	cacheHit bool
	// upgradeOffers is the sanitized handshake as the client offered it.
	upgradeOffers []string
	// inspect is the upgrade request a WebSocket route of the client's
	// credentials covers, whose connection's messages are inspected
	// (planInspection); nil for every other request.
	inspect *upgradeContext
	// poolHost is the pool host that answered the request (servePoolHost),
	// whose response is never cached, and whose body is not spooled when
	// the host's bodies are unspooled.
	poolHost *poolHost
	// answered is a request the proxy refused and answered itself, and has
	// already recorded as blocked. Its response is the proxy's own, so the
	// response path neither records it again nor treats it as the upstream's
	// word on a credential.
	answered bool
	// admission is the room reserved for the request's audit rows (admit), nil
	// until it is admitted. The response path releases it once the exchange
	// has ended: goproxy runs that path for every request, the ones answered
	// before they were sent included.
	admission  *audit.Admission
	cacheKey   string
	cacheError string
	// gateway is the gateway the request falls under (ADR 26-10-16-470), and
	// the applied fields its name, match, and the headers it touches, for the
	// audit row; forwardedURL is where it sent the request.
	gateway *appliedGateway
	// credentialWithheld is a swapped credential the gateway removed or
	// replaced before sending (appliedGateway.withholds).
	credentialWithheld   bool
	appliedRuleID        string
	appliedPattern       string
	appliedHeaders       []string
	forwardedURL         string
	requestBodyRecord    *audit.BodyRecord
	requestBodySpool     *audit.BodySpool
	requestBodyError     string
	requestBodyCloseOnce sync.Once
	requestBodyBytes     int64
	swappedHeaders       []string
	// swappedSecretIDs names the secrets this request carried (ADR
	// 26-10-01-240). The unauthorized retry (ADR 0059) does not add to it: it
	// re-swaps the same sentinels, which stand for the same secrets, and the
	// 401 and the retry are audited as two rows off this one meta — so
	// writing the retry's result here would backdate it onto the 401's row,
	// which is written after the retry is chosen.
	swappedSecretIDs []string
	// raw is what the request spent of raw bindings (rawwatch.go), and
	// rawSet the client's raw values, which span attributes are redacted of.
	raw rawSpend
	// bodyWatched is a body judged for raw values as it is sent
	// (rawBodyWatch), whose refusal can leave a row of its own.
	bodyWatched bool
	rawSet      *secrets.RawSet
	// swappedSentinels is which sentinels this request carried, kept beside the
	// header names they were found in because a rejection has to name the
	// credential and a header name cannot (ADR 0132 §1).
	swappedSentinels []string
	// reportSentinels is the subset of swappedSentinels this request answers
	// for, and the only ones a refusal or an acceptance of it is reported
	// against (ADR 26-10-13-595). The retry does not rewrite it: it goes to the
	// same URL with the same sentinels.
	reportSentinels []string
	// refusing is, for the reportSentinels whose harness declared them on
	// this request, the statuses besides 401 that mean the upstream refused
	// it (secrets.Result.Refusing, ADR 26-12-01-379 §2). Like reportSentinels,
	// the retry does not rewrite it.
	refusing map[string][]int
	// generations is the value generation each swapped sentinel's value was
	// (secrets.Result.Generations), what a report about it names. A retry
	// replaces it with the one the retry sent.
	generations map[string]string
	auditURL    string
	// preSwapHeader is the request's headers as the sandbox sent them, with the
	// sentinels still in place. It is what a retry re-swaps from; re-swapping
	// the outbound headers would look for a sentinel that is no longer there.
	preSwapHeader http.Header
	// preSwapBody is the request body as the sandbox sent it, sentinels in
	// place, when a value was swapped into it at a body place: what the
	// audit spools in place of the body that was sent.
	preSwapBody []byte
	// exchange is a request that trades a swapped credential for whatever
	// the upstream answers — one a value was swapped into at a body place, or
	// any swapped request of a client whose swaps are exchanges
	// (SecretClient.Exchanges) — so its response body is never spooled, and
	// its response headers are redacted (ADR 26-11-11-080 §9).
	exchange bool
	// echoes are the forms of the values swapped into the request
	// (secrets.Result.Echoes), the first attempt's and a retry's. An
	// upgrade's capture keeps them out of everything the connection carries
	// afterwards: an origin may repeat its handshake's credential in a
	// message. They are never written anywhere.
	echoes [][]byte
	// retryBody holds the request body when the request is eligible for an
	// unauthorized retry, which is the only reason it is in memory at all.
	retryBody []byte
	// retryCopy is what a body of undeclared length leaves behind as it is
	// sent, for a retry to resend once it has all been sent; see
	// bufferRetryBody.
	retryCopy *retainedBody
	retryable bool
	retried   bool
	// trust is the client's pin for this request's endpoint, when it holds
	// one: the request goes out on the trust's own transport.
	trust *pinnedTrust
}

type responseStream struct {
	source       io.ReadCloser
	req          *http.Request
	meta         *requestMeta
	audit        *audit.Recorder
	cacheStore   *cache.StreamingPut
	cacheMatcher *cache.Matcher
	// cacheBody records the body as a reference to its cache entry, the one
	// served on a hit or being stored on a miss, rather than as a spool file.
	cacheBody    bool
	bodyRecord   *audit.BodyRecord
	bodySpool    *audit.BodySpool
	bodyError    string
	status       int
	headers      http.Header
	finalizeOnce sync.Once
	sawEOF       bool
	bytesRead    int64
	// recording is released once the row is recorded; nil tracks nothing.
	recording *inFlight
}

type upgradedResponseStream struct {
	source io.ReadWriteCloser
	// inspect enforces credentials in the client's messages on a connection
	// a WebSocket route covers (wsinspect.go); nil copies both directions
	// unchanged.
	inspect      *messageInspector
	req          *http.Request
	meta         *requestMeta
	audit        *audit.Recorder
	stream       *audit.StreamSession
	streamRecord *audit.StreamRecord
	status       int
	headers      http.Header
	upgradeType  string
	finalizeOnce sync.Once
	// recording is released once the row is recorded; nil tracks nothing.
	recording *inFlight
	c2sBytes  atomic.Int64
	s2cBytes  atomic.Int64
	// finished is set once the stream's row is written: nothing the client
	// sends after it is recorded, so nothing after it is sent.
	finished atomic.Bool
}

// connectTunnel is the CONNECT a MITM'd request arrived through. goproxy
// hands the CONNECT's UserData to the context of every request read from the
// tunnel, which is how the request handler knows the tunnel's authority and
// the client that opened it: a request read from the tunnel has a context of
// its own, without the connection's.
type connectTunnel struct {
	authority string
	client    clientIdentity
}

// misdirected reports whether req names a host other than the tunnel's. The
// tunnel's host is where the request goes (its port too for what pin covers);
// policy — the filter, gateway matching, and the secret swap — judges the Host
// header. A request whose Host names another host would have a credential
// bound to that host sent to the tunnel's.
func (t *connectTunnel) misdirected(req *http.Request) bool {
	want := hostscope.Normalize(t.authority)
	return hostscope.Normalize(req.Host) != want || hostscope.Normalize(req.URL.Host) != want
}

// pin sends an HTTP/1 origin-form request ("GET /path") to the tunnel's
// authority, port included. goproxy since v1.9.4 builds such a request's URL
// from its own Host header instead (elazarl/goproxy#799), so a request inside
// a CONNECT to host:443 naming Host: host:22 would go to port 22, and one
// naming host:80 would skip the upgrade to TLS below. misdirected holds the
// hostname to the tunnel's; this holds the port. An absolute-form URL and an
// h2 :authority keep the port they name, as they always did.
func (t *connectTunnel) pin(req *http.Request) {
	if req.ProtoMajor != 1 || !strings.HasPrefix(req.RequestURI, "/") {
		return
	}
	req.URL.Host = t.authority
}

// upgrade sends a plaintext request for port 443 inside a tunnel upstream
// over TLS. Zig's HTTP client (ziglang/zig#19878) opens a CONNECT to :443
// through an https_proxy and then speaks plaintext HTTP inside it; the origin
// would otherwise receive plain HTTP on its TLS port. It reports whether it
// did. A request's URL port is where it goes; one that names none — an
// absolute-form URL, an h2c :authority — goes to the tunnel's. One that
// names another port stays plaintext.
func (t *connectTunnel) upgrade(req *http.Request) bool {
	if req.URL.Scheme != "http" {
		return false
	}
	port := req.URL.Port()
	if port == "" {
		_, port, _ = net.SplitHostPort(t.authority)
	}
	if port, _ = hostport.Port(port); port != "443" {
		return false
	}
	req.URL.Scheme = "https"
	return true
}

type requestBodyStream struct {
	source io.ReadCloser
	meta   *requestMeta
}

// maxResponseHeaderBytes bounds the response headers the proxy reads from an
// origin, over HTTP/1.1 and HTTP/2 alike: Go's own bound for a server reading
// a request's, well under its 10 MB for a client reading a response's. An
// origin sending more is answered as one that failed.
const maxResponseHeaderBytes = http.DefaultMaxHeaderBytes

func newHTTPProxy(certs *CertificateBundle, flt *filter.Filter, gateways map[string]*gateway.Table, resolver SecretResolver, swapper *secrets.Swapper, c *cache.Cache, recorder *audit.Recorder) *httpProxy {
	p := goproxy.NewProxyHttpServer()
	p.Verbose = false
	enableHTTP2(p)
	h := &httpProxy{
		proxy: p, certs: certs, filter: flt, gateways: gateways, resolver: resolver, gatewayValues: newGatewayValues(),
		swapper: swapper, cache: c, audit: recorder,
		destinations: &destinationDialer{},
	}
	// Every upstream a client's request goes to is dialed here, the upstream
	// proxy's hop aside (applyUpstreamProxy). The pinned and h2c transports
	// are clones of this one, so they dial the same way.
	p.Tr.DialContext = h.destinations.DialContext
	// An origin's response headers are read whole into memory and recorded,
	// and a sandbox can control an origin: without a bound of its own the
	// transport takes Go's 10 MB.
	p.Tr.MaxResponseHeaderBytes = maxResponseHeaderBytes
	// goproxy's constructor points ConnectDial at HTTPS_PROXY on its own,
	// ignoring NO_PROXY. This proxy decides its upstream itself
	// (applyUpstreamProxy), so a passthrough tunnel (ADR 26-10-31-819) to an
	// exempt destination is dialed directly, by the destination dialer.
	p.ConnectDial = nil
	h.reports = newCredentialReporter(swapper.Report)
	h.setupMITM()
	h.setupHandlers()
	return h
}

func (h *httpProxy) setPolicy(flt *filter.Filter, gateways map[string]*gateway.Table) {
	h.mu.Lock()
	h.filter = flt
	h.gateways = gateways
	h.mu.Unlock()
	h.gatewayValues.retain(gateways)
}

func (h *httpProxy) policy() *filter.Filter {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.filter
}

func (h *httpProxy) setupMITM() {
	tlsConfig := func(host string, proxyCtx *goproxy.ProxyCtx) (*tls.Config, error) {
		var clientID string
		if proxyCtx != nil {
			clientID = requestClient(proxyCtx.Req, proxyCtx.UserData).ID
		}
		// The leaf names the host the client asked for (hostscope.Host),
		// which it verifies the leaf against: a fully qualified name
		// (CONNECT host.:443) gets a leaf for host, since a dNSName SAN never
		// carries the trailing dot (RFC 5280) and a strict verifier refuses
		// one that does, but an address is not read as policy reads it, since
		// a NAT64 address is not equal to the IPv4 address it embeds (#2021).
		cert, err := h.certs.SignHost(clientID, hostscope.Host(host))
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			Certificates:       []tls.Certificate{cert},
			InsecureSkipVerify: true, //nolint:gosec // Required: MITM re-encrypts upstream TLS.
			MinVersion:         tls.VersionTLS12,
		}, nil
	}
	h.mitmConnect = &goproxy.ConnectAction{Action: goproxy.ConnectMitm, TLSConfig: tlsConfig}
	h.rejectConnect = &goproxy.ConnectAction{Action: goproxy.ConnectReject}
}

// deniedHostResponse is the 403 for a host the client's egress policy
// denies, over CONNECT or plain HTTP alike, saying why as the audit does.
func deniedHostResponse(req *http.Request, authority string) *http.Response {
	return refusalResponse(req, http.StatusForbidden,
		"blocked by proxy: host denied: "+hostscope.Normalize(authority)+" is not allowed by this sandbox's egress policy")
}

// paddedPortReason is the audit reason for an authority whose port is not
// written as its number.
const paddedPortReason = "port not written as its number"

// requestHeadersTooLargeReason is the audit reason for a request whose
// headers are past what its audit row keeps (audit.Recorder.RequestHeadersFit),
// and requestHeadersTooLargeMessage what the client is answered.
const (
	requestHeadersTooLargeReason  = "request headers too large to audit"
	requestHeadersTooLargeMessage = "request header fields too large: every header a request sends through this proxy is recorded, " +
		"and these are past what a record keeps; send smaller headers"
)

// nonASCIIHostReason is the audit reason for an authority whose host is not
// written in ASCII.
const nonASCIIHostReason = "host not written in ASCII"

// authorityRefusal is why authority is refused before any policy reads it,
// and the message the client is answered with; "" when it is written the one
// way every reader of it agrees on.
//
// A port is written as its number, the one way hostport.Port writes it:
// decimal, without a sign or a leading zero. Go dials `h:0443`, `h:+443` and
// `h:` as port 443 (the last by the scheme's default), while every rule keyed
// by a port reads the string, so a gateway, a trust pin or the tunnel's TLS
// upgrade would read another port and be stepped around (#2470).
//
// A host is written in ASCII. Policy reads a host that is not as Go's
// transport maps it before a direct dial (hostscope.Normalize: `ｅxample.com`
// is example.com), but what is sent on is not mapped so: net/http hands an
// upstream proxy the host's plain punycode (`xn--xample-hy68a.com`, a name
// anyone can register), and a CONNECT or SOCKS destination is dialed or
// handed on as written. An entry for example.com would admit a request that
// reaches another host. A client names an internationalized host in its
// punycode form, as curl, browsers and Go's own client do (#2491).
func authorityRefusal(authority string) (reason, message string) {
	if !hostInASCII(authority) {
		return nonASCIIHostReason, "bad request: the host in " + strconv.QuoteToASCII(authority) +
			" is not written in ASCII; write an internationalized name in its punycode (xn--) form"
	}
	i := strings.LastIndexByte(authority, ':')
	if i < 0 || i < strings.LastIndexByte(authority, ']') {
		return "", ""
	}
	port := authority[i+1:]
	if canonical, ok := hostport.Port(port); ok && canonical == port {
		return "", ""
	}
	return paddedPortReason, "bad request: the port in " + authority + " is not written as a plain number; write it without a sign or leading zeros"
}

// hostInASCII reports whether every byte of host is ASCII.
func hostInASCII(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func (h *httpProxy) setupHandlers() {
	h.proxy.OnRequest().HandleConnectFunc(func(host string, proxyCtx *goproxy.ProxyCtx) (*goproxy.ConnectAction, string) {
		ctx := context.Background()
		if proxyCtx != nil && proxyCtx.Req != nil {
			ctx = proxyCtx.Req.Context()
		}
		ctx, span := proxyTracer().Start(ctx, "proxy.http.connect", trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("proxy.http.connect_host", host)),
		)
		defer span.End()
		var req *http.Request
		if proxyCtx != nil {
			req = proxyCtx.Req
		}
		client := requestClient(req, nil)
		flt := h.policy()
		if proxyCtx != nil {
			proxyCtx.UserData = &connectTunnel{authority: host, client: client}
		}
		// A connection the proxy cannot name is refused outright: an empty
		// ID is absent from every allow list, which reads as unrestricted.
		if client.ID == "" {
			span.SetAttributes(attribute.Bool("proxy.blocked", true))
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:       ctx,
				Time:          time.Now().UTC(),
				Method:        http.MethodConnect,
				Host:          host,
				URL:           host,
				Status:        http.StatusForbidden,
				Blocked:       true,
				BlockedReason: unidentifiedClientReason,
			})
			if proxyCtx != nil && proxyCtx.Req != nil {
				//nolint:bodyclose // Handed to goproxy, which writes it to the client and closes it.
				proxyCtx.Resp = unidentifiedClientResponse(proxyCtx.Req)
				proxyCtx.Resp.Close = true
			}
			return h.rejectConnect, host
		}
		if reason, message := authorityRefusal(host); reason != "" {
			span.SetAttributes(append(clientAttrs(client), attribute.Bool("proxy.blocked", true))...)
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:       ctx,
				Time:          time.Now().UTC(),
				ClientID:      client.ID,
				ClientSubject: client.Subject,
				ClientSerial:  client.Serial,
				Method:        http.MethodConnect,
				Host:          host,
				URL:           host,
				Status:        http.StatusBadRequest,
				Blocked:       true,
				BlockedReason: reason,
			})
			if proxyCtx != nil && proxyCtx.Req != nil {
				//nolint:bodyclose // Handed to goproxy, which writes it to the client and closes it.
				proxyCtx.Resp = refusalResponse(proxyCtx.Req, http.StatusBadRequest, message)
				proxyCtx.Resp.Close = true
			}
			return h.rejectConnect, host
		}
		if !h.audit.RequestLineFits(client.ID, http.MethodConnect, host) {
			span.SetAttributes(append(clientAttrs(client), attribute.Bool("proxy.blocked", true))...)
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:       ctx,
				Time:          time.Now().UTC(),
				ClientID:      client.ID,
				ClientSubject: client.Subject,
				ClientSerial:  client.Serial,
				Method:        http.MethodConnect,
				Host:          host,
				URL:           host,
				Status:        http.StatusRequestURITooLong,
				Blocked:       true,
				BlockedReason: requestLineTooLongReason,
			})
			if proxyCtx != nil && proxyCtx.Req != nil {
				//nolint:bodyclose // Handed to goproxy, which writes it to the client and closes it.
				proxyCtx.Resp = refusalResponse(proxyCtx.Req, http.StatusRequestURITooLong, requestLineTooLongMessage)
				proxyCtx.Resp.Close = true
			}
			return h.rejectConnect, host
		}
		// The gate host and the pool's own hosts are intercepted whatever the
		// allowlist says: none reaches the internet, and what may reach them
		// is the gate's, or the pool listener's, to decide.
		if h.swapper.IsGate(host) || h.poolHosts.answering(host) != nil {
			return h.mitmConnect, host
		}
		if !flt.AllowHostForClient(host, client.ID) {
			span.SetAttributes(append(clientAttrs(client), attribute.Bool("proxy.blocked", true))...)
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:       ctx,
				Time:          time.Now().UTC(),
				ClientID:      client.ID,
				ClientSubject: client.Subject,
				ClientSerial:  client.Serial,
				Method:        http.MethodConnect,
				Host:          host,
				URL:           host,
				Status:        http.StatusForbidden,
				Blocked:       true,
				BlockedReason: "host denied",
			})
			// goproxy writes Resp before it closes a rejected CONNECT; without
			// one it hangs up, and the program sees only a closed connection.
			// The connection still closes after it, so the answer says so.
			if proxyCtx != nil && proxyCtx.Req != nil {
				//nolint:bodyclose // Handed to goproxy, which writes it to the client and closes it.
				proxyCtx.Resp = deniedHostResponse(proxyCtx.Req, host)
				proxyCtx.Resp.Close = true
			}
			return h.rejectConnect, host
		}
		// A host the client's passthrough names is spliced unread (ADR
		// 26-10-31-819); it was allowed above, which passthrough never
		// decides.
		if entry, ok := flt.PassthroughForClient(host, client.ID); ok && !h.internalHost(host) {
			span.SetAttributes(attribute.Bool("proxy.http.passthrough", true), attribute.String("proxy.http.passthrough_entry", entry))
			return h.passthroughConnect(entry), host
		}
		return h.mitmConnect, host
	})

	h.proxy.OnRequest().DoFunc(func(req *http.Request, ctx *goproxy.ProxyCtx) (*http.Request, *http.Response) {
		client := requestClient(req, ctx.UserData)
		traceCtx, span := proxyTracer().Start(req.Context(), "proxy.http.request", trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(append(clientAttrs(client),
				attribute.String("http.request.method", req.Method),
				attribute.String("url.full", h.traceURL(req, client.ID)),
				attribute.String("server.address", req.Host),
			)...),
		)
		*req = *req.WithContext(traceCtx)
		meta := &requestMeta{ctx: traceCtx, span: span, start: time.Now(), client: client}
		tunnel, _ := ctx.UserData.(*connectTunnel)
		ctx.UserData = meta
		// Every request leaves through roundTrip, which picks the transport a
		// pin calls for and answers a refused upstream certificate itself.
		ctx.RoundTripper = goproxy.RoundTripperFunc(h.roundTrip)

		// A request line goproxy could make no URL of — "PRI *", an HTTP/2
		// preface it did not take for one — names nowhere to send anything,
		// and everything below reads the URL. goproxy since v1.9.4 closes the
		// tunnel on such a line before any handler runs, but a nil URL here
		// would panic in a goroutine with no recover and take the whole proxy
		// down, so it is answered rather than trusted never to arrive.
		if req.URL == nil {
			meta.answered = true
			resp := refusalResponse(req, http.StatusBadRequest, "bad request: the request line names no URL")
			span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
			span.End()
			resp.Close = true
			return req, resp
		}

		// Fail closed, as the CONNECT handler does: a request the proxy
		// cannot name a client for is held to no allow list.
		if client.ID == "" {
			meta.answered = true
			resp := unidentifiedClientResponse(req)
			span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:        traceCtx,
				Time:           time.Now().UTC(),
				Method:         req.Method,
				URL:            requestURL(req),
				Host:           req.Host,
				Status:         resp.StatusCode,
				Blocked:        true,
				BlockedReason:  unidentifiedClientReason,
				RequestHeaders: req.Header,
			})
			span.End()
			resp.Close = true
			return req, resp
		}

		// Before anything reads the host: where the request goes (its URL)
		// and what policy judges (its Host) are each one host in ASCII and
		// one port.
		for _, authority := range []string{req.URL.Host, req.Host} {
			reason, message := authorityRefusal(authority)
			if reason == "" {
				continue
			}
			meta.answered = true
			resp := refusalResponse(req, http.StatusBadRequest, message)
			span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:        traceCtx,
				Time:           time.Now().UTC(),
				ClientID:       client.ID,
				ClientSubject:  client.Subject,
				ClientSerial:   client.Serial,
				Method:         req.Method,
				URL:            requestURL(req),
				Host:           req.Host,
				Status:         resp.StatusCode,
				Blocked:        true,
				BlockedReason:  reason,
				RequestHeaders: req.Header,
			})
			span.End()
			resp.Close = true
			return req, resp
		}

		// Every header a request sends is in its row, so one whose headers
		// are past what a row keeps is refused, not sent: cut, the row would
		// leave out what the sandbox chose to have left out (#2567).
		if !h.audit.RequestHeadersFit(client.ID, req.Header) {
			meta.answered = true
			resp := refusalResponse(req, http.StatusRequestHeaderFieldsTooLarge, requestHeadersTooLargeMessage)
			span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:        traceCtx,
				Time:           time.Now().UTC(),
				ClientID:       client.ID,
				ClientSubject:  client.Subject,
				ClientSerial:   client.Serial,
				Method:         req.Method,
				URL:            requestURL(req),
				Host:           req.Host,
				Status:         resp.StatusCode,
				Blocked:        true,
				BlockedReason:  requestHeadersTooLargeReason,
				RequestHeaders: req.Header,
			})
			span.End()
			return req, resp
		}

		meta.upgradeOffers = dropHopByHopHeaders(req)

		// Go's HTTP/2 server gives a request with no body a Body that is not
		// http.NoBody, and Go's client sends such a Body as a chunked one of
		// unknown length. goproxy corrects this only for a request it forwards
		// itself, and the gate and the pool hosts are answered from here (#2763).
		if req.ContentLength == 0 {
			req.Body = http.NoBody
		}

		if tunnel != nil {
			// A request with no Host (HTTP/1.0) is for the tunnel's host; say
			// so, or policy would judge it by an empty name.
			if req.Host == "" {
				req.Host = tunnel.authority
			}
			tunnel.pin(req)
			if tunnel.upgrade(req) {
				span.SetAttributes(
					attribute.Bool("proxy.http.tunnel_upgraded", true),
					attribute.String("user_agent.original", req.UserAgent()),
					attribute.String("url.full", h.traceURL(req, client.ID)),
				)
			}
			if tunnel.misdirected(req) {
				meta.answered = true
				resp := refusalResponse(req, http.StatusMisdirectedRequest,
					fmt.Sprintf("misdirected: this tunnel is to %s; its requests must name that host", tunnel.authority))
				span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
				h.audit.RecordHTTP(audit.HTTPEvent{
					Context:        traceCtx,
					Time:           time.Now().UTC(),
					ClientID:       client.ID,
					ClientSubject:  client.Subject,
					ClientSerial:   client.Serial,
					Method:         req.Method,
					URL:            requestURL(req),
					Host:           req.Host,
					Status:         resp.StatusCode,
					Blocked:        true,
					BlockedReason:  "host is not the tunnel's",
					RequestHeaders: req.Header,
				})
				span.End()
				return req, resp
			}
		}

		// The row keeps the whole URL of a request that is sent, so one it
		// could not keep whole is refused, as oversized headers are above.
		if !h.audit.RequestLineFits(client.ID, req.Method, requestURL(req)) {
			resp := refusalResponse(req, http.StatusRequestURITooLong, requestLineTooLongMessage)
			h.refuseUnsent(req, meta, resp, requestLineTooLongReason)
			return req, resp
		}

		if swapper := h.swapper; swapper.IsGate(req.Host) {
			return req, h.serveGate(req, meta, client, swapper)
		}
		// The pool's own hosts: never the internet's, and never the
		// allowlist's to refuse, like the gate host above.
		if poolHost := h.poolHosts.answering(req.Host); poolHost != nil {
			return req, h.servePoolHost(req, meta, client, poolHost)
		}

		// Every policy judges the request as the sandbox sent it; a gateway
		// is only how it is forwarded (ADR 26-10-16-470 §3).
		if !h.policy().AllowHostForClient(req.Host, client.ID) {
			meta.answered = true
			resp := deniedHostResponse(req, req.Host)
			span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
			h.audit.RecordHTTP(audit.HTTPEvent{
				Context:        traceCtx,
				Time:           time.Now().UTC(),
				ClientID:       client.ID,
				ClientSubject:  client.Subject,
				ClientSerial:   client.Serial,
				Method:         req.Method,
				URL:            requestURL(req),
				Host:           req.Host,
				Status:         resp.StatusCode,
				Blocked:        true,
				BlockedReason:  "host denied",
				RequestHeaders: req.Header,
			})
			span.End()
			return req, resp
		}
		// A raw secret is judged on the request as the sandbox sent it, before
		// a cache may answer it or a gateway forward it (ADR 26-10-27-840).
		if refused := h.watchRaw(req, meta, client); refused != nil {
			span.End()
			return req, refused
		}
		endpoint := requestEndpoint(req)
		applied, viaGateway, err := h.matchGateway(req, client.ID)
		if err != nil {
			meta.recordGateway(applied)
			resp := h.refuseGateway(req, meta, client, http.StatusBadRequest,
				fmt.Sprintf("gateway: %s: the request's %v, which a server could read as another path", applied.route.Name, err))
			return req, resp
		}
		if viaGateway {
			meta.recordGateway(applied)
			if !h.audit.RequestLineFits(client.ID, req.Method, meta.forwardedURL) {
				return req, h.refuseGateway(req, meta, client, http.StatusRequestURITooLong,
					fmt.Sprintf("gateway: %s: the method and the URL it forwards to are together longer than 16 KiB", applied.route.Name))
			}
			// The pin that matters is the one for where the request goes.
			endpoint = requestEndpoint(&http.Request{URL: applied.forwarded})
		}
		meta.trust = h.trustTable().lookup(client.ID, endpoint, time.Now())

		// A gateway's response is not cached: it is the gateway's, which the
		// project can change or remove, and a key made from what the sandbox
		// sent would outlive either.
		//
		// Nor is one that carried a raw secret (ADR 26-10-27-840): its key
		// and the entry's metadata are on the pool's disk.
		if matcher := h.cache.Matcher(); !viaGateway && !meta.raw.carried.Load() && matcher != nil && matcher.ShouldCache(req) {
			key := matcher.GenerateKey(req)
			meta.cacheKey = key
			lookupCtx, lookupSpan := proxyTracer().Start(traceCtx, "proxy.cache.lookup",
				trace.WithAttributes(attribute.String("proxy.cache.key", meta.rawSet.Redact(key))),
			)
			if entry, err := h.cache.Get(key); err == nil {
				lookupSpan.SetAttributes(attribute.Bool("proxy.cache.hit", true))
				lookupSpan.End()
				meta.ctx = lookupCtx
				// A hit is always a 200 with a body, answering a GET.
				resp := cache.RestoreResponse(entry, req)
				if refused := h.admit(req, meta); refused != nil {
					_ = resp.Body.Close()
					return req, refused
				}
				meta.cacheHit = true
				span.SetAttributes(attribute.Bool("proxy.cache.hit", true), attribute.Int("http.response.status_code", resp.StatusCode))
				// The cache entry is the recorded body: spooling it again
				// would write a second copy of every blob on every hit (ADR
				// 26-10-08-698 §1).
				resp.Body = &responseStream{
					source:    resp.Body,
					req:       req,
					meta:      meta,
					audit:     h.audit,
					cacheBody: true,
					status:    resp.StatusCode,
					headers:   resp.Header.Clone(),
					recording: h.recording.add(),
				}
				return req, resp
			} else if !errors.Is(err, cache.ErrMiss) {
				meta.cacheError = err.Error()
			}
			lookupSpan.SetAttributes(attribute.Bool("proxy.cache.hit", false))
			lookupSpan.End()
		}

		if refused := h.swapSecrets(req, meta, client); refused != nil {
			span.End()
			return req, refused
		}
		if viaGateway {
			if refused := h.resolveGateway(req, meta, client, applied); refused != nil {
				return req, refused
			}
			// A credential the gateway removes or replaces never reaches the
			// upstream, so its answer is no evidence about it: neither retried
			// on a 401 nor reported either way.
			if applied.withholds(meta.swappedHeaders) {
				meta.credentialWithheld = true
				meta.reportSentinels = nil
				meta.refusing = nil
			}
		}
		// Last, so that what policy refuses never takes the room of what is
		// sent.
		if refused := h.admit(req, meta); refused != nil {
			return req, refused
		}
		h.bufferRetryBody(req, meta)
		h.captureRequestBody(req, meta)
		return req, nil
	})

	h.proxy.OnResponse().DoFunc(func(resp *http.Response, ctx *goproxy.ProxyCtx) *http.Response {
		if resp == nil || ctx == nil || ctx.Req == nil {
			return resp
		}
		meta, _ := ctx.UserData.(*requestMeta)
		if meta == nil {
			traceCtx, span := proxyTracer().Start(ctx.Req.Context(), "proxy.http.request", trace.WithSpanKind(trace.SpanKindServer))
			meta = &requestMeta{ctx: traceCtx, span: span, start: time.Now(), client: requestClient(ctx.Req, ctx.UserData)}
		}
		if meta.answered {
			meta.admission.Release()
			return resp
		}
		if meta.cacheHit {
			// Its body stream writes the row and releases the admission.
			return resp
		}
		if retried := h.retryRejectedSwap(resp, ctx, meta); retried != nil {
			resp = retried
			if meta.answered {
				// The retry could not resolve the credential and answered
				// the sandbox itself, already audited.
				meta.admission.Release()
				meta.span.End()
				return resp
			}
		}
		// A swapped credential the upstream took clears a rejection this proxy
		// reported earlier, however the credential came to be fixed —
		// reconfigured, replaced by hand, or rotated upstream. Nothing is sent
		// unless something was reported, so an ordinary working request is
		// silent.
		if len(meta.reportSentinels) > 0 && succeeded(resp.StatusCode) {
			h.reports.accepted(meta.client.ID, ctx.Req.Host, meta.reportSentinels, meta.generations)
		}

		if resp.StatusCode == http.StatusSwitchingProtocols {
			selected, err := selectedUpgradeProtocol(meta.upgradeOffers, resp)
			if err != nil {
				return h.refuseUpgrade(ctx.Req, resp, meta, err.Error())
			}
			body, ok := resp.Body.(io.ReadWriteCloser)
			if !ok {
				return h.refuseUpgrade(ctx.Req, resp, meta, "upstream upgrade did not provide a bidirectional stream")
			}
			upgradedProtocol := strings.ToLower(selected)
			auditProtocol := strings.ToLower(meta.rawSet.Redact(selected))
			auditProtocol = meta.rawSet.Redact(auditProtocol)
			captureProtocol := auditProtocol
			if upgradedProtocol == "websocket" {
				captureProtocol = upgradedProtocol
			}
			if meta.inspect != nil {
				if reason := inspectableUpgrade(ctx.Req, upgradedProtocol, resp); reason != "" {
					return h.refuseUpgrade(ctx.Req, resp, meta, reason)
				}
			}
			removeHopByHopHeaders(resp.Header)
			resp.Header.Set("Connection", "Upgrade")
			resp.Header.Set("Upgrade", selected)
			meta.span.SetAttributes(
				attribute.Bool("proxy.http.upgrade", true),
				attribute.String("proxy.http.upgrade_type", auditProtocol),
				attribute.Int("http.response.status_code", resp.StatusCode),
			)
			streamRecord, stream, err := h.audit.BeginUpgradeStream(meta.client.ID, captureProtocol, strings.Join(resp.Header.Values("Sec-WebSocket-Extensions"), ","), usageFormatOf(h.audit, ctx.Req, meta, true))
			if err != nil {
				meta.cacheError = err.Error()
				recordSpanError(meta.span, err)
			}
			// The handshake's swapped values are kept out of the capture
			// before the connection carries anything: the origin may
			// repeat them in what it sends.
			stream.Redact(meta.echoes)
			upgraded := &upgradedResponseStream{
				source:       body,
				req:          ctx.Req,
				meta:         meta,
				audit:        h.audit,
				stream:       stream,
				streamRecord: streamRecord,
				status:       resp.StatusCode,
				headers:      audit.RedactHeaderValues(resp.Header, meta.echoes),
				upgradeType:  auditProtocol,
				recording:    h.recording.add(),
			}
			if meta.inspect != nil {
				upgraded.inspect = newMessageInspector(h, upgraded, meta.client, *meta.inspect)
			}
			resp.Body = upgraded
			return resp
		}

		if resp.Body == nil || !bodyAllowed(ctx.Req, resp) {
			discardBody(ctx.Req, resp)
			h.audit.RecordHTTP(h.auditEvent(ctx.Req, resp, meta, time.Since(meta.start), false))
			meta.admission.Release()
			meta.span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
			meta.span.End()
			return resp
		}

		var store *cache.StreamingPut
		// A pool host's content is the pool's own, already on its disk: a
		// cache entry would only store it twice.
		if matcher := h.cache.Matcher(); meta.poolHost == nil && !meta.exchange && !meta.raw.carried.Load() && matcher != nil && matcher.ShouldCache(ctx.Req) && matcher.ShouldCacheResponse(resp) {
			key := matcher.GenerateKey(ctx.Req)
			meta.cacheKey = key
			_, cacheSpan := proxyTracer().Start(meta.ctx, "proxy.cache.store.start", trace.WithAttributes(attribute.String("proxy.cache.key", meta.rawSet.Redact(key))))
			var err error
			store, err = h.cache.BeginStreamingPut(key, resp)
			if err != nil {
				meta.cacheError = err.Error()
				recordSpanError(cacheSpan, err)
				store = nil
			}
			cacheSpan.End()
		}
		// A body the cache is storing is recorded by reference to the entry
		// it becomes rather than spooled beside it (ADR 26-10-08-698 §1).
		var (
			bodyRecord *audit.BodyRecord
			bodySpool  *audit.BodySpool
		)
		// Nor is the answer to an exchange: it is a key traded for
		// whatever credential the upstream hands back (ADR 26-11-11-080 §9).
		if store == nil && !meta.exchange && (meta.poolHost == nil || !meta.poolHost.unspooledBodies) {
			var err error
			bodyRecord, bodySpool, err = h.beginResponseBody(meta)
			if err != nil {
				meta.cacheError = err.Error()
				recordSpanError(meta.span, err)
			}
		}
		resp.Body = &responseStream{
			source:       resp.Body,
			req:          ctx.Req,
			meta:         meta,
			audit:        h.audit,
			cacheStore:   store,
			cacheMatcher: h.cache.Matcher(),
			cacheBody:    store != nil,
			bodyRecord:   bodyRecord,
			bodySpool:    bodySpool,
			status:       resp.StatusCode,
			headers:      resp.Header.Clone(),
			recording:    h.recording.add(),
		}
		return resp
	})
}

func (h *httpProxy) auditEvent(req *http.Request, resp *http.Response, meta *requestMeta, duration time.Duration, cacheStored bool) audit.HTTPEvent {
	status := 0
	var headers http.Header
	if resp != nil {
		status = resp.StatusCode
		headers = resp.Header
	}
	responseBytes := int64(0)
	// A HEAD's ContentLength describes the GET it stands in for; nothing of it
	// was relayed.
	if resp != nil && resp.ContentLength > 0 && bodyAllowed(req, resp) {
		responseBytes = resp.ContentLength
	}
	requestBodyFile, requestBodyFormat, requestBodyBytes, requestBodyError := meta.requestBodyMetadata()
	return audit.HTTPEvent{
		Context:              meta.ctx,
		Time:                 time.Now().UTC(),
		ClientID:             meta.client.ID,
		ClientSubject:        meta.client.Subject,
		ClientSerial:         meta.client.Serial,
		Method:               req.Method,
		URL:                  meta.url(req),
		Host:                 req.Host,
		Status:               status,
		Duration:             duration,
		CacheHit:             meta.cacheHit,
		CacheStored:          cacheStored,
		CacheKey:             meta.cacheKey,
		CacheError:           meta.cacheError,
		AppliedRuleID:        meta.appliedRuleID,
		AppliedPattern:       meta.appliedPattern,
		AppliedHeaders:       meta.appliedHeaders,
		ForwardedURL:         meta.forwardedURL,
		SwappedSecretIDs:     meta.spentSecretIDs(),
		RawBindingIDs:        meta.spentRawBindingIDs(),
		RedactRequestHeaders: meta.redactRequestHeaders(),
		RequestHeaders:       req.Header,
		ResponseHeaders:      meta.responseHeaders(headers),
		ResponseBytes:        responseBytes,
		RequestBodyFile:      requestBodyFile,
		RequestBodyFormat:    requestBodyFormat,
		RequestBodyBytes:     requestBodyBytes,
		RequestBodyError:     requestBodyError,
		Admission:            meta.admission,
	}
}

// usageFormat is the usage format the client's routes give a request, as the
// client sent it: a gateway's rewrite is the copy roundTrip sends, never req
// (ADR 26-12-01-953 §3).
func usageFormatOf(recorder *audit.Recorder, req *http.Request, meta *requestMeta, upgrade bool) string {
	return recorder.UsageFormat(meta.client.ID, req.Method, req.Host, meta.url(req), upgrade)
}

// swapSecrets substitutes sentinel placeholder credentials in req for their
// resolved real values and records which header names and URL were affected so
// the audit trail redacts them. The real value is never written to audit.
//
// A request carrying sentinels is authorized first — held to its secrets'
// routes — and one that is not allowed is answered here, with the response
// swapSecrets returns, and never sent. Authorizing before resolving is the
// point: a refused request decrypts nothing, and a value already in the cache
// does not carry a request its routes refuse.
func (h *httpProxy) swapSecrets(req *http.Request, meta *requestMeta, client clientIdentity) *http.Response {
	swapper := h.swapper
	if !swapper.Active(client.ID) {
		return nil
	}
	preURL := requestURL(req)
	_, span := proxyTracer().Start(meta.ctx, "proxy.secret_swap")
	defer span.End()
	preSwapHeader := req.Header.Clone()
	h.planInspection(req, meta, client, preURL)
	readBody := routeBody(req)
	matched, err := swapper.Match(req, client.ID)
	if err != nil {
		span.SetAttributes(attribute.Bool("proxy.secret_swap.authorized", false))
		return h.refuseRoute(req, meta, client, preURL, preSwapHeader, err.Error())
	}
	body, refused := h.matchBody(req, meta, client, preURL, preSwapHeader, readBody)
	if refused != nil {
		span.SetAttributes(attribute.Bool("proxy.secret_swap.authorized", false))
		return refused
	}
	if len(matched) == 0 && body.Empty() {
		span.SetAttributes(attribute.Bool("proxy.secret_swap.swapped", false))
		return nil
	}
	if refused := h.authorizeSwap(req, meta, client, preURL, preSwapHeader, matched, body.Places(), readBody); refused != nil {
		span.SetAttributes(attribute.Bool("proxy.secret_swap.authorized", false))
		return refused
	}
	span.SetAttributes(attribute.Bool("proxy.secret_swap.authorized", true))
	var preSwapQuery string
	if req.URL != nil {
		preSwapQuery = req.URL.RawQuery
	}
	preSwapBody, preSwapLength := req.Body, req.ContentLength
	result := swapper.Apply(meta.ctx, req, client.ID, body)
	if len(result.Errors) > 0 {
		span.SetAttributes(attribute.Int("proxy.secret_swap.errors", len(result.Errors)))
		// Whatever did resolve went into req, which is never sent now: put
		// the sentinels back, in the headers, the query and the body, so
		// nothing past here holds a real value.
		req.Header = preSwapHeader
		if req.URL != nil {
			req.URL.RawQuery = preSwapQuery
		}
		req.Body, req.ContentLength, req.GetBody = preSwapBody, preSwapLength, nil
		return h.refuseUnresolved(req, meta, client, preURL, result.Errors)
	}
	if !result.Swapped() {
		span.SetAttributes(attribute.Bool("proxy.secret_swap.swapped", false))
		return nil
	}
	meta.swappedHeaders = result.Headers
	meta.swappedSecretIDs = result.SecretIDs
	meta.swappedSentinels = result.Sentinels
	meta.reportSentinels = result.Reportable
	meta.refusing = result.Refusing
	meta.generations = result.Generations
	meta.echoes = result.Echoes
	// A query swap rewrote the URL, and a body swap the body, so the retry
	// path — which rebuilds a request from the pre-swap headers — cannot
	// reproduce this request.
	meta.retryable = len(result.QueryParams) == 0 && len(result.BodyPlaces) == 0
	meta.preSwapHeader = preSwapHeader
	if len(result.BodyPlaces) > 0 {
		// The trail keeps the body as the sandbox sent it, with its
		// sentinels, and none of the answer to it (ADR 26-11-11-080 §9).
		meta.preSwapBody = body.Raw()
		meta.exchange = true
	}
	if swapper.Exchanges(client.ID) {
		meta.exchange = true
	}
	if len(result.QueryParams) > 0 {
		// A swapped value now lives in the outbound URL; audit the pre-swap URL
		// so the real value is never persisted. And the response is the
		// credential's exchange, as a body swap's is: an upstream repeats its
		// URL, query and all, in a redirect's Location, a Link header or a
		// body's next page, so none of it is spooled, cached or kept unredacted.
		meta.auditURL = preURL
		meta.exchange = true
	}
	span.SetAttributes(
		attribute.Bool("proxy.secret_swap.swapped", true),
		attribute.Int("proxy.secret_swap.headers", len(result.Headers)),
		attribute.Int("proxy.secret_swap.query_params", len(result.QueryParams)),
		attribute.Int("proxy.secret_swap.body_places", len(result.BodyPlaces)),
		attribute.Bool("proxy.secret_swap.encoded", result.Encoded),
	)
	return nil
}

// refuseUnresolved answers a request carrying a sentinel that could not be
// resolved for any reason but a denial — the control plane unreachable through
// the whole retry window — and never sends it (ADR 26-10-14-482 §2). Sent, the
// sentinel would reach the upstream as a credential it rejects, and a client
// reads a 401 as a dead login; a 503 it reads as an outage, and retries.
func (h *httpProxy) refuseUnresolved(req *http.Request, meta *requestMeta, client clientIdentity, preURL string, errs []string) *http.Response {
	reason := "credential unavailable: " + strings.Join(errs, "; ")
	resp := refusalResponse(req, http.StatusServiceUnavailable,
		"blocked by proxy: the credential this request carries could not be resolved; retry shortly")
	meta.answered = true
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
	h.recordRefusal(req, meta, client, refusalRecord{
		url:    preURL,
		header: req.Header,
		reason: reason,
		status: resp.StatusCode,
	})
	// Wait about as long as the proxy itself just waited.
	retryAfter := int64(math.Ceil(h.swapper.ResolveRetry().Seconds()))
	resp.Header.Set("Retry-After", strconv.FormatInt(retryAfter, 10))
	resp.Header.Set("X-Should-Retry", "true")
	return resp
}

// serveGate answers a request for the gate host, which is never sent to the
// internet (ADR 0140 §2). What the resolver admits is answered by the upstream
// behind the gate and recorded like any exchange, a 502 included when the gate
// fails after letting it in; what it refuses is answered here with a 403 and
// recorded once, as blocked. Nothing is swapped on the way.
func (h *httpProxy) serveGate(req *http.Request, meta *requestMeta, client clientIdentity, swapper *secrets.Swapper) *http.Response {
	if refused := h.admit(req, meta); refused != nil {
		return refused
	}
	admitted, err := swapper.Gate(meta.ctx, secrets.GateRequest{ClientID: client.ID, Request: req})
	var refusal *secrets.GateRefusal
	if err == nil || !errors.As(err, &refusal) {
		if err == nil {
			return admitted.Response
		}
		// Let in, and then the gate failed: the upstream was unreachable, or
		// went quiet after the request went out, and may have acted on it.
		// That is not a refusal, so it is recorded as an ordinary exchange
		// the upstream failed — a 502, by the response path, like any
		// other — and never as a request the proxy refused and did not send.
		return proxyAnswer(req, http.StatusBadGateway, "discobox API unreachable: "+err.Error())
	}
	resp := refusalResponse(req, http.StatusForbidden, "blocked by proxy: "+err.Error())
	meta.answered = true
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
	h.audit.RecordHTTP(audit.HTTPEvent{
		Context:        meta.ctx,
		Time:           time.Now().UTC(),
		ClientID:       client.ID,
		ClientSubject:  client.Subject,
		ClientSerial:   client.Serial,
		Method:         req.Method,
		URL:            requestURL(req),
		Host:           req.Host,
		Status:         resp.StatusCode,
		Blocked:        true,
		BlockedReason:  "gate: " + err.Error(),
		RequestHeaders: req.Header,
		Admission:      meta.admission,
	})
	meta.span.End()
	return resp
}

// matchBody finds the client's sentinels at the body places its routes name
// for req (secrets.Swapper.BodyPlaces), reading the body only when there are
// any of the kind its Content-Type says it is: JSON pointers in a JSON body
// (a Content-Type naming /json or +json), form places in a URL-encoded form
// (every Content-Type application/x-www-form-urlencoded). Any other body —
// an upload, a stream, an upgrade, or a body of the other kind — is sent
// unread on the same route, with nothing in it swapped. A body whose places
// cannot be read for a sentinel is refused here, never sent with one: past
// routeBodyLimit, of undeclared length, in an encoding the proxy cannot
// decode, holding a sentinel without being JSON or a form a place can be read
// in, or holding one at a place under a Content-Encoding, which the proxy
// decodes to read but does not encode again.
func (h *httpProxy) matchBody(req *http.Request, meta *requestMeta, client clientIdentity, preURL string, preSwapHeader http.Header, readBody func() ([]byte, bool)) (secrets.BodyUses, *http.Response) {
	if headerContainsToken(req.Header, "Connection", "Upgrade") || req.Header.Get("Upgrade") != "" {
		return secrets.BodyUses{}, nil
	}
	places := h.swapper.BodyPlaces(meta.ctx, secrets.PlacesRequest{
		ClientID: client.ID,
		Method:   req.Method,
		Host:     req.Host,
		URL:      preURL,
	})
	match := h.swapper.MatchBody
	switch form := func(place string) bool { _, ok := secretroute.FormPlace(place); return ok }; {
	case jsonBody(req.Header):
		places = slices.DeleteFunc(places, form)
	case formBody(req.Header):
		places = slices.DeleteFunc(places, func(place string) bool { return !form(place) })
		match = h.swapper.MatchForm
	default:
		places = nil
	}
	if len(places) == 0 {
		return secrets.BodyUses{}, nil
	}
	body, ok := readBody()
	if !ok {
		return secrets.BodyUses{}, h.refuseRoute(req, meta, client, preURL, preSwapHeader,
			"a route names places in this request's body, which could not be read (too large, of undeclared length, or in an encoding the proxy cannot decode)")
	}
	uses, err := match(client.ID, body, places)
	if err != nil {
		return secrets.BodyUses{}, h.refuseRoute(req, meta, client, preURL, preSwapHeader, err.Error())
	}
	if !uses.Empty() && contentEncoded(req.Header) {
		return secrets.BodyUses{}, h.refuseRoute(req, meta, client, preURL, preSwapHeader,
			"a credential is swapped at a body place only in a body sent without a Content-Encoding")
	}
	return uses, nil
}

// jsonBody reports whether a request says its body is JSON, the only body a
// JSON pointer place is read in.
func jsonBody(header http.Header) bool {
	return slices.ContainsFunc(header.Values("Content-Type"), func(value string) bool {
		value = strings.ToLower(value)
		return strings.Contains(value, "/json") || strings.Contains(value, "+json")
	})
}

// formBody reports whether a request says its body is a URL-encoded form and
// nothing else, the only body a form place is read in: it carries a
// Content-Type, and every one it carries is application/x-www-form-urlencoded,
// parameters aside. An untyped body, which some servers parse as a form and
// others do not, is not read for one.
func formBody(header http.Header) bool {
	values := header.Values("Content-Type")
	return len(values) > 0 && !slices.ContainsFunc(values, func(value string) bool {
		mediaType, _, err := mime.ParseMediaType(value)
		return err != nil || mediaType != "application/x-www-form-urlencoded"
	})
}

// contentEncoded reports whether a request body is sent in a coding other
// than identity.
func contentEncoded(header http.Header) bool {
	return slices.ContainsFunc(header.Values("Content-Encoding"), func(coding string) bool {
		coding = strings.ToLower(strings.TrimSpace(coding))
		return coding != "" && coding != "identity"
	})
}

// refuseRoute answers a request its credentials' routes refuse
// (refusalResponse), recorded once as blocked with the status it was
// answered with, and never sends it.
func (h *httpProxy) refuseRoute(req *http.Request, meta *requestMeta, client clientIdentity, preURL string, preSwapHeader http.Header, reason string) *http.Response {
	resp := refusalResponse(req, http.StatusForbidden, "blocked by proxy: "+reason)
	meta.answered = true
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", resp.StatusCode))
	h.recordRefusal(req, meta, client, refusalRecord{
		url:    preURL,
		header: preSwapHeader,
		reason: "route: " + reason,
		status: resp.StatusCode,
	})
	return resp
}

// proxyAnswer is every answer the proxy writes itself to an HTTP request, in
// the form its client shows an error's text from: a JSON object whose message
// is the text, the shape API clients read an error from (gh prints message;
// #1746, #1770). A plain-text body is shown by none of them, and the sandbox's
// program is almost always an API client. Git is the exception: the
// advertisement of a smart-HTTP fetch or push is
// answered text/plain, which git prints as "remote: <message>". Callers set
// their own headers (Retry-After, UntrustedHostHeader, UpstreamProxyHeader) on
// what it returns.
//
// An answer to a request the proxy refused and never sent goes through
// refusalResponse instead, which also answers a git RPC in git's form.
func proxyAnswer(req *http.Request, status int, message string) *http.Response {
	if service, advertisement := gitSmartRequest(req); service != "" && advertisement {
		return goproxy.NewResponse(req, "text/plain; charset=utf-8", status, message+"\n")
	}
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	// A message quotes paths and names with <, > and &; escaped they would be
	// unreadable in the raw body a client that does not decode it shows.
	encoder.SetEscapeHTML(false)
	//nolint:errchkjson // A struct of one string field; encoding cannot fail.
	_ = encoder.Encode(struct {
		Message string `json:"message"`
	}{message})
	return goproxy.NewResponse(req, "application/json", status, body.String())
}

// refusalResponse is the answer to a request the proxy refused and never
// sent: proxyAnswer's, except that a 403 or a 507 to a git smart-HTTP RPC is
// answered in git's own form (gitRPCRefusal), a 200 whose content says it is
// refused, since git reads no body of any other status. A refusal is recorded
// with the status its response carries, never the one asked for here.
//
// Only a 403, which policy refuses with, and a 507, which the audit limit does
// (admit), become git's form: any other status is part of what the answer
// says, and stays. The unresolved credential's 503 is the outage a client
// retries (ADR 26-10-14-482 §2), an untrusted upstream's 502 with
// UntrustedHostHeader is what discobox-access asks for trust on, and a 421 or
// 400 is the request's own fault. An answer to a request that may have gone
// out (an upstream that failed) keeps its status as well, through proxyAnswer,
// so its audit row never reads as a 200.
func refusalResponse(req *http.Request, status int, message string) *http.Response {
	if status == http.StatusForbidden || status == http.StatusInsufficientStorage {
		if resp := gitRPCRefusal(req, message); resp != nil {
			return resp
		}
	}
	return proxyAnswer(req, status, message)
}

// authorizeSwap asks whether a request may carry the credentials its sentinels
// stand for, and answers it here when it may not. What is asked about is the
// request as the sandbox sent it — nothing has been resolved yet, so it holds
// sentinels and never a credential. An authorizer that cannot answer refuses:
// a credential is resolved only for a request something agreed to.
func (h *httpProxy) authorizeSwap(req *http.Request, meta *requestMeta, client clientIdentity, preURL string, preSwapHeader http.Header, matched []string, places []secrets.Place, readBody func() ([]byte, bool)) *http.Response {
	verdict, err := h.swapper.Authorize(meta.ctx, secrets.AuthorizeRequest{
		ClientID:  client.ID,
		Sentinels: matched,
		Places:    places,
		Method:    req.Method,
		Host:      req.Host,
		URL:       preURL,
		Header:    preSwapHeader,
		Body:      readBody,
	})
	if err == nil && verdict.Allow {
		return nil
	}
	return h.refuseRoute(req, meta, client, preURL, preSwapHeader, refusalReason(verdict, err))
}

// refusalReason is what a refused request is answered with, whichever way the
// ask ended. A verdict that refuses and says nothing still has to say
// something: a refusal nobody can read is indistinguishable from a broken
// credential.
func refusalReason(verdict secrets.Verdict, err error) string {
	switch {
	case err != nil:
		return "the credential's routes could not be read: " + err.Error()
	case verdict.Reason == "":
		return "not a route of this credential"
	default:
		return verdict.Reason
	}
}

// refusalRecord is one refused request as the audit trail keeps it: the URL and
// headers as the sandbox sent them, why it was refused, and the status the
// sandbox actually received.
//
// The status is the caller's because a refusal is not always the answer. A
// first attempt refused before it is sent is answered here (a 403, git's own
// 200, or a 503); a refused retry is not answered at all, and the sandbox
// keeps whatever the upstream already said, so claiming a 403 would put a
// response in the trail that nobody received.
//
// The reason is the row's whole BlockedReason, led by what refused it: "route:"
// for a credential's routes, "raw:" for a raw binding, "credential
// unavailable:" for a sentinel nothing could resolve.
type refusalRecord struct {
	url    string
	header http.Header
	reason string
	status int
}

// recordRefusal writes the blocked row a refusal leaves behind.
func (h *httpProxy) recordRefusal(req *http.Request, meta *requestMeta, client clientIdentity, rec refusalRecord) {
	h.audit.RecordHTTP(audit.HTTPEvent{
		Context:        meta.ctx,
		Time:           time.Now().UTC(),
		ClientID:       client.ID,
		ClientSubject:  client.Subject,
		ClientSerial:   client.Serial,
		Method:         req.Method,
		URL:            rec.url,
		Host:           req.Host,
		Status:         rec.status,
		Blocked:        true,
		BlockedReason:  rec.reason,
		RequestHeaders: rec.header,
		Admission:      meta.admission,
	})
}

// unauthorizedRetryMaxBody bounds what a retryable request holds in memory. A
// body larger than this is streamed as before and its 401 is passed through:
// buffering a request of unbounded size to make a retry possible would trade a
// rare recoverable failure for a common memory one.
const unauthorizedRetryMaxBody = 8 << 20

// bufferRetryBody keeps a swapped request's body so the request can be sent a
// second time if the upstream rejects the credential.
//
// A body of declared length is read into memory before the request goes out,
// and one that does not fit is left streaming and stops the request being
// retryable. A body of undeclared length — a chunked upload, or any HTTP/2
// stream, gRPC's included — is copied as it is sent instead: it may be a
// stream whose sender waits on the response before it sends more, and reading
// it ahead would wait for an end that never comes. Such a request is
// retryable only if all of it was sent, and fit, by the time the 401 came back.
func (h *httpProxy) bufferRetryBody(req *http.Request, meta *requestMeta) {
	if !meta.retryable || req.Body == nil || req.Body == http.NoBody {
		return
	}
	if req.ContentLength < 0 {
		meta.retryCopy = &retainedBody{source: req.Body}
		req.Body = meta.retryCopy
		return
	}
	buffered, err := io.ReadAll(io.LimitReader(req.Body, unauthorizedRetryMaxBody+1))
	if err != nil || int64(len(buffered)) > unauthorizedRetryMaxBody {
		// Hand back exactly what the transport would have read: what came out
		// of the body so far, then the rest of it (or the error it stopped on).
		meta.retryable = false
		req.Body = joinedBody{Reader: io.MultiReader(bytes.NewReader(buffered), req.Body), closer: req.Body}
		return
	}
	_ = req.Body.Close()
	meta.retryBody = buffered
	req.Body = io.NopCloser(bytes.NewReader(buffered))
}

// retainedBody passes a body through while keeping a copy of what passed, up
// to unauthorizedRetryMaxBody. The transport may still be sending it when the
// response arrives, so what it holds is read under its lock.
type retainedBody struct {
	source io.ReadCloser
	mu     sync.Mutex
	kept   []byte
	over   bool
	whole  bool
}

func (b *retainedBody) Read(p []byte) (int, error) {
	n, err := b.source.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 && !b.over {
		if len(b.kept)+n > unauthorizedRetryMaxBody {
			b.over, b.kept = true, nil
		} else {
			b.kept = append(b.kept, p[:n]...)
		}
	}
	if errors.Is(err, io.EOF) && !b.over {
		b.whole = true
	}
	return n, err
}

func (b *retainedBody) Close() error { return b.source.Close() }

// sent returns the whole body once all of it has passed and fit, and false
// while any of it is still to come or it did not fit.
func (b *retainedBody) sent() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept, b.whole
}

// joinedBody re-fronts an already partly-read body without taking ownership of
// closing anything but the original.
type joinedBody struct {
	io.Reader
	closer io.Closer
}

func (b joinedBody) Close() error { return b.closer.Close() }

// retryRejectedSwap sends a request once more when the upstream rejected the
// credential the proxy swapped into it, returning the retry's response or nil
// to keep the original — and reports whatever the attempt settled.
//
// A 401 on a swapped request is not the sandbox's error: the sandbox holds a
// sentinel, which cannot expire, and everything behind it belongs to the
// control plane. It is worth one more attempt because a harness reading that
// 401 will conclude its login is gone — Claude Code clears its credentials file
// and cannot restore it, since the refresh token it holds is a placeholder.
//
// There are exactly two other values to try, and both are tried in the order
// that a rejection makes them likely:
//
//  1. A freshly resolved one. The cached value is stale whenever the control
//     plane rotated the credential and the proxy has not caught up, which is
//     invisible until something 401s on it.
//  2. The value the last rotation displaced, still within its grace. This is
//     the opposite failure: the proxy did catch up, onto a token the upstream
//     has not started honoring yet.
//
// If neither produces a different credential there is nothing new to send, and
// re-sending the rejected one would only spend an upstream request to fail the
// same way.
//
// What the attempt settles is then reported (ADR 0132 §1), and the retry is
// what makes the report worth anything: "the credential was refused" is a
// rotation as often as it is a dead login, and only "the other value was
// refused too" tells them apart. A retry that *works* reports nothing new, and
// only clears an earlier report — that is the blip ADR 0059 is about, and it
// is handled by having handled it.
//
// A status a harness declared refuses its login on this request (its rejection
// scope's statuses, requestMeta.refusing) is retried and reported exactly as a
// 401 is, for the sentinels whose rule declared it (ADR 26-12-01-379 §2):
// Anthropic refuses a revoked OAuth token on /v1/messages with a 403, which
// Claude Code reads as a dead login. A status nobody declared — a 403 is
// elsewhere what the credential may not do — is passed through untouched,
// since a report spends a renewal of a credential nothing showed was dead.
func (h *httpProxy) retryRejectedSwap(resp *http.Response, ctx *goproxy.ProxyCtx, meta *requestMeta) *http.Response {
	if meta.retried {
		return nil
	}
	// refused is the sentinels the first attempt's status is evidence
	// against. Every 401 on a swapped request is retried, reportable or not;
	// another status only where a harness declared it.
	refused := meta.refusedBy(resp.StatusCode)
	if resp.StatusCode != http.StatusUnauthorized && len(refused) == 0 {
		return nil
	}
	rejected := func(host string, outcome secrets.Outcome) {
		h.reports.rejected(meta.client.ID, host, refused, meta.generations, outcome)
	}
	if len(meta.swappedHeaders) == 0 || len(meta.swappedSentinels) == 0 || meta.credentialWithheld {
		// Not a request this proxy put a credential into, or one whose
		// credential a gateway took out before it was sent: the 401 belongs to
		// whatever was sent, and is neither ours to retry nor ours to report.
		return nil
	}
	swapper := h.swapper
	if swapper == nil {
		return nil
	}
	if meta.retryCopy != nil {
		if body, whole := meta.retryCopy.sent(); whole {
			meta.retryBody = body
		} else {
			meta.retryable = false
		}
	}
	// A request that cannot be retried — a body too large to hold or not yet
	// all sent, a swap into the URL — is still a refused credential, and the
	// one thing that can be said about it is that it was refused.
	if !meta.retryable || meta.preSwapHeader == nil {
		rejected(ctx.Req.Host, secrets.OutcomeRejected)
		return nil
	}
	req := ctx.Req
	meta.retried = true

	_, span := proxyTracer().Start(meta.ctx, "proxy.secret_swap.retry")
	defer span.End()

	// A retry carries a credential the first attempt did not, so it is
	// authorized the way the first attempt was: the same derivation, over the
	// request about to be sent, because what the pool holds for the sentinel
	// can have changed in the time the upstream took to refuse.
	//
	// The set comes from Match and not from what the first attempt managed to
	// resolve. The swaps below re-scan every sentinel from scratch, so a
	// sentinel that was denied the first time — and sent as itself — can
	// resolve now, and would otherwise go upstream under a verdict that never
	// named it.
	previous := h.rebuiltRequest(req, meta)
	matched, err := swapper.Match(previous, meta.client.ID)
	var verdict secrets.Verdict
	if err == nil {
		verdict, err = swapper.Authorize(meta.ctx, secrets.AuthorizeRequest{
			ClientID:  meta.client.ID,
			Sentinels: matched,
			Method:    req.Method,
			Host:      req.Host,
			URL:       meta.url(req),
			Header:    meta.preSwapHeader,
			Body:      retryRouteBody(meta.preSwapHeader, meta.retryBody),
		})
	}
	if err != nil || !verdict.Allow {
		// Not an answer to the sandbox: the request has already been sent and
		// answered, so the upstream's own refusal stands. What the refusal owes
		// is the trail — the retry is refused where the first attempt was allowed,
		// which is recorded rather than only traced.
		span.SetAttributes(attribute.Bool("proxy.secret_swap.retry.authorized", false))
		h.recordRefusal(req, meta, meta.client, refusalRecord{
			url:    meta.url(req),
			header: meta.preSwapHeader,
			reason: "route: " + refusalReason(verdict, err),
			// What the sandbox got is the upstream's own answer, which is
			// going down the wire unchanged.
			status: resp.StatusCode,
		})
		rejected(req.Host, secrets.OutcomeRejected)
		return nil
	}

	swapper.Invalidate(meta.client.ID, req.Host)
	resolved := h.rebuiltRequest(req, meta)
	resolvedResult := swapper.Apply(meta.ctx, resolved, meta.client.ID, secrets.BodyUses{})

	// Read the displaced values after the fresh resolve, never before: a
	// denial there drops the displaced value of the sentinel it revoked, and a
	// copy taken earlier would still send it. Invalidate leaves them alone;
	// they outlive the cache entry on purpose.
	previousResult := swapper.ApplyPrevious(previous, meta.client.ID)

	var retryReq *http.Request
	var source string
	var sent secrets.Result
	switch {
	// A fresh resolve that failed transiently for any sentinel would send that
	// sentinel as itself (ADR 26-10-14-482 §2), so it is not a candidate.
	case resolvedResult.Swapped() && len(resolvedResult.Errors) == 0 && !sameHeaderValues(req.Header, resolved.Header, meta.swappedHeaders):
		retryReq, source, sent = resolved, "resolved", resolvedResult
	// The displaced values cover only sentinels that rotated lately. One the
	// first attempt swapped and this cannot would go out as itself, so the
	// previous candidate is sent only when it covers all of them.
	case previousResult.Swapped() && coversAll(previousResult.Sentinels, meta.swappedSentinels) && !sameHeaderValues(req.Header, previous.Header, meta.swappedHeaders):
		retryReq, source, sent = previous, "previous", previousResult
	case len(resolvedResult.Errors) > 0:
		// Nothing to send, and the fresh resolve did not answer: the control
		// plane is unreachable, or did not take the pool's own assertion. The
		// refusal is no verdict from the control plane that the refused value
		// is the credential, so it is not passed through: a harness reads it
		// as a dead login. The sandbox is answered as a request that could not
		// be resolved is, and retries (ADR 26-11-17-078 §2).
		span.SetAttributes(attribute.Bool("proxy.secret_swap.retry.attempted", false))
		// The upstream still refused the value it was sent.
		rejected(req.Host, secrets.OutcomeRejected)
		// The refusal was a real exchange with the upstream and is audited as
		// one; the 503 is audited as a refusal by refuseUnresolved.
		h.audit.RecordHTTP(h.auditEvent(req, resp, meta, time.Since(meta.start), false))
		drainAndClose(resp.Body)
		// Rebuilt, it carries the sentinels again: what was sent carries the
		// values, which the trail never holds.
		return h.refuseUnresolved(h.rebuiltRequest(req, meta), meta, meta.client, meta.url(req), resolvedResult.Errors)
	default:
		// Nothing to send that is not the value just refused, which means the
		// credential the resolver would hand out now is the rejected one.
		span.SetAttributes(attribute.Bool("proxy.secret_swap.retry.attempted", false))
		rejected(req.Host, secrets.OutcomeRejected)
		return nil
	}

	retryResp, err := ctx.RoundTrip(retryReq)
	if err != nil {
		// The original refusal is still intact and unread; returning it beats
		// turning a rejected request into a proxy error.
		recordSpanError(span, err)
		return nil
	}

	// The refusal was a real exchange with the upstream and is audited as one;
	// the retry is audited as its own by the normal response path.
	h.audit.RecordHTTP(h.auditEvent(req, resp, meta, time.Since(meta.start), false))
	drainAndClose(resp.Body)

	span.SetAttributes(
		attribute.Bool("proxy.secret_swap.retry.attempted", true),
		attribute.String("proxy.secret_swap.retry.credential", source),
		attribute.Int("proxy.secret_swap.retry.status", retryResp.StatusCode),
	)
	// What is reported from here is about the value the retry sent.
	meta.generations = sent.Generations
	meta.echoes = append(meta.echoes, sent.Echoes...)
	// A second credential refused is the fact that needs a person. A retry that
	// worked says the opposite, and clears anything reported before it.
	// The retry's status is judged on its own: a 403 after a 401, or a 401
	// after a 403, is the second refusal either way.
	switch refused = meta.refusedBy(retryResp.StatusCode); {
	case len(refused) > 0:
		rejected(req.Host, secrets.OutcomeRejectedAfterRetry)
	case succeeded(retryResp.StatusCode):
		h.reports.accepted(meta.client.ID, req.Host, meta.reportSentinels, meta.generations)
	}
	ctx.Req = retryReq
	meta.start = time.Now()
	return retryResp
}

// refusedBy is the sentinels this request answers for that status says the
// upstream refused: every one for a 401, and for another status those whose
// harness declared it here (ADR 26-12-01-379 §2).
func (m *requestMeta) refusedBy(status int) []string {
	if status == http.StatusUnauthorized {
		return m.reportSentinels
	}
	var out []string
	for _, sentinel := range m.reportSentinels {
		if slices.Contains(m.refusing[sentinel], status) {
			out = append(out, sentinel)
		}
	}
	return out
}

// coversAll reports whether every one of want is in have.
func coversAll(have, want []string) bool {
	for _, sentinel := range want {
		if !slices.Contains(have, sentinel) {
			return false
		}
	}
	return true
}

// rebuiltRequest is the same request again, with the sentinels back in its
// headers and its body ready to be read from the start.
func (h *httpProxy) rebuiltRequest(req *http.Request, meta *requestMeta) *http.Request {
	out := req.Clone(meta.ctx)
	out.Header = meta.preSwapHeader.Clone()
	body := meta.retryBody
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return out
}

// succeeded is the narrow reading of a response that retracts a rejection: 2xx
// and nothing else.
//
// A redirect is not a success here, which is the whole reason this is a
// function and not a `< 400`. An expired session is commonly answered with a
// 302 to a sign-in page, and taking that as "the credential works again" would
// retract a standing rejection about a credential that is still dead — using
// the upstream's own way of *saying* it is dead as the evidence it is alive.
func succeeded(status int) bool { return status >= 200 && status < 300 }

// bodyAllowed reports whether resp may have a body on the wire: it is not the
// answer to a HEAD, nor a 1xx, 204, or 304 (RFC 9112 §6.3).
func bodyAllowed(req *http.Request, resp *http.Response) bool {
	if req.Method == http.MethodHead {
		return false
	}
	return resp.StatusCode >= 200 && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified
}

// discardBody leaves a response that cannot carry a body with http.NoBody,
// closing the origin's at once rather than wrapping a body nothing will relay.
// A 1xx, 204, or 304 also loses its transfer coding, which a 304 may carry by
// the letter of RFC 9112 §6.1: goproxy keeps an origin's chunked coding on such a
// response and writes a chunk terminator for it, and after the headers the
// client reads that as the start of the next response. A HEAD keeps its own:
// it describes the GET, and net/http writes nothing after a HEAD's headers
// either way.
func discardBody(req *http.Request, resp *http.Response) {
	if bodyAllowed(req, resp) {
		return
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		_ = resp.Body.Close()
	}
	resp.Body = http.NoBody
	if req.Method != http.MethodHead {
		resp.TransferEncoding = nil
		resp.Header.Del("Transfer-Encoding")
	}
}

// sameHeaderValues reports whether every named header holds the same values in
// both, which for the swapped headers means the retry would send the same
// credential that was just rejected.
func sameHeaderValues(a, b http.Header, names []string) bool {
	for _, name := range names {
		if !slices.Equal(a.Values(name), b.Values(name)) {
			return false
		}
	}
	return true
}

// drainAndClose discards a response body the proxy is replacing, so the
// upstream connection can be reused rather than torn down.
func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
	_ = body.Close()
}

func (h *httpProxy) captureRequestBody(req *http.Request, meta *requestMeta) {
	if req == nil || req.Body == nil || req.Body == http.NoBody {
		return
	}
	record, spool, err := h.audit.BeginBody(meta.client.ID, audit.BodyKindRequest)
	if err != nil {
		meta.requestBodyError = err.Error()
		recordSpanError(meta.span, err)
		return
	}
	if spool == nil {
		return
	}
	meta.requestBodyRecord = record
	meta.requestBodySpool = spool
	if meta.preSwapBody != nil {
		// What is sent carries the credential; what is kept is what the
		// sandbox sent, whole, so it is written now and the body sent is
		// never read into the spool.
		if _, err := spool.Write(meta.preSwapBody); err != nil {
			meta.requestBodyError = err.Error()
			recordSpanError(meta.span, err)
		}
		meta.closeRequestBodySpool()
		return
	}
	req.Body = &requestBodyStream{source: req.Body, meta: meta}
}

func (h *httpProxy) beginResponseBody(meta *requestMeta) (*audit.BodyRecord, *audit.BodySpool, error) {
	record, spool, err := h.audit.BeginBody(meta.client.ID, audit.BodyKindResponse)
	if err != nil {
		return nil, nil, err
	}
	return record, spool, nil
}

func (s *upgradedResponseStream) Read(p []byte) (int, error) {
	var (
		n   int
		err error
	)
	if s.inspect != nil {
		n, err = s.inspect.read(p)
	} else {
		n, err = s.source.Read(p)
	}
	if n > 0 {
		s.s2cBytes.Add(int64(n))
		if s.stream != nil {
			s.stream.RecordChunk(audit.StreamServerToClient, p[:n])
		}
	}
	if err != nil {
		s.finish()
	}
	return n, err
}

func (s *upgradedResponseStream) Write(p []byte) (int, error) {
	// Counted before the bytes are handed on, not after. The origin can answer
	// them the instant Write returns, and that answer travels the other
	// direction — whose goroutine may reach finish() and snapshot the counters
	// while this one has not yet run its Add. Counting first closes that
	// window; a short write gives the difference back below, so the count is
	// only ever transiently high and never loses a byte the origin has seen.
	//
	// The bytes are recorded before they are handed on for the same reason: a
	// session finished in that window is closed, and drops a later chunk
	// without counting it. The spool holds what the client sent, which a short
	// write does not change.
	//
	// The s2c direction needs no such care: its bytes reach the client only
	// after Read returns, which is after its own Add and record.
	//
	// Once the stream has finished, its session drops what it is handed and its
	// row is written, so a write then is refused rather than sent unrecorded.
	// That also ends the relay's client-to-origin copy, which goproxy keeps
	// running after the origin ends (it half-closes the client and waits for
	// it), and the client connection's linger after that (servedConn.linger).
	if s.finished.Load() {
		return 0, net.ErrClosed
	}
	s.c2sBytes.Add(int64(len(p)))
	if s.stream != nil {
		s.stream.RecordChunk(audit.StreamClientToServer, p)
	}
	if s.inspect != nil {
		// What the client sent is recorded as it sent it, with its
		// placeholders; the inspector decides what reaches the origin.
		return s.inspect.write(p)
	}
	n, err := s.source.Write(p)
	if n < len(p) {
		s.c2sBytes.Add(int64(n) - int64(len(p)))
	}
	if err != nil {
		s.finish()
	}
	return n, err
}

func (s *upgradedResponseStream) Close() error {
	err := s.source.Close()
	s.finish()
	return err
}

func (s *upgradedResponseStream) finish() {
	s.finalizeOnce.Do(func() {
		defer s.recording.done()
		s.finished.Store(true)
		if s.inspect != nil {
			s.inspect.close()
		}
		_ = s.stream.Close()
		duration := time.Since(s.meta.start)
		event := s.auditEvent(duration)
		s.audit.RecordHTTP(event)
		s.meta.admission.Release()
		s.meta.span.SetAttributes(
			attribute.Int("http.response.status_code", s.status),
			attribute.Bool("proxy.http.upgrade", true),
			attribute.String("proxy.http.upgrade_type", s.upgradeType),
			attribute.Int64("proxy.http.upgrade.c2s_bytes", event.UpgradeC2SBytes),
			attribute.Int64("proxy.http.upgrade.s2c_bytes", event.UpgradeS2CBytes),
		)
		s.meta.span.End()
	})
}

func (s *upgradedResponseStream) auditEvent(duration time.Duration) audit.HTTPEvent {
	requestBodyFile, requestBodyFormat, requestBodyBytes, requestBodyError := s.meta.requestBodyMetadata()
	event := audit.HTTPEvent{
		Context:              s.meta.ctx,
		Time:                 time.Now().UTC(),
		ClientID:             s.meta.client.ID,
		ClientSubject:        s.meta.client.Subject,
		ClientSerial:         s.meta.client.Serial,
		Method:               s.req.Method,
		URL:                  s.meta.url(s.req),
		Host:                 s.req.Host,
		Status:               s.status,
		Duration:             duration,
		AppliedRuleID:        s.meta.appliedRuleID,
		AppliedPattern:       s.meta.appliedPattern,
		AppliedHeaders:       s.meta.appliedHeaders,
		ForwardedURL:         s.meta.forwardedURL,
		SwappedSecretIDs:     s.meta.spentSecretIDs(),
		RawBindingIDs:        s.meta.spentRawBindingIDs(),
		RedactRequestHeaders: s.meta.redactRequestHeaders(),
		RequestHeaders:       s.req.Header,
		ResponseHeaders:      s.meta.responseHeaders(s.headers),
		RequestBodyFile:      requestBodyFile,
		RequestBodyFormat:    requestBodyFormat,
		RequestBodyBytes:     requestBodyBytes,
		RequestBodyError:     requestBodyError,
		Upgrade:              true,
		UpgradeType:          s.upgradeType,
		UsageFormat:          usageFormatOf(s.audit, s.req, s.meta, true),
		UpgradeC2SBytes:      s.c2sBytes.Load(),
		UpgradeS2CBytes:      s.s2cBytes.Load(),
		Admission:            s.meta.admission,
	}
	if s.streamRecord != nil {
		event.StreamSessionID = s.streamRecord.SessionID
		event.StreamFile = s.streamRecord.File
		event.StreamFormat = s.streamRecord.Format
	}
	if s.stream != nil {
		event.StreamDroppedChunks = s.stream.DroppedChunks()
		event.StreamDroppedBytes = s.stream.DroppedBytes()
	}
	if s.inspect != nil {
		// An inspected connection that was ended is a refusal, though its
		// handshake succeeded: 101 alone cannot say what became of it.
		reason, secretIDs, sent := s.inspect.outcome()
		if reason != "" {
			event.Blocked = true
			event.BlockedReason = s.meta.rawSet.Redact(reason)
		}
		for _, id := range secretIDs {
			if !slices.Contains(event.SwappedSecretIDs, id) {
				event.SwappedSecretIDs = append(event.SwappedSecretIDs, id)
			}
		}
		event.UpgradeC2SSentBytes = sent
		event.UpgradeInspected = true
	}
	return event
}

// inspectableUpgrade is why an upgrade whose messages were to be inspected
// cannot be: the server switched to another protocol, or negotiated an
// extension the proxy did not offer it. Empty when it can.
func inspectableUpgrade(req *http.Request, protocol string, resp *http.Response) string {
	switch {
	case protocol != "websocket" || !websocketUpgrade(req):
		return "the selected protocol cannot be inspected for this request's credential routes"
	case strings.TrimSpace(strings.Join(resp.Header.Values("Sec-WebSocket-Extensions"), "")) != "":
		return "the server negotiated a WebSocket extension the proxy did not offer it, on a connection whose messages are inspected for credentials"
	}
	return ""
}

// refuseUpgrade closes the upstream switch and records the blocked 502.
//
// The upstream connection is closed at once, as net/http closes one whose
// response body is abandoned unread: what the origin sent after its 101 is
// never forwarded, so it is not drained. A socket closed with bytes unread is
// reset: a plain origin reads that reset, and a TLS one reads the close_notify
// sent before it, except on Windows, which drops it for the reset. Unlike the
// client's side (servedConn.linger), the proxy has sent the origin nothing it
// still has to read, so the reset loses it nothing.
func (h *httpProxy) refuseUpgrade(req *http.Request, resp *http.Response, meta *requestMeta, reason string) *http.Response {
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	refused := proxyAnswer(req, http.StatusBadGateway, "blocked by proxy: "+reason)
	meta.span.SetAttributes(attribute.Bool("proxy.blocked", true), attribute.Int("http.response.status_code", refused.StatusCode))
	event := h.auditEvent(req, refused, meta, time.Since(meta.start), false)
	// goproxy may change the response framing after the audit is queued.
	event.ResponseHeaders = event.ResponseHeaders.Clone()
	event.Blocked = true
	event.BlockedReason = "route: " + reason
	h.audit.RecordHTTP(event)
	meta.admission.Release()
	meta.span.End()
	return refused
}

func (s *responseStream) Read(p []byte) (int, error) {
	n, err := s.source.Read(p)
	if n > 0 && s.bodySpool != nil {
		if _, writeErr := s.bodySpool.Write(p[:n]); writeErr != nil && s.bodyError == "" {
			s.bodyError = writeErr.Error()
			recordSpanError(s.meta.span, writeErr)
		}
	}
	if n > 0 && s.cacheStore != nil {
		s.bytesRead += int64(n)
		if _, writeErr := s.cacheStore.Write(p[:n]); writeErr != nil {
			s.meta.cacheError = writeErr.Error()
			_ = s.cacheStore.Abort()
			s.cacheStore = nil
		}
	} else if n > 0 {
		s.bytesRead += int64(n)
	}
	if err == io.EOF {
		s.sawEOF = true
		s.finish(false, nil)
	} else if err != nil {
		s.finish(true, err)
	}
	return n, err
}

func (s *responseStream) Close() error {
	err := s.source.Close()
	s.finish(!s.sawEOF, err)
	return err
}

func (s *responseStream) finish(aborted bool, readErr error) {
	s.finalizeOnce.Do(func() {
		defer s.recording.done()
		cacheStored := false
		if s.cacheStore != nil {
			_, cacheSpan := proxyTracer().Start(s.meta.ctx, "proxy.cache.store.finish")
			if aborted || (readErr != nil && !errors.Is(readErr, io.EOF)) {
				_ = s.cacheStore.Abort()
				cacheSpan.SetAttributes(attribute.Bool("proxy.cache.store.aborted", true))
			} else if err := s.cacheMatcher.VerifyDigestHex(s.req.URL.Path, s.cacheStore.DigestHex()); err != nil {
				_ = s.cacheStore.Abort()
				s.meta.cacheError = err.Error()
				recordSpanError(cacheSpan, err)
			} else if err := s.cacheStore.Commit(); err == nil {
				cacheStored = true
				cacheSpan.SetAttributes(attribute.Bool("proxy.cache.stored", true))
			} else {
				s.meta.cacheError = err.Error()
				recordSpanError(cacheSpan, err)
			}
			cacheSpan.End()
		}
		// A model response's body is read for its usage once its row is
		// written; the hold keeps the spool budget off it until then, and is
		// taken before its spool closes so no budget pass falls between
		// (ADR 26-12-01-953 §2).
		usageFormat := usageFormatOf(s.audit, s.req, s.meta, false)
		if usageFormat != "" && s.bodyRecord != nil {
			s.audit.HoldForUsage(s.bodyRecord.File)
		}
		responseBodyFile, responseBodyFormat, responseBodyBytes, responseBodyError := s.responseBodyMetadata(cacheStored)
		responseBodyError = mergeResponseBodyError(responseBodyError, readErr)
		requestBodyFile, requestBodyFormat, requestBodyBytes, requestBodyError := s.meta.requestBodyMetadata()
		event := audit.HTTPEvent{
			Context:              s.meta.ctx,
			Time:                 time.Now().UTC(),
			ClientID:             s.meta.client.ID,
			ClientSubject:        s.meta.client.Subject,
			ClientSerial:         s.meta.client.Serial,
			Method:               s.req.Method,
			URL:                  s.meta.url(s.req),
			Host:                 s.req.Host,
			Status:               s.status,
			Duration:             time.Since(s.meta.start),
			CacheHit:             s.meta.cacheHit,
			CacheStored:          cacheStored,
			CacheKey:             s.meta.cacheKey,
			CacheError:           s.meta.cacheError,
			AppliedRuleID:        s.meta.appliedRuleID,
			AppliedPattern:       s.meta.appliedPattern,
			AppliedHeaders:       s.meta.appliedHeaders,
			ForwardedURL:         s.meta.forwardedURL,
			SwappedSecretIDs:     s.meta.spentSecretIDs(),
			RawBindingIDs:        s.meta.spentRawBindingIDs(),
			RedactRequestHeaders: s.meta.redactRequestHeaders(),
			RequestHeaders:       s.req.Header,
			ResponseHeaders:      s.meta.responseHeaders(s.headers),
			ResponseBytes:        s.bytesRead,
			RequestBodyFile:      requestBodyFile,
			RequestBodyFormat:    requestBodyFormat,
			RequestBodyBytes:     requestBodyBytes,
			RequestBodyError:     requestBodyError,
			ResponseBodyFile:     responseBodyFile,
			ResponseBodyFormat:   responseBodyFormat,
			ResponseBodyBytes:    responseBodyBytes,
			ResponseBodyError:    responseBodyError,
			UsageFormat:          usageFormat,
			Admission:            s.meta.admission,
		}
		s.audit.RecordHTTP(event)
		s.meta.admission.Release()
		s.meta.span.SetAttributes(attribute.Int("http.response.status_code", s.status), attribute.Bool("proxy.cache.stored", cacheStored))
		s.meta.span.End()
	})
}

func mergeResponseBodyError(bodyError string, readErr error) string {
	if readErr == nil || errors.Is(readErr, io.EOF) {
		return bodyError
	}
	if bodyError == "" {
		return readErr.Error()
	}
	return bodyError + "; response read: " + readErr.Error()
}

func (s *responseStream) responseBodyMetadata(cacheStored bool) (file string, format string, bytes int64, errText string) {
	if s.cacheBody {
		// A miss whose store did not commit has already streamed to the client
		// with nothing spooled, so the body is not retained, and the row says
		// so rather than reading as a body never sent.
		if s.meta.cacheHit || cacheStored {
			return "", audit.BodyFormatCache, s.bytesRead, ""
		}
		return "", "", 0, "not retained: the response cache did not store it"
	}
	if s.bodySpool != nil {
		if err := s.bodySpool.Close(); err != nil && s.bodyError == "" {
			s.bodyError = err.Error()
		}
		if err := s.bodySpool.Err(); err != nil && s.bodyError == "" {
			s.bodyError = err.Error()
		}
		bytes = s.bodySpool.Bytes()
	}
	if s.bodyRecord != nil {
		file = s.bodyRecord.File
		format = s.bodyRecord.Format
	}
	return file, format, bytes, s.bodyError
}

func (s *requestBodyStream) Read(p []byte) (int, error) {
	n, err := s.source.Read(p)
	if n > 0 && s.meta != nil && s.meta.requestBodySpool != nil {
		if _, writeErr := s.meta.requestBodySpool.Write(p[:n]); writeErr != nil && s.meta.requestBodyError == "" {
			s.meta.requestBodyError = writeErr.Error()
			recordSpanError(s.meta.span, writeErr)
		}
	}
	if err == io.EOF && s.meta != nil {
		s.meta.closeRequestBodySpool()
	}
	return n, err
}

func (s *requestBodyStream) Close() error {
	err := s.source.Close()
	if s.meta != nil {
		s.meta.closeRequestBodySpool()
	}
	return err
}

// redactRequestHeaders returns the header names to redact in audit: the
// headers a gateway touches plus any header whose value was secret-swapped.
func (m *requestMeta) redactRequestHeaders() []string {
	if len(m.swappedHeaders) == 0 {
		return m.appliedHeaders
	}
	out := append(slices.Clone(m.appliedHeaders), m.swappedHeaders...)
	slices.Sort(out)
	return slices.Compact(out)
}

// responseHeaders is a response's headers as the audit keeps them. After an
// exchange (a body or query swap, or any swap of a client whose swaps are
// exchanges) the key is traded for whatever the upstream hands back, and a
// header may carry it under any name, a Location URL included (ADR 26-11-11-080 §9): every value but those of framingHeaders is redacted,
// names kept. Any other response is kept as it came, for the audit's own
// name-based redaction.
func (m *requestMeta) responseHeaders(headers http.Header) http.Header {
	if m == nil || !m.exchange || headers == nil {
		return headers
	}
	out := make(http.Header, len(headers))
	for name, values := range headers {
		if slices.Contains(framingHeaders, http.CanonicalHeaderKey(name)) {
			out[name] = values
			continue
		}
		out[name] = []string{"[REDACTED]"}
	}
	return out
}

// framingHeaders are the response headers that say how a body is framed and
// when, never what it grants: what an exchange's audit row keeps.
var framingHeaders = []string{"Content-Type", "Content-Length", "Content-Encoding", "Transfer-Encoding", "Date", "Cache-Control", "Vary", "Connection"}

// url returns the URL to record in audit, preferring the pre-swap URL when a
// secret was swapped into a query parameter.
func (m *requestMeta) url(req *http.Request) string {
	if m.auditURL != "" {
		return m.auditURL
	}
	return requestURL(req)
}

func (m *requestMeta) requestBodyMetadata() (file string, format string, bytes int64, errText string) {
	if m == nil {
		return "", "", 0, ""
	}
	m.closeRequestBodySpool()
	if m.requestBodyRecord != nil {
		file = m.requestBodyRecord.File
		format = m.requestBodyRecord.Format
	}
	bytes = m.requestBodyBytes
	return file, format, bytes, m.requestBodyError
}

func (m *requestMeta) closeRequestBodySpool() {
	if m == nil || m.requestBodySpool == nil {
		return
	}
	m.requestBodyCloseOnce.Do(func() {
		if err := m.requestBodySpool.Close(); err != nil && m.requestBodyError == "" {
			m.requestBodyError = err.Error()
		}
		if err := m.requestBodySpool.Err(); err != nil && m.requestBodyError == "" {
			m.requestBodyError = err.Error()
		}
		m.requestBodyBytes = m.requestBodySpool.Bytes()
	})
}

// hopByHopHeaders are the request headers that describe the sandbox's
// connection to this proxy rather than the request (RFC 9110 §7.6.1): the
// list net/http/httputil.ReverseProxy drops.
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// dropHopByHopHeaders keeps only TE trailers and a valid application upgrade.
func dropHopByHopHeaders(req *http.Request) []string {
	protocols := requestedUpgradeProtocols(req)
	trailers := headerContainsToken(req.Header, "Te", "trailers")
	removeHopByHopHeaders(req.Header)
	if trailers {
		req.Header.Set("Te", "trailers")
	}
	if len(protocols) != 0 {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", strings.Join(protocols, ", "))
	}
	return protocols
}

// removeHopByHopHeaders also removes fields nominated by Connection.
func removeHopByHopHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				header.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		header.Del(name)
	}
}

func headerContainsToken(header http.Header, key, token string) bool {
	for _, value := range header.Values(key) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// serveConn serves one client connection and returns once nothing serving it
// is left, so the caller's accounting of live connections (which
// Server.Close waits on before it closes the audit recorder) covers what is
// recorded on it. A hijacked connection outlives net/http's Serve: goproxy
// serves a MITM'd CONNECT's requests on a goroutine of its own, recording
// each there, until it closes the connection; a passthrough tunnel is served
// in the handler, which writes its close row once both its directions have
// ended and closes the connection after. So serveConn waits for both the handler to return and the
// connection to close. What is recorded when a body stream finishes is
// counted apart, in recording.
func (h *httpProxy) serveConn(ctx context.Context, conn *peekedConn, identity clientIdentity) {
	served := &servedConn{peekedConn: conn, closed: make(chan struct{})}
	listener := &singleConnListener{conn: served, done: make(chan struct{})}
	// net/http serves a connection's requests one at a time, so this counts
	// at most one handler.
	var handlers sync.WaitGroup
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			handlers.Add(1)
			defer handlers.Done()
			h.proxy.ServeHTTP(w, req)
			// goproxy hands a hijacked CONNECT on to its MITM loop or a
			// tunnel, each of which closes the connection when done. A plain
			// request is hijacked only to relay an upgrade, which goproxy
			// closes once the relay ends; Close is idempotent, so closing it
			// here as well holds serveConn's wait to ServeHTTP's return
			// whatever goproxy's relay does. The upgraded stream's row is
			// counted in recording.
			if req.Method != http.MethodConnect && served.hijacked.Load() {
				_ = served.Close()
			}
		}),
		ReadHeaderTimeout: 10 * time.Second,
		// The client identity rides on every request's context, which is
		// the connection's: a CONNECT hands it on to its tunnel's requests
		// (connectTunnel). Never key it by the remote address, which another
		// connection can report too.
		BaseContext: func(net.Listener) context.Context {
			return withClientIdentity(contextOrBackground(ctx), identity)
		},
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateHijacked {
				served.hijacked.Store(true)
				_ = listener.Close()
				return
			}
			if state == http.StateClosed {
				_ = listener.Close()
			}
		},
	}
	// A drain closes a plain connection once its current response is sent,
	// so the client's next request reaches the proxy that took over.
	h.track(server)
	defer h.untrack(server)
	_ = server.Serve(listener)
	_ = listener.Close()
	if served.hijacked.Load() {
		handlers.Wait()
		<-served.closed
	}
}

// clientIdentityKey keys the client identity in a request's context.
type clientIdentityKey struct{}

func withClientIdentity(ctx context.Context, identity clientIdentity) context.Context {
	return context.WithValue(ctx, clientIdentityKey{}, identity)
}

// requestClient is the client a request came from: the identity serveConn put
// on the connection's context, or, for a request read from a MITM'd tunnel
// (whose context is its own), the identity of the CONNECT that opened it,
// carried in goproxy's UserData. A request with neither is unidentified, and
// is refused.
func requestClient(req *http.Request, userData any) clientIdentity {
	if req != nil {
		if identity, ok := req.Context().Value(clientIdentityKey{}).(clientIdentity); ok {
			return identity
		}
	}
	if tunnel, ok := userData.(*connectTunnel); ok {
		return tunnel.client
	}
	return clientIdentity{}
}

// unidentifiedClientReason is the audit reason for a request refused because
// no client certificate names it.
const unidentifiedClientReason = "client unidentified"

func unidentifiedClientResponse(req *http.Request) *http.Response {
	return refusalResponse(req, http.StatusForbidden,
		"blocked by proxy: client unidentified: the connection's client certificate names no sandbox")
}

// servedConn is the connection handed to net/http and, on a hijack, to
// goproxy. closed is closed once it is: on a hijacked connection, the signal
// that goproxy is done with it.
type servedConn struct {
	*peekedConn
	// hijacked is set once net/http has handed the connection on: to a relayed
	// upgrade, goproxy's MITM loop or a passthrough tunnel, each of which
	// closes it through Close.
	hijacked atomic.Bool
	closed   chan struct{}
	once     sync.Once
	err      error
}

// Close closes the connection once. A hijacked one is closed the way net/http
// closes its own, lingering (see linger); net/http closes one it still serves
// itself, and lingers where it needs to.
func (c *servedConn) Close() error {
	c.once.Do(func() {
		if c.hijacked.Load() {
			c.linger(upgradeLinger)
		}
		c.err = c.peekedConn.Close()
		close(c.closed)
	})
	return c.err
}

// CloseWrite half-closes the connection under the peek (a TLS close_notify,
// a TCP FIN), which the peek's embedding would otherwise hide: a passthrough
// tunnel ends its server-to-client direction with it while it still copies
// the client to the server, so it must not close, and so linger, there. Every
// connection the proxy accepts is a TLS one, which can; one that could not is
// closed instead, as a tunnel would close it without this.
func (c *servedConn) CloseWrite() error {
	if writeCloser, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return writeCloser.CloseWrite()
	}
	return c.Close()
}

// upgradeLinger bounds how long a hijacked connection is read and discarded
// once whatever took it over is done with it, before it is closed.
const upgradeLinger = 2 * time.Second

// linger readies the connection to be closed without resetting it: a socket
// closed with input unread, or sent more after it closed, is reset, and
// Windows drops what a reset connection had received and not yet read. A
// relay that ends while the client still sends (a WebSocket message refused
// from its header, the rest still on its way) would otherwise lose the close
// frame it had just sent. So it half-closes, telling the client the proxy is
// done (a TLS close_notify, a TCP FIN), then reads and discards what the
// client still sends until it ends its side or bound passes.
//
// What it reads is discarded. A relay direction can still be running when it
// lingers — goproxy's copy-error path closes both sides from the failing
// direction, and Server.Close closes the connection, while the other may still
// read the client — and it forwards nothing unrecorded meanwhile: an upgraded
// stream refuses what the client sends once its row is written
// (upgradedResponseStream.Write). It reads the connection under the peek,
// since that direction may still be reading the client through the peek's
// reader, which is not safe for concurrent use, while a TLS or TCP
// connection's own Read is. A connection that cannot be half-closed is still
// drained, so a client that has stopped sending is closed, not reset.
//
// The one deadline, set first, bounds the half-close as well as the reads: a
// TLS connection's CloseWrite waits for a write in progress, and the relay's
// other direction can be stuck writing to a client that has stopped reading.
// TLS then gives its close_notify a write deadline of its own, 5s.
func (c *servedConn) linger(bound time.Duration) {
	conn := c.Conn // under the peek
	if err := conn.SetDeadline(time.Now().Add(bound)); err != nil {
		return
	}
	if writeCloser, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = writeCloser.CloseWrite()
	}
	_, _ = io.Copy(io.Discard, conn)
}

// inFlight counts work in progress and says when there is none. Unlike a
// sync.WaitGroup it may be added to from zero while something waits on it:
// an h2 stream can begin an exchange while Server.Close is waiting.
type inFlight struct {
	mu   sync.Mutex
	n    int
	idle chan struct{}
}

// add counts one more, and returns t for the caller to release with done.
func (t *inFlight) add() *inFlight {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.n == 0 {
		t.idle = make(chan struct{})
	}
	t.n++
	return t
}

// done releases one add. It does nothing on a nil t.
func (t *inFlight) done() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	if t.n == 0 {
		close(t.idle)
	}
}

// wait returns a channel that is closed once nothing is counted.
func (t *inFlight) wait() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.n == 0 {
		idle := make(chan struct{})
		close(idle)
		return idle
	}
	return t.idle
}

type singleConnListener struct {
	conn   net.Conn
	served bool
	done   chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if l.served {
		<-l.done
		return nil, net.ErrClosed
	}
	l.served = true
	return l.conn, nil
}

func (l *singleConnListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return l.conn.LocalAddr()
}

type clientIdentity struct {
	ID      string
	Subject string
	Serial  string
}

func requestURL(req *http.Request) string {
	if req.URL == nil {
		return ""
	}
	if req.URL.IsAbs() {
		return req.URL.String()
	}
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + req.Host + req.URL.RequestURI()
}

func clientIdentityFromConn(conn net.Conn) clientIdentity {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return clientIdentity{}
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return clientIdentity{}
	}
	cert := state.PeerCertificates[0]
	id := cert.Subject.CommonName
	if id == "" {
		id = cert.SerialNumber.String()
	}
	return clientIdentity{ID: id, Subject: cert.Subject.String(), Serial: cert.SerialNumber.String()}
}

// track has a drain reach server, the one serving a client connection, and
// tells it at once if a drain has begun.
func (h *httpProxy) track(server *http.Server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.servers == nil {
		h.servers = map[*http.Server]struct{}{}
	}
	h.servers[server] = struct{}{}
	if h.draining {
		server.SetKeepAlivesEnabled(false)
	}
}

func (h *httpProxy) untrack(server *http.Server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.servers, server)
}

// drain has every client connection's server close its connection once its
// current response is sent, and an idle one at once. A hijacked connection,
// a CONNECT tunnel or an upgraded stream, is no longer its server's, and runs
// until it ends.
func (h *httpProxy) drain() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.draining = true
	for server := range h.servers {
		server.SetKeepAlivesEnabled(false)
	}
}
