package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/x/gormdb"
	netproxy "golang.org/x/net/proxy"
)

func TestSOCKSProxyMTLSIdentityDeniedAudit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}

	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording: RecordingConfig{
			Enabled:   true,
			QueueSize: 16,
		},
		Allowlist: AllowlistConfig{
			Clients: map[string][]string{"sandbox-1": {"example.com"}},
		},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	var closeOnce sync.Once
	closeServer := func() {
		closeOnce.Do(func() {
			if err := server.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("ListenAndServe() error = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for proxy shutdown")
			}
		})
	}
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)

	clientMaterial := prepared.Clients["sandbox-1"]
	clientCert, err := tls.LoadX509KeyPair(clientMaterial.ClientCertPath, clientMaterial.ClientKeyPath)
	if err != nil {
		t.Fatalf("load client certificate: %v", err)
	}
	caBytes, err := os.ReadFile(clientMaterial.MTLSCAPath)
	if err != nil {
		t.Fatalf("read mTLS CA: %v", err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caBytes) {
		t.Fatal("failed to parse mTLS CA")
	}

	dialer := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config: &tls.Config{
			RootCAs:      caPool,
			Certificates: []tls.Certificate{clientCert},
			MinVersion:   tls.VersionTLS12,
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write socks greeting: %v", err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil {
		t.Fatalf("read socks greeting: %v", err)
	}
	if greeting[0] != 0x05 || greeting[1] != 0x00 {
		t.Fatalf("unexpected greeting response: %#v", greeting)
	}

	request := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0, 1}
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("write socks connect: %v", err)
	}
	response := make([]byte, 10)
	if _, err := io.ReadFull(conn, response); err != nil {
		t.Fatalf("read socks response: %v", err)
	}
	if response[1] != 0x02 {
		t.Fatalf("SOCKS reply = %#x, want rule failure", response[1])
	}
	_ = conn.Close()

	closeServer()

	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var connect audit.SOCKSConnect
	if err := pools.Read.Where("client_id = ?", "sandbox-1").First(&connect).Error; err != nil {
		t.Fatalf("read socks audit: %v", err)
	}
	if connect.Allowed {
		t.Fatal("expected denied SOCKS connect")
	}
	if connect.Destination != "127.0.0.1" {
		t.Fatalf("Destination = %q", connect.Destination)
	}
}

// A SOCKS destination named in a host not written in ASCII is refused by the
// rule, so an entry for example.com does not admit `ｅxample.com` (#2491).
func TestSOCKSProxyRefusesAHostNotWrittenInASCII(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Allowlist:                 AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"example.com", "*"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	host := "ｅxample.com"
	conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write socks greeting: %v", err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil || greeting[1] != 0x00 {
		t.Fatalf("socks greeting = %#v, %v", greeting, err)
	}
	request := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}, host...)
	request = append(request, 0x01, 0xbb)
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("write socks connect: %v", err)
	}
	response := make([]byte, 10)
	if _, err := io.ReadFull(conn, response); err != nil {
		t.Fatalf("read socks response: %v", err)
	}
	_ = conn.Close()
	if response[1] != 0x02 {
		t.Fatalf("SOCKS reply = %#x, want rule failure", response[1])
	}

	if err := server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe() error = %v", err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var allowed int64
	if err := pools.Read.Model(&audit.SOCKSConnect{}).Where("client_id = ? AND allowed", "sandbox-1").Count(&allowed).Error; err != nil {
		t.Fatalf("read socks audit: %v", err)
	}
	if allowed != 0 {
		t.Fatalf("%d SOCKS connects audited as allowed, want none", allowed)
	}
}

