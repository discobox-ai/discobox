package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/things-go/go-socks5"
	"github.com/things-go/go-socks5/bufferpool"
	"github.com/things-go/go-socks5/statute"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// socksProxy serves SOCKS5 connections. Each connection gets a socks5.Server
// of its own, whose rule, credential check and connect handler are bound to
// that connection's client identity: the library hands them no context of
// the connection's, and the identity is never looked up by the remote
// address, which another connection can report too.
type socksProxy struct {
	audit   *audit.Recorder
	dial    func(ctx context.Context, addr string) (net.Conn, error)
	buffers bufferpool.BufPool
	mu      sync.RWMutex
	filter  *filter.Filter
	// ssh terminates the SSH sessions SOCKS carries (ADR 26-12-12-398 §5).
	ssh *sshTerminator
	// credentialKey checks a client's SOCKS credential (SOCKSCredential).
	credentialKey []byte
}

func newSOCKSProxy(flt *filter.Filter, recorder *audit.Recorder, dial func(ctx context.Context, addr string) (net.Conn, error), terminator *sshTerminator, credentialKey []byte) *socksProxy {
	return &socksProxy{
		audit: recorder, dial: dial, buffers: bufferpool.NewPool(32 * 1024), filter: flt,
		ssh: terminator, credentialKey: credentialKey,
	}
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
	rule := &socksRule{proxy: s, client: identity}
	server := socks5.NewServer(
		socks5.WithResolver(socksNoLookup{}),
		socks5.WithBufferPool(s.buffers),
		socks5.WithConnectHandle(func(ctx context.Context, writer io.Writer, req *socks5.Request) error {
			return s.connect(ctx, writer, req, rule)
		}),
		socks5.WithRule(rule),
		// A client that offers a credential is held to it, whatever else it
		// offers: the server takes the first of its own methods the client
		// names. One that offers none connects as before, and proves
		// nothing (ADR 26-12-12-398 §5).
		socks5.WithAuthMethods([]socks5.Authenticator{
			socks5.UserPassAuthenticator{Credentials: socksCredentials{proxy: s, client: identity}},
			socks5.NoAuthAuthenticator{},
		}),
		socks5.WithLogger(socksLogger{}),
	)
	err := server.ServeConn(conn)
	recordSpanError(span, err)
	return err
}

// socksCredentials takes a SOCKS password only as the credential of the
// client the connection's mTLS names. The user name is not read.
type socksCredentials struct {
	proxy  *socksProxy
	client clientIdentity
}

func (c socksCredentials) Valid(_, password, _ string) bool {
	if validSOCKSCredential(c.proxy.credentialKey, c.client.ID, password) {
		return true
	}
	c.proxy.audit.RecordSOCKS(audit.SOCKSEvent{
		Operation: "connect", Time: time.Now().UTC(), ClientID: c.client.ID,
		ClientSubject: c.client.Subject, ClientSerial: c.client.Serial,
		BlockedReason: socksCredentialRefused,
	})
	return false
}

// socksCredentialRefused is why a connect that presented another client's
// credential, or none that is one, is refused.
const socksCredentialRefused = "the SOCKS credential is not this sandbox's" //nolint:gosec // G101: a refusal reason, not a credential.

// proven reports whether req's connect presented the SOCKS credential of
// clientID, the client an SSH key on it would be spent for: only then may the
// proxy spend one. It checks the password again, against that client, rather
// than trusting the method negotiated, so the proof names the very client the
// key is spent for.
func (s *socksProxy) proven(req *socks5.Request, clientID string) bool {
	if req.AuthContext == nil || req.AuthContext.Method != statute.MethodUserPassAuth {
		return false
	}
	return validSOCKSCredential(s.credentialKey, clientID, req.AuthContext.Payload["password"])
}

// socksNoLookup is the SOCKS library's resolver, and does no lookup. The
// library resolves a request's name before its rule runs, so a client could
// make the pool look up a name its allow list refuses, and a lookup that
// failed would answer before the rule audited anything. With no lookup the
// rule judges the name as written, and the dialer resolves it only once the
// rule has allowed it, directly or through the upstream proxy; the dialer
// still refuses an address of the pool's own (destinationDialer).
type socksNoLookup struct{}

func (socksNoLookup) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

// socksCommandReason is the audit's reason for a SOCKS command other than
// CONNECT.
const socksCommandReason = "command not supported"

// socksInvalidHostReason is the audit's reason for a destination name that
// is no host name, such as one carrying a port or an ssh_config token.
const socksInvalidHostReason = "invalid SOCKS destination host"

// socksRule judges the requests of one connection, whose client is client.
// SOCKS carries CONNECT alone: the rule and the audit judge one request, and
// a UDP ASSOCIATE would relay datagrams to destinations neither sees, so the
// rule refuses BIND and UDP ASSOCIATE for every client, which the library
// asks it about before it dispatches them; it would relay UDP ASSOCIATE by
// default. A refusal here is audited, and the client is answered "not
// allowed by ruleset". The library refuses any other command code itself,
// "command not supported", before the rule runs and before anything is
// dialed, so that refusal leaves no audit row.
//
// An allowed connect is audited here too, before it is dialed, under a new
// connection ID that every later row of the connection shares: the SSH rows
// of a session the proxy terminates, and the refusal of a dial that fails.
type socksRule struct {
	proxy  *socksProxy
	client clientIdentity
}

