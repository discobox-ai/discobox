// Package dnsforward answers sandboxes' DNS over their mTLS channel to the
// pool.
//
// A sandbox sits only on its pool's internal network, where Docker's embedded
// DNS answers container names but forwards nothing else, so every external name
// fails. The sandbox runs a local stub (sandbox-agent's dnsstub) that carries
// what Docker cannot answer here as DNS over TLS (RFC 7858: two-byte
// length-prefixed messages on a TLS stream), authenticated both ways with the
// same certificates as the pool proxy. Plain DNS on that network would be
// answerable by any sandbox that claimed the pool's address; this cannot be.
//
// Each message is answered by the pool container's own resolver, which reaches
// the outside, and relayed as it came back: which names resolve is the
// upstream's business, exactly as it is for the pool itself. Each is also
// decoded enough to audit — the question, the outcome, the answers — into the
// proxy's trail beside the sandbox's HTTP (ADR 0148).
//
// A lookup whose record would not fit the sandbox's audit limit is answered
// REFUSED here and never sent upstream (ADR 26-12-21-741 §3). So is a message
// the trail can hold no question of: one that does not decode, or that does not
// ask exactly one question.
package dnsforward

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/discobox-ai/discobox/pool-agent/handover"
	"github.com/discobox-ai/discobox/proxy"
)

const (
	// Port is the DNS port the upstream resolver answers on.
	Port = 53

	// queryTimeout bounds one exchange with the upstream.
	queryTimeout = 5 * time.Second
	// idleTimeout closes a connection with no query in flight. The sandbox
	// keeps a few open to spare each query a handshake, and redials on close.
	idleTimeout = 60 * time.Second
	// maxConns bounds connections across the pool and maxConnsPerSource those
	// from one address, both taken at accept, before the handshake, so a flood
	// — certified or not — costs this process a bounded number of descriptors;
	// it shares them with every sandbox's egress. maxConnsPerClient bounds one
	// sandbox's once its certificate names it, so no sandbox takes every slot
	// from the rest. The sandbox's stub keeps below it.
	maxConns          = 1024
	maxConnsPerSource = 32
	maxConnsPerClient = 16
	// maxRetryDelay caps the pause after a failed accept, as net/http's does:
	// an error that persists, such as running out of descriptors, must not
	// become a loop that spins a core and floods the log.
	maxRetryDelay = time.Second
	// maxMessage is the largest DNS message.
	maxMessage = 65535
)

// Trail is the audit trail lookups are recorded in: the pool proxy's
// (*proxy.Server). Neither method may block.
type Trail interface {
	// AdmitDNS reserves room for a lookup's record before the lookup is sent,
	// and reports false when it must not be.
	AdmitDNS(event proxy.DNSAuditEvent) (*proxy.AuditAdmission, bool)
	// RecordDNS records a lookup and its outcome.
	RecordDNS(event proxy.DNSAuditEvent)
}

// Server answers DNS-over-TLS connections from sandboxes.
type Server struct {
	logger   *slog.Logger
	upstream string
	trail    Trail
	// uncapped is a source whose connections do not count toward
	// maxConnsPerSource (ExemptSource); the zero Addr is none.
	uncapped netip.Addr
	// conns counts the connections being served (Wait).
	conns handover.InFlight

	mu      sync.Mutex
	total   int
	sources map[netip.Addr]int
	clients map[string]int
	// open is every connection being served, and whether a query is in
	// flight on it (Drain).
	open     map[*tls.Conn]bool
	draining bool
}

// New returns a server that answers from upstream, a host:port, and records
// in trail every query it sent there, and every query it refused because it
// could not read its question.
func New(logger *slog.Logger, upstream string, trail Trail) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{logger: logger, upstream: upstream, trail: trail, sources: map[netip.Addr]int{}, clients: map[string]int{}, open: map[*tls.Conn]bool{}}
}

// ExemptSource stops counting connections from source toward
// maxConnsPerSource. It is for the pool's tunnel listener, which splices every
// sandbox behind the pool's edge from one address of its own and bounds what
// it splices itself (ADR 26-10-23-719 §4); capping them as one source would
// cap them all together. They are still bounded by maxConns, and by
// maxConnsPerClient once a certificate names the sandbox. Call it before
// Serve.
func (s *Server) ExemptSource(source netip.Addr) {
	s.uncapped = source
}

func (s *Server) capped(source netip.Addr) bool {
	return !s.uncapped.IsValid() || source != s.uncapped
}

