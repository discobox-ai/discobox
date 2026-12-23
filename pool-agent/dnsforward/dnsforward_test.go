package dnsforward

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/discobox-ai/discobox/proxy"
)

// udpAnswer is the fake upstream's UDP answer to query: the start of a DNS
// header with the TC bit clear, then the query echoed back.
func udpAnswer(query string) string { return "\x00\x00\x00answer:" + query }

// startUpstream answers each message over UDP with udpAnswer and over TCP with
// "tcp:" + the message, on one port. A query for a name starting "big" is answered over
// UDP with only a header with TC set, the way a resolver answers what does not
// fit a datagram.
func startUpstream(t *testing.T) string {
	t.Helper()
	udp, tcp := listenUDPAndTCP(t)
	t.Cleanup(func() { _ = udp.Close(); _ = tcp.Close() })
	go func() {
		buf := make([]byte, maxMessage)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			answer := []byte(udpAnswer(string(buf[:n])))
			if bytes.Contains(buf[:n], []byte("\x03big")) {
				answer = []byte{0, 0, 0x02} // just a header with TC set
			}
			_, _ = udp.WriteTo(answer, from)
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				for {
					message, err := readMessage(conn)
					if err != nil {
						return
					}
					if err := writeMessage(conn, append([]byte("tcp:"), message...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	return udp.LocalAddr().String()
}

// listenUDPAndTCP binds UDP and TCP on one loopback port, the way a resolver
// listens. The kernel picks a free TCP port first, since TCP is where system
// listeners and reserved ranges live (Windows holds ports from 49664 up on
// the wildcard address), but nothing reserves the same number for UDP; a
// refused UDP bind gives the TCP port back and tries another. Any refusal is
// retried: Windows reports a held port as WSAEADDRINUSE or WSAEACCES, neither
// of which is syscall.EADDRINUSE.
func listenUDPAndTCP(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	var config net.ListenConfig
	var refused error
	for range 100 {
		tcp, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := tcp.Addr().(*net.TCPAddr).Port
		udp, err := config.ListenPacket(t.Context(), "udp", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)).String())
		if err == nil {
			return udp, tcp
		}
		_ = tcp.Close()
		refused = err
	}
	t.Fatalf("no loopback port was free for both TCP and UDP: %v", refused)
	return nil, nil
}

type certs struct {
	server  *tls.Config
	clients map[string]*tls.Config
}

// newCerts issues the pool's server certificate and a client certificate per
// sandbox from one CA, the way the pool proxy's bundle does.
func newCerts(t *testing.T, sandboxes ...string) certs {
	t.Helper()
	prepared, err := proxy.PrepareCertificates(proxy.PrepareOptions{
		Dir:         t.TempDir(),
		ServerHosts: []string{"127.0.0.1"},
		ClientIDs:   sandboxes,
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := prepared.Bundle
	caPEM, err := os.ReadFile(bundle.MTLSCAPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	out := certs{
		server: &tls.Config{
			Certificates: []tls.Certificate{bundle.ServerCert},
			ClientCAs:    bundle.ClientCAPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS12,
		},
		clients: map[string]*tls.Config{},
	}
	for id, material := range prepared.Clients {
		pair, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
		if err != nil {
			t.Fatal(err)
		}
		out.clients[id] = &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	}
	return out
}

// audited is a trail that collects what it is handed, and has no room for a
// lookup of the names in full.
type audited struct {
	mu     sync.Mutex
	events []proxy.DNSAuditEvent
	full   map[string]bool
}

func (a *audited) AdmitDNS(event proxy.DNSAuditEvent) (*proxy.AuditAdmission, bool) {
	return nil, !a.full[event.Name]
}

func (a *audited) RecordDNS(event proxy.DNSAuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, event)
}

func (a *audited) all() []proxy.DNSAuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]proxy.DNSAuditEvent(nil), a.events...)
}

func startServer(t *testing.T, serverTLS *tls.Config, upstream string) string {
	addr, _ := startAuditedServer(t, serverTLS, upstream)
	return addr
}

func startAuditedServer(t *testing.T, serverTLS *tls.Config, upstream string) (string, *audited) {
	t.Helper()
	trail := &audited{full: map[string]bool{"full.example.com": true}}
	var config net.ListenConfig
	tcp, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { New(nil, upstream, trail).Serve(ctx, tls.NewListener(tcp, serverTLS)); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return tcp.Addr().String(), trail
}

func dial(t *testing.T, addr string, clientTLS *tls.Config) *tls.Conn {
	t.Helper()
	dialer := tls.Dialer{Config: clientTLS}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn.(*tls.Conn)
}

func ask(t *testing.T, conn net.Conn, query string) string {
	t.Helper()
	if err := writeMessage(conn, []byte(query)); err != nil {
		t.Fatal(err)
	}
	answer, err := readMessage(conn)
	if err != nil {
		t.Fatal(err)
	}
	return string(answer)
}

func TestServerAnswersSeveralQueriesOnOneConnection(t *testing.T) {
	c := newCerts(t, "sbx_a")
	conn := dial(t, startServer(t, c.server, startUpstream(t)), c.clients["sbx_a"])
	for _, name := range []string{"first.example.", "second.example."} {
		query := string(dnsQuery(t, name, dnsmessage.TypeA))
		if got, want := ask(t, conn, query), udpAnswer(query); got != want {
			t.Fatalf("answer = %q, want %q", got, want)
		}
	}
}

func TestServerRetriesATruncatedAnswerOverTCP(t *testing.T) {
	c := newCerts(t, "sbx_a")
	conn := dial(t, startServer(t, c.server, startUpstream(t)), c.clients["sbx_a"])
	query := string(dnsQuery(t, "big.example.", dnsmessage.TypeTXT))
	if got, want := ask(t, conn, query), "tcp:"+query; got != want {
		t.Fatalf("answer = %q, want %q", got, want)
	}
}

func TestServerRefusesAClientWithoutACertificate(t *testing.T) {
	c := newCerts(t, "sbx_a")
	addr := startServer(t, c.server, startUpstream(t))
	anonymous := c.clients["sbx_a"].Clone()
	anonymous.Certificates = nil
	dialer := tls.Dialer{Config: anonymous}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return // refused during the handshake
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// TLS 1.3 finishes the client's side of the handshake before the server
	// has checked its certificate; the refusal arrives on first use.
	_ = writeMessage(conn, []byte("q"))
	if _, err := readMessage(conn); err == nil {
		t.Fatal("answered a client that presented no certificate")
	}
}

func TestServerCapsConnectionsPerSandbox(t *testing.T) {
	c := newCerts(t, "sbx_a", "sbx_b")
	addr := startServer(t, c.server, startUpstream(t))
	// Each held connection is answered once, so it has been admitted before
	// the next is opened.
	query := string(dnsQuery(t, "first.example.", dnsmessage.TypeA))
	for range maxConnsPerClient {
		ask(t, dial(t, addr, c.clients["sbx_a"]), query)
	}
	over := dial(t, addr, c.clients["sbx_a"])
	_ = writeMessage(over, []byte("q"))
	// Closing with the client's query unread can report a TCP reset/abort
	// instead of EOF, particularly on Windows. A timeout is not a refusal.
	var readErr net.Error
	if n, err := over.Read(make([]byte, 1)); n != 0 || err == nil || (errors.As(err, &readErr) && readErr.Timeout()) {
		t.Fatalf("connection over the sandbox's cap: read = %d, %v, want a closed connection", n, err)
	}
	// Another sandbox is not starved by the first one's connections.
	if got := ask(t, dial(t, addr, c.clients["sbx_b"]), query); got != udpAnswer(query) {
		t.Fatalf("other sandbox's answer = %q", got)
	}
}

// The source cap is taken at accept, so connections that never complete a
// handshake — no certificate at all — are bounded too.
func TestServerCapsUnauthenticatedConnectionsPerSource(t *testing.T) {
	c := newCerts(t, "sbx_a")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		listener := &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
		server := New(nil, "", nil)
		go server.Serve(ctx, tls.NewListener(listener, c.server))
		connect := func() net.Conn {
			client, accepted := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			listener.connections <- accepted
			return client
		}
		for range maxConnsPerSource {
			connect()
		}
		// Wait until every accepted connection is blocked in its handshake.
		// Pipes all have the same source (the zero Addr), so they share a cap.
		// Fake time does not advance while this goroutine can still run.
		synctest.Wait()
		server.mu.Lock()
		held := server.total
		server.mu.Unlock()
		if held != maxConnsPerSource {
			t.Fatalf("held connections = %d, want %d", held, maxConnsPerSource)
		}
		over := connect()
		synctest.Wait()
		// A broken cap must fail before the held handshakes expire and free
		// their slots. This is fake time, independent of runner load.
		if err := over.SetReadDeadline(time.Now().Add(queryTimeout / 2)); err != nil {
			// net.Pipe reports ErrClosedPipe when the peer already closed.
			if !errors.Is(err, io.ErrClosedPipe) {
				t.Fatal(err)
			}
		}
		var readErr net.Error
		if n, err := over.Read(make([]byte, 1)); n != 0 || err == nil || (errors.As(err, &readErr) && readErr.Timeout()) {
			t.Fatalf("connection over the source cap: read = %d, %v, want a closed connection", n, err)
		}
	})
}