// socksConnectEvent is the context key of an allowed connect's audit row.
type socksConnectEvent struct{}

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
	validName := req.DestAddr.FQDN == "" || (sandboxconfig.SSHHostToken(req.DestAddr.FQDN) && !strings.Contains(req.DestAddr.FQDN, ":"))
	allowed := connect && client.ID != "" && ascii && validName && r.proxy.currentFilter().AllowHostForClient(host, client.ID)
	reason := blockedReason(allowed)
	switch {
	case !connect:
		reason = socksCommandReason
	case client.ID == "":
		reason = unidentifiedClientReason
	case !ascii:
		reason = nonASCIIHostReason
	case !validName:
		reason = socksInvalidHostReason
	}
	event := audit.SOCKSEvent{
		Operation:     "connect",
		Context:       ctx,
		ClientID:      client.ID,
		ClientSubject: client.Subject,
		ClientSerial:  client.Serial,
		Destination:   host,
		Port:          req.DestAddr.Port,
		Allowed:       allowed,
	}
	if allowed {
		event.ConnectionID = rand.Text()
		admission, ok := r.proxy.audit.AdmitSOCKS(event)
		if !ok {
			allowed, reason, event.ConnectionID = false, auditLimitReason, ""
		}
		event.Admission = admission
		defer admission.Release()
	}
	ctx, span := proxyTracer().Start(ctx, "proxy.socks.connect",
		trace.WithAttributes(append(clientAttrs(client),
			attribute.String("server.address", host),
			attribute.Int("server.port", req.DestAddr.Port),
			attribute.Bool("proxy.allowed", allowed),
		)...),
	)
	defer span.End()
	event.Context, event.Time = ctx, time.Now().UTC()
	event.Allowed, event.BlockedReason = allowed, reason
	r.proxy.audit.RecordSOCKS(event)
	if allowed {
		// Later rows of the connection copy this event, and the admission was
		// for this row alone.
		event.Admission = nil
		ctx = context.WithValue(ctx, socksConnectEvent{}, event)
	}
	return ctx, allowed
}

func blockedReason(allowed bool) string {
	if allowed {
		return ""
	}
	return "host denied"
}

// connect serves an allowed CONNECT: it dials the destination, answers, and
// then terminates SSH or splices whatever else the connection carries.
func (s *socksProxy) connect(ctx context.Context, writer io.Writer, req *socks5.Request, rule *socksRule) error {
	conn, ok := writer.(net.Conn)
	if !ok {
		return errors.New("socks: connect without a connection")
	}
	event, ok := ctx.Value(socksConnectEvent{}).(audit.SOCKSEvent)
	if !ok || event.ClientID != rule.client.ID {
		return errors.New("socks: connect the rule did not allow")
	}
	addr := req.DestAddr.String()
	target, err := s.dial(ctx, addr)
	if err != nil {
		refused := event
		refused.Context, refused.Time = ctx, time.Now().UTC()
		refused.Allowed, refused.BlockedReason = false, err.Error()
		s.audit.RecordSOCKS(refused)
		reply := statute.RepHostUnreachable
		switch {
		case strings.Contains(err.Error(), "refused"):
			reply = statute.RepConnectionRefused
		case strings.Contains(err.Error(), "network is unreachable"):
			reply = statute.RepNetworkUnreachable
		}
		_ = socks5.SendReply(conn, reply, nil)
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer target.Close()
	local := target.LocalAddr()
	if _, ok := local.(*net.TCPAddr); !ok {
		// Through an upstream proxy the connection is not a plain TCP one;
		// the address a SOCKS answer carries says nothing a client uses.
		local = &net.TCPAddr{IP: net.IPv4zero}
	}
	if err := socks5.SendReply(conn, statute.RepSuccess, local); err != nil {
		return fmt.Errorf("socks: reply: %w", err)
	}
	client := &bufferedConn{Conn: conn, r: req.Reader}
	host, port, err := sshDestination(addr)
	if err != nil {
		return err
	}
	if _, pass := s.currentFilter().PassthroughForClient(host, event.ClientID); pass || s.ssh == nil {
		splice(client, target)
		return nil
	}
	sniffed, clientConn, targetConn := sniffSSH(client, target)
	if !sniffed {
		splice(clientConn, targetConn)
		return nil
	}
	s.ssh.serve(&sshSession{
		ctx: ctx, clientID: event.ClientID, host: strings.TrimSuffix(strings.ToLower(host), "."), port: port,
		connectionID: event.ConnectionID, event: event, proven: s.proven(req, event.ClientID),
	}, clientConn, targetConn)
	return nil
}

// bufferedConn is a client connection whose first bytes the SOCKS
// negotiation may have read ahead into r.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes the connection where it can, and closes it where it
// cannot, as sshPeekedConn.CloseWrite does.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// splice copies each direction until it ends, half-closing the other side
// where the connection can, and returns once both have.
func splice(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	one := func(dst, src net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			_ = cw.CloseWrite()
			return
		}
		_ = dst.Close()
		_ = src.Close()
	}
	go one(a, b)
	go one(b, a)
	wg.Wait()
}

type socksLogger struct{}

func (socksLogger) Errorf(format string, args ...any) {
	_ = fmt.Sprintf(format, args...)
}
