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
	"github.com/things-go/go-socks5/statute"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type socksProxy struct {
	server *socks5.Server
	filter *filter.Filter
	mu     sync.RWMutex
	ids    map[string]clientIdentity
	audit  *audit.Recorder
	rule   *socksRule
	dial   func(ctx context.Context, addr string) (net.Conn, error)
	// ssh terminates the SSH sessions SOCKS carries (ADR 26-12-12-398 §5).
	ssh *sshTerminator
	// credentialKey checks a client's SOCKS credential (SOCKSCredential).
	credentialKey []byte
}

func newSOCKSProxy(flt *filter.Filter, recorder *audit.Recorder, dial func(ctx context.Context, addr string) (net.Conn, error), terminator *sshTerminator, credentialKey []byte) *socksProxy {
	s := &socksProxy{filter: flt, ids: map[string]clientIdentity{}, audit: recorder, dial: dial, ssh: terminator, credentialKey: credentialKey}
	s.rule = &socksRule{audit: recorder, identities: s}
	s.server = socks5.NewServer(
		socks5.WithResolver(socksDestinationResolver{}),
		socks5.WithConnectHandle(s.connect),
		socks5.WithRule(s.rule),
		// A client that offers a credential is held to it, whatever else it
		// offers: the server takes the first of its own methods the client
		// names. One that offers none connects as before, and proves
		// nothing (ADR 26-12-12-398 §5).
		socks5.WithAuthMethods([]socks5.Authenticator{
			socks5.UserPassAuthenticator{Credentials: socksCredentials{s}},
			socks5.NoAuthAuthenticator{},
		}),
		socks5.WithLogger(socksLogger{}),
	)
	return s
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
	key := ""
	if conn.RemoteAddr() != nil {
		key = conn.RemoteAddr().String()
		s.mu.Lock()
		s.ids[key] = identity
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.ids, key)
			s.mu.Unlock()
		}()
	}
	err := s.server.ServeConn(conn)
	recordSpanError(span, err)
	return err
}

func (s *socksProxy) identity(remote net.Addr) clientIdentity {
	if remote == nil {
		return clientIdentity{}
	}
	return s.identityAt(remote.String())
}

func (s *socksProxy) identityAt(remote string) clientIdentity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ids[remote]
}

// socksCredentials takes a SOCKS password only as the credential of the
// client the connection's mTLS names. The user name is not read.
type socksCredentials struct{ proxy *socksProxy }

func (c socksCredentials) Valid(_, password, userAddr string) bool {
	client := c.proxy.identityAt(userAddr)
	if validSOCKSCredential(c.proxy.credentialKey, client.ID, password) {
		return true
	}
	c.proxy.audit.RecordSOCKS(audit.SOCKSEvent{
		Operation: "connect", Time: time.Now().UTC(), ClientID: client.ID,
		ClientSubject: client.Subject, ClientSerial: client.Serial,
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
// than trusting the method negotiated: the check at negotiation found its
// client by the connection's address, and the proof must name the very client
// the key is spent for, not one a second lookup happens to agree with.
func (s *socksProxy) proven(req *socks5.Request, clientID string) bool {
	if req.AuthContext == nil || req.AuthContext.Method != statute.MethodUserPassAuth {
		return false
	}
	return validSOCKSCredential(s.credentialKey, clientID, req.AuthContext.Payload["password"])
}

// Preserve the name until dialing, where direct and upstream routes each
// resolve it using their own resolver.
type socksDestinationResolver struct{}

func (socksDestinationResolver) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

type socksRule struct {
	audit      *audit.Recorder
	identities *socksProxy
}

func (r *socksRule) Allow(ctx context.Context, req *socks5.Request) (context.Context, bool) {
	if req.Command != statute.CommandConnect {
		r.record(ctx, req, "only SOCKS CONNECT is supported")
		return ctx, false
	}
	if name := req.DestAddr.FQDN; name != "" && (!sandboxconfig.SSHHostToken(name) || strings.Contains(name, ":")) {
		r.record(ctx, req, "invalid SOCKS destination host")
		return ctx, false
	}
	host := req.DestAddr.FQDN
	if host == "" {
		host = req.DestAddr.IP.String()
	}
	client := r.identities.identity(req.RemoteAddr)
	allowed := r.identities.currentFilter().AllowHostForClient(host, client.ID)
	ctx, span := proxyTracer().Start(ctx, "proxy.socks.connect",
		trace.WithAttributes(append(clientAttrs(client),
			attribute.String("server.address", host),
			attribute.Int("server.port", req.DestAddr.Port),
			attribute.Bool("proxy.allowed", allowed),
		)...),
	)
	defer span.End()
	if !allowed {
		r.record(ctx, req, "host denied")
	}
	return ctx, allowed
}

func (r *socksRule) record(ctx context.Context, req *socks5.Request, reason string) {
	r.audit.RecordSOCKS(r.event(ctx, req, reason))
}

func (r *socksRule) event(ctx context.Context, req *socks5.Request, reason string) audit.SOCKSEvent {
	client := r.identities.identity(req.RemoteAddr)
	host, _, _ := net.SplitHostPort(req.DestAddr.String())
	return audit.SOCKSEvent{
		Operation: "connect",
		Context:   ctx, Time: time.Now().UTC(), ClientID: client.ID,
		ClientSubject: client.Subject, ClientSerial: client.Serial, Destination: host,
		Port: req.DestAddr.Port, Allowed: reason == "", BlockedReason: reason,
	}
}

// connect serves an allowed CONNECT: it dials the destination, answers, and
// then terminates SSH or splices whatever else the connection carries.
func (s *socksProxy) connect(ctx context.Context, writer io.Writer, req *socks5.Request) error {
	conn, ok := writer.(net.Conn)
	if !ok {
		return errors.New("socks: connect without a connection")
	}
	addr := req.DestAddr.String()
	target, err := s.dial(ctx, addr)
	if err != nil {
		s.rule.record(ctx, req, err.Error())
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
	event := s.rule.event(ctx, req, "")
	event.ConnectionID = rand.Text()
	s.audit.RecordSOCKS(event)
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

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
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