// pipeListener keeps accept and TLS handshakes inside synctest's fake clock;
// real network I/O would leave the test dependent on wall-clock scheduling.
type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// The pool's tunnel listener splices every sandbox behind the edge from an
// address of its own, which is not capped as one source; any other loopback
// source, which a sandbox can reach through its proxy, still is.
func TestServerExemptsOnlyTheSourceItIsTold(t *testing.T) {
	c := newCerts(t, "sbx_a")
	server := New(nil, startUpstream(t), &audited{})
	exempt := netip.MustParseAddr("127.0.0.2")
	server.ExemptSource(exempt)
	if !server.capped(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("127.0.0.1 is uncapped")
	}
	if server.capped(exempt) {
		t.Fatal("the exempt source is capped")
	}
	if !New(nil, "", nil).capped(netip.Addr{}) {
		t.Fatal("a server exempting nothing does not cap the zero address")
	}

	var config net.ListenConfig
	tcp, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { server.Serve(ctx, tls.NewListener(tcp, c.server)); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	dialer := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(exempt, 0))}
	for range maxConnsPerSource {
		conn, err := dialer.DialContext(t.Context(), "tcp", tcp.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	tlsDialer := tls.Dialer{NetDialer: &dialer, Config: c.clients["sbx_a"]}
	conn, err := tlsDialer.DialContext(t.Context(), "tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	query := string(dnsQuery(t, "first.example.", dnsmessage.TypeA))
	if got := ask(t, conn, query); got != udpAnswer(query) {
		t.Fatalf("answer past the per-source count from the exempt source = %q", got)
	}
}

func TestServeReturnsOnCancel(t *testing.T) {
	c := newCerts(t)
	var config net.ListenConfig
	tcp, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		New(nil, "127.0.0.1:1", &audited{}).Serve(ctx, tls.NewListener(tcp, c.server))
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestSystemUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		wantErr             bool
	}{
		{name: "docker embedded", content: "# Generated by Docker Engine.\nnameserver 127.0.0.11\nsearch .\noptions ndots:0\n", want: "127.0.0.11:53"},
		{name: "first of several", content: "nameserver 10.0.0.2\nnameserver 10.0.0.3\n", want: "10.0.0.2:53"},
		{name: "ipv6", content: "nameserver fd00::1\n", want: "[fd00::1]:53"},
		{name: "none", content: "search .\n", wantErr: true},
		{name: "malformed", content: "nameserver not-an-ip\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "resolv.conf")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := SystemUpstream(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SystemUpstream = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("SystemUpstream = %q, want %q", got, tc.want)
			}
		})
	}
}

