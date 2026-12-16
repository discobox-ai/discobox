package proxy

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/bufferpool"
	"github.com/things-go/go-socks5/statute"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// socksProxy serves SOCKS5 connections. Each connection gets a socks5.Server
// of its own, whose rule is bound to that connection's client identity: the
// library hands a rule no context of the connection's, and the identity is
// never looked up by the remote address, which another connection can report
// too.
type socksProxy struct {
	audit   *audit.Recorder
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	buffers bufferpool.BufPool
	mu      sync.RWMutex
	filter  *filter.Filter
}

func newSOCKSProxy(flt *filter.Filter, recorder *audit.Recorder, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *socksProxy {
	return &socksProxy{audit: recorder, dial: dial, buffers: bufferpool.NewPool(32 * 1024), filter: flt}
}

func (s *socksProxy) setFilter(flt *filter.Filter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.filter = flt
}

func (s *socksProxy) currentFilter() *filter.Filter {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.filter
}

func (s *socksProxy) serveConn(ctx context.Context, conn net.Conn, identity clientIdentity) error {
	_, span := proxyTracer().Start(ctx, "proxy.socks.connection", trace.WithAttributes(clientAttrs(identity)...))
	defer span.End()
	server := socks5.NewServer(
		socks5.WithDial(s.dial),
		socks5.WithResolver(socksNoLookup{}),
		socks5.WithBufferPool(s.buffers),
		socks5.WithRule(&socksRule{proxy: s, client: identity}),
		socks5.WithAuthMethods([]socks5.Authenticator{socks5.NoAuthAuthenticator{}}),
		socks5.WithLogger(socksLogger{}),
	)
	err := server.ServeConn(conn)
	recordSpanError(span, err)
	return err
}

// socksNoLookup is the SOCKS library's resolver, and does no lookup. The
// library resolves a request's name before its rule runs, so a client could
// make the pool look up a name its allow list refuses, and a lookup that
// failed would answer before the rule audited anything. With no lookup the
// rule judges the name as written, and the dialer resolves it only once the
// rule has allowed it; the dialer still refuses an address of the pool's own
// (destinationDialer).
type socksNoLookup struct{}

func (socksNoLookup) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

// socksCommandReason is the audit's reason for a SOCKS command other than
// CONNECT.
const socksCommandReason = "command not supported"

// socksRule judges the requests of one connection, whose client is client.
// SOCKS carries CONNECT alone: the rule and the audit judge one request, and
// a UDP ASSOCIATE would relay datagrams to destinations neither sees, so the
// rule refuses BIND and UDP ASSOCIATE for every client, which the library
// asks it about before it dispatches them; it would relay UDP ASSOCIATE by
// default. A refusal here is audited, and the client is answered "not
// allowed by ruleset". The library refuses any other command code itself,
// "command not supported", before the rule runs and before anything is
// dialed, so that refusal leaves no audit row.
type socksRule struct {
	proxy  *socksProxy
	client clientIdentity
}

func (r *socksRule) Allow(ctx context.Context, req *socks5.Request) (context.Context, bool) {
	host := req.DestAddr.FQDN
	if host == "" {
		host = req.DestAddr.IP.String()
	}
	client := r.client
	connect := req.Command == statute.CommandConnect
	// A connection the proxy cannot name is refused: an empty ID is absent
	// from every allow list, which reads as unrestricted.
	// A host not written in ASCII is refused before policy reads it, as the
	// HTTP proxy refuses one (authorityRefusal): it is dialed or handed on as
	// written, which is not what policy reads it as.
	ascii := hostInASCII(host)
	allowed := connect && client.ID != "" && ascii && r.proxy.currentFilter().AllowHostForClient(host, client.ID)
	reason := blockedReason(allowed)
	switch {
	case !connect:
		reason = socksCommandReason
	case client.ID == "":
		reason = unidentifiedClientReason
	case !ascii:
		reason = nonASCIIHostReason
	}
	ctx, span := proxyTracer().Start(ctx, "proxy.socks.connect",
		trace.WithAttributes(append(clientAttrs(client),
			attribute.String("server.address", host),
			attribute.Int("server.port", req.DestAddr.Port),
			attribute.Bool("proxy.allowed", allowed),
		)...),
	)
	defer span.End()
	r.proxy.audit.RecordSOCKS(audit.SOCKSEvent{
		Context:       ctx,
		Time:          time.Now().UTC(),
		ClientID:      client.ID,
		ClientSubject: client.Subject,
		ClientSerial:  client.Serial,
		Destination:   host,
		Port:          req.DestAddr.Port,
		Allowed:       allowed,
		BlockedReason: reason,
	})
	return ctx, allowed
}

func blockedReason(allowed bool) string {
	if allowed {
		return ""
	}
	return "host denied"
}

type socksLogger struct{}

func (socksLogger) Errorf(format string, args ...any) {
	_ = fmt.Sprintf(format, args...)
}