// The SOCKS rule judges a CONNECT's name before anything looks it up
// (#2568): a restricted client cannot make the pool resolve a name its allow
// list refuses, and a refused name is audited, though it would not resolve.
// An allowed name is looked up by the dialer, and one whose lookup fails is
// still audited.
func TestSOCKSProxyJudgesANameBeforeLookingItUp(t *testing.T) {
	// A SOCKS connect goes through an upstream proxy the environment names,
	// which may answer for a name that does not resolve here.
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(name, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16},
		Allowlist:                 AllowlistConfig{Clients: map[string][]string{"sandbox-1": {"allowed.invalid"}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	addr := waitForAddr(t, server)

	connect := func(host string) byte {
		t.Helper()
		conn := dialProxyMTLS(ctx, t, addr.String(), prepared.Clients["sandbox-1"])
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
			t.Fatal(err)
		}
		request := append([]byte{0x05, 0x01, 0x00, 0x05, 0x01, 0x00, 0x03, byte(len(host))}, host...)
		if _, err := conn.Write(append(request, 0x01, 0xbb)); err != nil {
			t.Fatalf("write socks connect: %v", err)
		}
		response := make([]byte, 12)
		if _, err := io.ReadFull(conn, response); err != nil {
			t.Fatalf("read socks response: %v", err)
		}
		return response[3]
	}
	// .invalid names never resolve (RFC 6761). Before the fix the denied one
	// was looked up first, answered unreachable, and audited nowhere.
	if reply := connect("denied.invalid"); reply != 0x02 {
		t.Fatalf("denied name: SOCKS reply = %#x, want rule failure", reply)
	}
	if reply := connect("allowed.invalid"); reply == 0x00 || reply == 0x02 {
		t.Fatalf("allowed name that does not resolve: SOCKS reply = %#x, want a failed connect", reply)
	}

	if err := server.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe() error = %v", err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dbPath})
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	for host, allowed := range map[string]bool{"denied.invalid": false, "allowed.invalid": true} {
		var row audit.SOCKSConnect
		if err := pools.Read.Where("client_id = ? AND destination = ?", "sandbox-1", host).First(&row).Error; err != nil {
			t.Fatalf("read socks audit for %s: %v", host, err)
		}
		if row.Allowed != allowed {
			t.Errorf("%s audited allowed=%v, want %v", host, row.Allowed, allowed)
		}
	}
}

// The destination may be resolvable only by the upstream proxy. SOCKS must
// preserve the name until the upstream CONNECT, and record its refusal: the
// connect's allowed row, then a refused one under the same connection ID.
func TestSOCKSRecordsUpstreamConnectRefusal(t *testing.T) {
	const name = "ssh-fixture.invalid"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != name+":22" {
			http.Error(w, "unexpected target", http.StatusBadRequest)
			return
		}
		http.Error(w, "SSH port denied by fixture", http.StatusForbidden)
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial, database, closeServer := upstreamSOCKSFixture(t, upstream.URL)
	conn, err := dial(ctx, name+":22")
	if err == nil {
		_ = conn.Close()
		t.Error("upstream accepted SSH")
	}
	closeServer()

	pools, err := gormdb.Open(gormdb.Config{DSN: database})
	if err != nil {
		t.Fatal(err)
	}
	defer pools.Close()
	var rows []audit.SOCKSConnect
	if err := pools.Read.Where("client_id = ?", "sandbox-1").Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the connect allowed and then refused", rows)
	}
	allowed, refused := rows[0], rows[1]
	if !allowed.Allowed || allowed.Operation != "connect" || allowed.Destination != name || allowed.Port != 22 || allowed.ConnectionID == "" {
		t.Fatalf("first row = %+v, want the allowed connect with a connection ID", allowed)
	}
	if refused.Allowed || refused.Operation != "connect" || refused.Destination != name || refused.Port != 22 ||
		refused.ConnectionID != allowed.ConnectionID || !strings.Contains(refused.BlockedReason, "SSH port denied by fixture") {
		t.Fatalf("second row = %+v, want the refusal under connection %q", refused, allowed.ConnectionID)
	}
}

// A SOCKS tunnel through an http:// upstream proxy carries a half-close: a
// client that ends its writes still reads the answer the remote sends after
// it sees EOF. A wrapper over the upstream's connection with no CloseWrite
// made the relay close the tunnel, or report a half-close the remote never
// saw.
func TestSOCKSThroughAnUpstreamCarriesAHalfClose(t *testing.T) {
	const name = "half-close.invalid"
	remote, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	go func() {
		conn, err := remote.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		got, _ := io.ReadAll(conn)
		_, _ = conn.Write(append([]byte("answer to "), got...))
	}()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != name+":7" {
			http.Error(w, "unexpected target", http.StatusBadRequest)
			return
		}
		target, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", remote.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer target.Close()
		client, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		if _, err := client.Write([]byte("HTTP/1.1 200 OK\r\n\r\n")); err != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(target, buffered)
			_ = target.(*net.TCPConn).CloseWrite()
			close(done)
		}()
		_, _ = io.Copy(client, target)
		<-done
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial, _, _ := upstreamSOCKSFixture(t, upstream.URL)
	conn, err := dial(ctx, name+":7")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("question")); err != nil {
		t.Fatal(err)
	}
	// x/net's SOCKS conn embeds the TLS connection, which half-closes.
	tlsConn, ok := reflect.ValueOf(conn).Elem().FieldByName("Conn").Interface().(*tls.Conn)
	if !ok {
		t.Fatalf("the SOCKS conn wraps %T, want a TLS connection", conn)
	}
	if err := tlsConn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	if string(got) != "answer to question" {
		t.Fatalf("answer = %q, want %q", got, "answer to question")
	}
}

// upstreamSOCKSFixture runs a proxy whose upstream proxy is upstreamURL, and
// returns a SOCKS dialer of sandbox-1's through it, its audit database, and
// what closes it.
func upstreamSOCKSFixture(t *testing.T, upstreamURL string) (func(context.Context, string) (net.Conn, error), string, func()) {
	t.Helper()
	t.Setenv("NO_PROXY", "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	certs, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress: "127.0.0.1:0",
		DatabaseDSN:   database,
		CertDir:       certs.Bundle.Dir,
		Recording:     RecordingConfig{Enabled: true, QueueSize: 16},
		UpstreamProxy: upstreamURL,
	}, certs.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	closeServer := closeProxyServer(t, server, done)
	t.Cleanup(closeServer)
	addr := waitForAddr(t, server)
	material := certs.Clients["sandbox-1"]
	cert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("failed to load proxy CA")
	}
	dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	socks, err := netproxy.SOCKS5("tcp", addr.String(), nil, socksTLSDialer{dialer})
	if err != nil {
		t.Fatal(err)
	}
	contextDialer, ok := socks.(netproxy.ContextDialer)
	if !ok {
		t.Fatal("SOCKS dialer does not support context cancellation")
	}
	return func(ctx context.Context, addr string) (net.Conn, error) {
		return contextDialer.DialContext(ctx, "tcp", addr)
	}, database, closeServer
}

type socksTLSDialer struct{ *tls.Dialer }

func (d socksTLSDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}