// Every query is audited under the sandbox its certificate names, whatever
// came of it.
func TestServerAuditsEachQueryUnderItsSandbox(t *testing.T) {
	c := newCerts(t, "sbx_a")
	addr, trail := startAuditedServer(t, c.server, startUpstream(t))
	conn := dial(t, addr, c.clients["sbx_a"])
	for _, name := range []string{"first.example.", "second.example."} {
		ask(t, conn, string(dnsQuery(t, name, dnsmessage.TypeA)))
	}
	events := trail.all()
	if len(events) != 2 {
		t.Fatalf("audited %d queries, want 2", len(events))
	}
	for _, event := range events {
		if event.ClientID != "sbx_a" || !strings.Contains(event.ClientSubject, "sbx_a") || event.ClientSerial == "" {
			t.Fatalf("event identity = %q %q %q", event.ClientID, event.ClientSubject, event.ClientSerial)
		}
		if event.Time.IsZero() {
			t.Fatal("event has no time")
		}
		if !strings.HasSuffix(event.Name, ".example") || event.Type != "A" {
			t.Fatalf("event question = %q %q", event.Name, event.Type)
		}
	}
}

func dnsQuery(t *testing.T, name string, qtype dnsmessage.Type) []byte {
	t.Helper()
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, RecursionDesired: true})
	_ = builder.StartQuestions()
	_ = builder.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: qtype, Class: dnsmessage.ClassINET})
	message, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func TestAuditEventReadsTheQuestionAndOutcome(t *testing.T) {
	query := dnsQuery(t, "WWW.Example.COM.", dnsmessage.TypeA)
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
	_ = builder.StartQuestions()
	_ = builder.Question(dnsmessage.Question{Name: dnsmessage.MustNewName("www.example.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	_ = builder.StartAnswers()
	rh := func(name string) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: 60}
	}
	_ = builder.CNAMEResource(rh("www.example.com."), dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("edge.example.net.")})
	_ = builder.AResource(rh("edge.example.net."), dnsmessage.AResource{A: [4]byte{192, 0, 2, 7}})
	_ = builder.TXTResource(rh("edge.example.net."), dnsmessage.TXTResource{TXT: []string{"free text stays out"}})
	answer, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}

	event := withOutcome(questionEvent(query), answer, nil)
	if event.Name != "www.example.com" || event.Type != "A" || event.RCode != "NOERROR" || event.Error != "" {
		t.Fatalf("event = %+v", event)
	}
	if got := strings.Join(event.Answers, ","); got != "edge.example.net,192.0.2.7" {
		t.Fatalf("answers = %q", got)
	}

	failed := withOutcome(questionEvent(dnsQuery(t, "gone.example.com.", dnsmessage.TypeAAAA)), nil, errors.New("upstream timed out"))
	if failed.Name != "gone.example.com" || failed.Type != "AAAA" || failed.RCode != "" || failed.Error != "upstream timed out" {
		t.Fatalf("failed exchange = %+v", failed)
	}

	nx := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true, RCode: dnsmessage.RCodeNameError})
	nxAnswer, _ := nx.Finish()
	if got := withOutcome(questionEvent(query), nxAnswer, nil).RCode; got != "NXDOMAIN" {
		t.Fatalf("rcode = %q, want NXDOMAIN", got)
	}
}