// Serve answers connections on listener, which must be a TLS listener that
// requires and verifies a client certificate: its common name is the sandbox
// the connection is counted against. It returns when ctx ends, closing the
// listener.
func (s *Server) Serve(ctx context.Context, listener net.Listener) {
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	var retry backoff
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.logger.Warn("sandbox dns accept failed", "error", err)
			retry.wait(ctx)
			continue
		}
		retry.reset()
		source := remoteAddr(conn)
		if !s.admitSource(source) {
			// Refused rather than queued: the stub redials on a closed
			// connection, and a queue would hold the descriptor anyway.
			_ = conn.Close()
			continue
		}
		served := s.conns.Begin()
		go func() {
			defer served()
			defer s.releaseSource(source)
			s.serveConn(ctx, conn)
		}()
	}
}

// Drain closes every connection with no query being answered, and has each
// one with a query being answered close once it has answered it: what a
// draining pool proxy does once it has closed the listener (ADR 26-11-26-536
// §3). A sandbox's stub keeps its connections open between queries, and
// redials one that closes, which reaches the proxy taking over, so the drain
// is bounded by the queries being answered rather than by how long the stubs
// keep their connections. A query not yet read whole when it comes, or one
// the stub sent behind the one being answered, is cut with its connection,
// and the stub asks it again of the proxy taking over, a resolver retry's
// delay later.
func (s *Server) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = true
	for conn, busy := range s.open {
		if !busy {
			_ = conn.SetReadDeadline(time.Now())
		}
	}
}

// track records conn as served, with no query in flight, and answers what
// to call once it ends.
func (s *Server) track(conn *tls.Conn) func() {
	s.mu.Lock()
	s.open[conn] = false
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.open, conn)
		s.mu.Unlock()
	}
}

// busy records whether conn has a query in flight, and reports whether the
// server drains: a connection that has answered its query then closes. One
// waiting for its next query gets its idle deadline here, under the lock
// Drain takes, so a Drain between the two cannot be overwritten.
func (s *Server) busy(conn *tls.Conn, inFlight bool) (draining bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open[conn] = inFlight
	if !inFlight && !s.draining {
		_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
	}
	return s.draining
}

// Wait returns once every connection Serve accepted has ended, or when ctx
// ends: what a draining pool proxy waits out once it has closed the listener
// and drained (Drain).
func (s *Server) Wait(ctx context.Context) error {
	return s.conns.Wait(ctx)
}

func remoteAddr(conn net.Conn) netip.Addr {
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return addr.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		s.logger.Warn("sandbox dns connection is not TLS", "remote", conn.RemoteAddr())
		return
	}
	_ = tlsConn.SetDeadline(time.Now().Add(queryTimeout))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		s.logger.Debug("sandbox dns handshake failed", "remote", conn.RemoteAddr(), "error", err)
		return
	}
	certs := tlsConn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return
	}
	cert := certs[0]
	client := cert.Subject.CommonName
	if !s.admitClient(client) {
		return
	}
	defer s.releaseClient(client)
	defer s.track(tlsConn)()
	for {
		if s.busy(tlsConn, false) {
			return
		}
		query, err := readMessage(tlsConn)
		if err != nil {
			return
		}
		s.busy(tlsConn, true)
		event := questionEvent(query)
		event.ClientID = client
		event.ClientSubject = cert.Subject.String()
		event.ClientSerial = cert.SerialNumber.String()
		answer, err := s.answer(ctx, query, event)
		if err != nil {
			s.logger.Debug("sandbox dns exchange failed", "sandbox", client, "error", err)
			return
		}
		_ = tlsConn.SetWriteDeadline(time.Now().Add(queryTimeout))
		if err := writeMessage(tlsConn, answer); err != nil {
			return
		}
	}
}

// answer relays the upstream's answer to query, and records the lookup as event
// with its outcome. A lookup the trail has no room for is answered REFUSED and
// not sent: DNS carries data out in the names it asks for, so one that went
// unrecorded would be a way past the trail. REFUSED is an answer, so a resolver
// does not wait for a timeout. A query whose question cannot be read is refused
// the same way, and recorded with why (questionEvent).
func (s *Server) answer(ctx context.Context, query []byte, event proxy.DNSAuditEvent) ([]byte, error) {
	event.Time = time.Now().UTC()
	if event.Error != "" {
		s.trail.RecordDNS(event)
		return refusal(query)
	}
	admission, ok := s.trail.AdmitDNS(event)
	if !ok {
		return refusal(query)
	}
	defer admission.Release()
	event.Admission = admission
	start := time.Now()
	answer, err := s.exchange(ctx, query)
	event.Duration = time.Since(start)
	s.trail.RecordDNS(withOutcome(event, answer, err))
	return answer, err
}

