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
		socks5.WithBufferPool(s.buffers),
		socks5.WithRule(&socksRule{proxy: s, client: identity}),
		socks5.WithAuthMethods([]socks5.Authenticator{socks5.NoAuthAuthenticator{}}),
		socks5.WithLogger(socksLogger{}),
	)
	err := server.ServeConn(conn)
	recordSpanError(span, err)
	return err
}

// socksRule judges the requests of one connection, whose client is client.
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
	// A connection the proxy cannot name is refused: an empty ID is absent
	// from every allow list, which reads as unrestricted.
	// A host not written in ASCII is refused before policy reads it, as the
	// HTTP proxy refuses one (authorityRefusal): it is dialed or handed on as
	// written, which is not what policy reads it as.
	ascii := hostInASCII(host)
	allowed := client.ID != "" && ascii && r.proxy.currentFilter().AllowHostForClient(host, client.ID)
	reason := blockedReason(allowed)
	switch {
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