// A drain closes a connection with no query in flight at once, rather than
// waiting the minute its stub would keep it, and Wait returns: the stub
// redials, which reaches the proxy taking over.
func TestADrainClosesAnIdleConnection(t *testing.T) {
	c := newCerts(t, "sbx_a")
	var config net.ListenConfig
	tcp, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := New(nil, startUpstream(t), &audited{})
	served := make(chan struct{})
	go func() { server.Serve(context.Background(), tls.NewListener(tcp, c.server)); close(served) }()
	conn := dial(t, tcp.Addr().String(), c.clients["sbx_a"])
	query := string(dnsQuery(t, "first.example.", dnsmessage.TypeA))
	if got, want := ask(t, conn, query), udpAnswer(query); got != want {
		t.Fatalf("answer = %q, want %q", got, want)
	}

	// The proxy drains: it closes its listener, then drains.
	_ = tcp.Close()
	<-served
	server.Drain()
	wait, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Wait(wait); err != nil {
		t.Fatalf("an idle connection held the drain: %v", err)
	}
	if _, err := readMessage(conn); err == nil {
		t.Fatal("the idle connection is still open after the drain")
	}
}

// A lookup the trail has no room for is answered REFUSED, with its ID and its
// question, and never reaches the upstream, which would carry the name out
// unrecorded. The connection stays open for the next one.
func TestALookupTheTrailHasNoRoomForIsRefusedAndNotSent(t *testing.T) {
	c := newCerts(t, "sbx_a")
	udp, tcp := listenUDPAndTCP(t)
	defer func() { _ = udp.Close(); _ = tcp.Close() }()
	addr, trail := startAuditedServer(t, c.server, udp.LocalAddr().String())
	conn := dial(t, addr, c.clients["sbx_a"])

	query := dnsQuery(t, "full.example.com.", dnsmessage.TypeTXT)
	for range 2 {
		var answer dnsmessage.Message
		if err := answer.Unpack([]byte(ask(t, conn, string(query)))); err != nil {
			t.Fatal(err)
		}
		if !answer.Response || answer.RCode != dnsmessage.RCodeRefused || answer.ID != 1 || !answer.RecursionDesired ||
			len(answer.Questions) != 1 || answer.Questions[0].Name.String() != "full.example.com." || answer.Questions[0].Type != dnsmessage.TypeTXT {
			t.Fatalf("answer = %+v, want REFUSED to the question asked", answer)
		}
	}
	_ = udp.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, _, err := udp.ReadFrom(make([]byte, 512)); err == nil {
		t.Fatalf("the upstream was sent %d bytes of a refused lookup", n)
	}
	if events := trail.all(); len(events) != 0 {
		t.Fatalf("recorded %+v: the trail had no room", events)
	}
}