// refusal is the REFUSED answer to query. It repeats the question when the
// query decodes, which some resolvers require of an answer. A message too short
// to be a DNS header has no answer.
func refusal(query []byte) ([]byte, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil {
		return nil, fmt.Errorf("refuse a query that does not decode: %w", err)
	}
	message := dnsmessage.Message{Header: dnsmessage.Header{
		ID: header.ID, Response: true, OpCode: header.OpCode,
		RecursionDesired: header.RecursionDesired, RecursionAvailable: true,
		RCode: dnsmessage.RCodeRefused,
	}}
	if question, err := parser.Question(); err == nil {
		message.Questions = []dnsmessage.Question{question}
	}
	return message.Pack()
}

func (s *Server) admitSource(source netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	capped := s.capped(source)
	if s.total >= maxConns || (capped && s.sources[source] >= maxConnsPerSource) {
		return false
	}
	s.total++
	if capped {
		s.sources[source]++
	}
	return true
}

func (s *Server) releaseSource(source netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total--
	if !s.capped(source) {
		return
	}
	if s.sources[source]--; s.sources[source] <= 0 {
		delete(s.sources, source)
	}
}

func (s *Server) admitClient(client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[client] >= maxConnsPerClient {
		return false
	}
	s.clients[client]++
	return true
}

func (s *Server) releaseClient(client string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[client]--; s.clients[client] <= 0 {
		delete(s.clients, client)
	}
}

// exchange asks the upstream over UDP, and again over TCP when the answer
// comes back truncated: the stub is owed the whole answer, and trims it itself
// for a client that asked over UDP.
func (s *Server) exchange(ctx context.Context, query []byte) ([]byte, error) {
	answer, err := s.exchangeUDP(ctx, query)
	if err != nil {
		return nil, err
	}
	if !truncated(answer) {
		return answer, nil
	}
	return s.exchangeTCP(ctx, query)
}

func (s *Server) exchangeUDP(ctx context.Context, query []byte) ([]byte, error) {
	dialer := net.Dialer{Timeout: queryTimeout}
	conn, err := dialer.DialContext(ctx, "udp", s.upstream)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(queryTimeout))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	answer := make([]byte, maxMessage)
	n, err := conn.Read(answer)
	if err != nil {
		return nil, err
	}
	return answer[:n], nil
}