// A dot inside a label is allowed in DNS, so the lookup is sent. The trail names
// it with the dot escaped, which no other name is recorded as.
func TestANameWithADotInsideALabelIsSentAndRecorded(t *testing.T) {
	c := newCerts(t, "sbx_a")
	addr, trail := startAuditedServer(t, c.server, startUpstream(t))
	conn := dial(t, addr, c.clients["sbx_a"])
	query := dnsQuery(t, "My-Printer._ipp._tcp.example.", dnsmessage.TypeSRV)
	query = bytes.Replace(query, []byte("My-Printer"), []byte("My.Printer"), 1)
	if got := ask(t, conn, string(query)); got != udpAnswer(string(query)) {
		t.Fatalf("answer = %q", got)
	}
	events := trail.all()
	if len(events) != 1 || events[0].Name != `my\.printer._ipp._tcp.example` || events[0].Type != "SRV" {
		t.Fatalf("recorded %+v", events)
	}
}

// Names that differ only in bytes that are not text are recorded as different
// names: a name can carry data out, and the trail says which.
func TestANamesBytesAreRecordedAsTheyWereSent(t *testing.T) {
	for bytesSent, want := range map[string]string{
		"\xff\x01\x80 ": `\255\001\128\032.evil.example`,
		"\xfe\x01\x80 ": `\254\001\128\032.evil.example`,
		`A\.z`:          `a\\\.z.evil.example`,
	} {
		query := bytes.Replace(dnsQuery(t, "labl.evil.example.", dnsmessage.TypeA), []byte("labl"), []byte(bytesSent), 1)
		if event := questionEvent(query); event.Name != want || event.Error != "" {
			t.Errorf("%q recorded as %q (%s), want %q", bytesSent, event.Name, event.Error, want)
		}
	}
}

// A query is refused, recorded with why, and never sent when the trail cannot
// name what it asks for: the name could carry data out unrecorded.
func TestAQueryWithoutOneReadableQuestionIsRefusedAndNotSent(t *testing.T) {
	c := newCerts(t, "sbx_a")
	udp, tcp := listenUDPAndTCP(t)
	defer func() { _ = udp.Close(); _ = tcp.Close() }()
	addr, trail := startAuditedServer(t, c.server, udp.LocalAddr().String())

	one := dnsQuery(t, "secret.evil.example.", dnsmessage.TypeA)
	compressed := append(append([]byte{}, one[:12]...), 0xc0, 4, 0, 1, 0, 1)
	two := dnsQuery(t, "harmless.example.", dnsmessage.TypeA)
	two = append(two, dnsQuery(t, "secret.evil.example.", dnsmessage.TypeA)[12:]...)
	two[5] = 2
	none := dnsQuery(t, "harmless.example.", dnsmessage.TypeA)[:12]
	none[5] = 0
	cases := []struct {
		query []byte
		want  string
	}{
		{one[:len(one)-3], "query does not decode: its question is cut short"},
		{one[:20], "query does not decode: its name is cut short"},
		{compressed, "query does not decode: its name is too long or compressed"},
		{two, "query does not decode: it has 2 questions"},
		{none, "query does not decode: it has 0 questions"},
	}
	conn := dial(t, addr, c.clients["sbx_a"])
	for i, tc := range cases {
		var answer dnsmessage.Message
		if err := answer.Unpack([]byte(ask(t, conn, string(tc.query)))); err != nil {
			t.Fatal(err)
		}
		if !answer.Response || answer.RCode != dnsmessage.RCodeRefused || answer.ID != 1 {
			t.Fatalf("answer %d = %+v, want REFUSED", i, answer)
		}
	}
	// One too short to be answered is recorded as well.
	if err := writeMessage(conn, []byte("short")); err != nil {
		t.Fatal(err)
	}
	if _, err := readMessage(conn); err == nil {
		t.Fatal("a message without a header was answered")
	}
	_ = udp.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, _, err := udp.ReadFrom(make([]byte, 512)); err == nil {
		t.Fatalf("the upstream was sent %d bytes of a refused query", n)
	}
	events := trail.all()
	if len(events) != len(cases)+1 {
		t.Fatalf("recorded %d queries, want %d", len(events), len(cases)+1)
	}
	for i, event := range events {
		want := "query does not decode"
		if i < len(cases) {
			want = cases[i].want
		}
		if event.ClientID != "sbx_a" || event.Name != "" || !strings.HasPrefix(event.Error, want) {
			t.Fatalf("query %d recorded as %+v, want the error %q", i, event, want)
		}
	}
}

// A refused message whose question does not decode is answered by its header
// alone, and one shorter than a header is not answered.
func TestRefusalOfWhatDoesNotDecode(t *testing.T) {
	garbled := append([]byte{0, 7, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}, 0xff)
	answer, err := refusal(garbled)
	if err != nil {
		t.Fatal(err)
	}
	var message dnsmessage.Message
	if err := message.Unpack(answer); err != nil || message.ID != 7 || message.RCode != dnsmessage.RCodeRefused || len(message.Questions) != 0 {
		t.Fatalf("refusal = %+v, %v", message, err)
	}
	if answer, err := refusal(garbled[:11]); err == nil {
		t.Fatalf("a message without a header was answered %v", answer)
	}
}