func (s *Server) exchangeTCP(ctx context.Context, query []byte) ([]byte, error) {
	dialer := net.Dialer{Timeout: queryTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", s.upstream)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(queryTimeout))
	if err := writeMessage(conn, query); err != nil {
		return nil, err
	}
	return readMessage(conn)
}

// questionEvent is what the trail keeps of a query before it is answered: the
// question. Error says why there is none to keep, and the query must then not be
// sent: it does not decode, or it does not hold exactly one question, which is
// what a row holds.
func questionEvent(query []byte) proxy.DNSAuditEvent {
	name, qtype, err := readQuestion(query)
	if err != nil {
		return proxy.DNSAuditEvent{Error: "query does not decode: " + err.Error()}
	}
	return proxy.DNSAuditEvent{Name: name, Type: strings.TrimPrefix(qtype.String(), "Type")}
}

// headerBytes is a DNS message's header (RFC 1035 §4.1.1).
const headerBytes = 12

// readQuestion is the name and type a query with one question asks for. The name
// is as RFC 1035 §5.1 writes one, with its letters lowercased: a dot or a
// backslash inside a label follows a backslash, and a space, or a byte outside
// printable ASCII, is a backslash and three digits. So two different names never
// read the same, but for the case of their letters. dnsmessage cannot read such a name, which DNS
// allows: a DNS-SD service is often named "My.Printer" in one label. A compressed
// name is refused, because a query's only name has nothing before it to point to.
func readQuestion(query []byte) (string, dnsmessage.Type, error) {
	var parser dnsmessage.Parser
	if _, err := parser.Start(query); err != nil {
		return "", 0, err
	}
	if questions := binary.BigEndian.Uint16(query[4:6]); questions != 1 {
		return "", 0, fmt.Errorf("it has %d questions, want 1", questions)
	}
	var name strings.Builder
	rest := query[headerBytes:]
	for size := 0; ; {
		if len(rest) == 0 {
			return "", 0, errors.New("its name is cut short")
		}
		length := int(rest[0])
		rest = rest[1:]
		if length == 0 {
			break
		}
		// A label is at most 63 bytes, and a name 255 with its length bytes.
		if size += 1 + length; length > 63 || size > 254 {
			return "", 0, errors.New("its name is too long or compressed")
		}
		if len(rest) < length {
			return "", 0, errors.New("its name is cut short")
		}
		if name.Len() > 0 {
			name.WriteByte('.')
		}
		for _, c := range rest[:length] {
			switch {
			case c == '.' || c == '\\':
				name.WriteByte('\\')
				name.WriteByte(c)
			case c <= ' ' || c > '~':
				fmt.Fprintf(&name, `\%03d`, c)
			case 'A' <= c && c <= 'Z':
				name.WriteByte(c + 'a' - 'A')
			default:
				name.WriteByte(c)
			}
		}
		rest = rest[length:]
	}
	if len(rest) < 4 {
		return "", 0, errors.New("its question is cut short")
	}
	return name.String(), dnsmessage.Type(binary.BigEndian.Uint16(rest)), nil
}

// withOutcome is a query's event with how it ended: an rcode and the answers'
// data, or why there was no answer.
func withOutcome(event proxy.DNSAuditEvent, answer []byte, exchangeErr error) proxy.DNSAuditEvent {
	if exchangeErr != nil {
		event.Error = exchangeErr.Error()
		return event
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(answer)
	if err != nil {
		event.Error = "answer does not decode: " + err.Error()
		return event
	}
	event.RCode = rcodeName(header.RCode)
	if err := parser.SkipAllQuestions(); err != nil {
		return event
	}
	for {
		resource, err := parser.Answer()
		if err != nil {
			break
		}
		if data := answerData(resource.Body); data != "" {
			event.Answers = append(event.Answers, data)
		}
	}
	return event
}

// answerData is the part of an answer a reader looks for: the address, or the
// name an alias or pointer leads to. Records whose data is free text — TXT and
// the like — are left out rather than copied into the trail.
func answerData(body dnsmessage.ResourceBody) string {
	switch record := body.(type) {
	case *dnsmessage.AResource:
		return netip.AddrFrom4(record.A).String()
	case *dnsmessage.AAAAResource:
		return netip.AddrFrom16(record.AAAA).String()
	case *dnsmessage.CNAMEResource:
		return strings.TrimSuffix(record.CNAME.String(), ".")
	case *dnsmessage.PTRResource:
		return strings.TrimSuffix(record.PTR.String(), ".")
	case *dnsmessage.NSResource:
		return strings.TrimSuffix(record.NS.String(), ".")
	case *dnsmessage.MXResource:
		return strings.TrimSuffix(record.MX.String(), ".")
	case *dnsmessage.SRVResource:
		return fmt.Sprintf("%s:%d", strings.TrimSuffix(record.Target.String(), "."), record.Port)
	}
	return ""
}

// rcodeName is an rcode as DNS tools print it, which is how a reader searches
// for one.
func rcodeName(rcode dnsmessage.RCode) string {
	switch rcode {
	case dnsmessage.RCodeSuccess:
		return "NOERROR"
	case dnsmessage.RCodeFormatError:
		return "FORMERR"
	case dnsmessage.RCodeServerFailure:
		return "SERVFAIL"
	case dnsmessage.RCodeNameError:
		return "NXDOMAIN"
	case dnsmessage.RCodeNotImplemented:
		return "NOTIMP"
	case dnsmessage.RCodeRefused:
		return "REFUSED"
	}
	return fmt.Sprintf("RCODE%d", rcode)
}

// truncated reports the TC bit of a DNS message's header.
func truncated(message []byte) bool {
	return len(message) >= 3 && message[2]&0x02 != 0
}

// readMessage and writeMessage frame one DNS message the way DNS over TCP, and
// so DNS over TLS, does: a two-byte big-endian length, then the message.
func readMessage(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	message := make([]byte, binary.BigEndian.Uint16(size[:]))
	if _, err := io.ReadFull(r, message); err != nil {
		return nil, err
	}
	return message, nil
}

func writeMessage(w io.Writer, message []byte) error {
	if len(message) > maxMessage {
		return fmt.Errorf("dns message of %d bytes exceeds %d", len(message), maxMessage)
	}
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(message))), message...))
	return err
}

// backoff is the pause between failed accepts: 5ms, doubling to maxRetryDelay,
// and back to nothing on the first success.
type backoff struct{ delay time.Duration }

func (b *backoff) wait(ctx context.Context) {
	if b.delay == 0 {
		b.delay = 5 * time.Millisecond
	} else {
		b.delay = min(2*b.delay, maxRetryDelay)
	}
	timer := time.NewTimer(b.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (b *backoff) reset() { b.delay = 0 }

// SystemUpstream is the first nameserver in resolvConf, as a host:port. In the
// pool container that is Docker's embedded resolver, which, unlike a
// sandbox's, forwards external names: the pool is also on a network with a
// route out.
func SystemUpstream(resolvConf string) (string, error) {
	file, err := os.Open(resolvConf)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil {
			return "", fmt.Errorf("%s: nameserver %q: %w", resolvConf, fields[1], err)
		}
		return netip.AddrPortFrom(addr.WithZone(""), Port).String(), nil
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s names no nameserver", resolvConf)
}
