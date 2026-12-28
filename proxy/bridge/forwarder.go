// Package bridge implements the sandbox-local forwarding proxy that accepts
// plaintext proxy traffic inside a sandbox and forwards it to the pool proxy
// over mTLS, except HTTP proxy requests for the sandbox's own networks, which
// it connects directly. The pool agent's build forwarder uses it the same way inside a
// build's network namespace. It is intentionally dependency-light so the
// sandbox-agent binary can embed it without importing the full pool proxy
// stack.
//
// Its Dialer is how anything in a sandbox reaches a pool service: the URL's
// scheme picks the transport through wire, and the sandbox's client
// certificate rides on top of whichever one it is.
package bridge

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/discobox-ai/discobox/proxy/bridge"

// Forwarder forwards sandbox-local plaintext proxy traffic to the pool proxy
// over mTLS. It is protocol agnostic, so HTTP and SOCKS traffic both flow
// through the pool proxy's protocol detector.
type Forwarder struct {
	ctx           context.Context
	listenAddress string
	worker        *Dialer
	localSubnets  func() []string

	// connMu guards listeners and conns, the closing of closed, and every
	// wg.Add that Close waits on: each happens under it after a check of
	// closed, so a Close racing a starting Serve or an Accept either sees
	// what it started, or stops it from starting at all.
	connMu sync.Mutex
	// listeners are every listener Serve runs on: the egress bridge serves
	// its loopback port and the SSH personality's socket (Socket).
	listeners []net.Listener
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
	closed    chan struct{}
}

// Config controls a sandbox-local forwarder.
type Config struct {
	ListenAddress string
	// Pool is how the forwarder reaches the pool proxy: its URL, the name
	// its certificate is verified as, discobox's answer for that name, and
	// the sandbox's material. A bridge config gives it whole (File.Dial).
	Pool DialConfig

	// LocalSubnets lists, as CIDRs, the networks this host is directly
	// connected to. A connection whose first request is an HTTP proxy request
	// for an IP address inside one is connected directly rather than sent to the pool proxy, which cannot
	// reach a sandbox's own networks. NO_PROXY names the same subnets, but
	// not every client can match a CIDR there: Node's built-in fetch matches
	// only exact hosts and name suffixes. Nil forwards everything.
	//
	// It is called when such a request arrives, never cached: the nested
	// Docker bridge and user-created networks appear after boot.
	LocalSubnets func() []string
}

// New creates a sandbox-local forwarder.
func New(ctx context.Context, cfg Config) (*Forwarder, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = "127.0.0.1:0"
	}
	worker, err := NewDialer(cfg.Pool)
	if err != nil {
		return nil, err
	}
	return &Forwarder{
		ctx:           ctx,
		listenAddress: cfg.ListenAddress,
		worker:        worker,
		localSubnets:  cfg.LocalSubnets,
		conns:         map[net.Conn]struct{}{},
		closed:        make(chan struct{}),
	}, nil
}

// ListenAndServe starts the local forwarding listener.
func (f *Forwarder) ListenAndServe() error {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(f.ctx, "tcp", f.listenAddress)
	if err != nil {
		return err
	}
	return f.Serve(listener)
}

// Serve runs the forwarder's accept loop on an already-open listener, such as
// one systemd passed via socket activation (see
// github.com/coreos/go-systemd/v22/activation). ListenAndServe is Serve over a
// listener this Forwarder dials itself. It may run on several listeners at
// once, each its own call, and Close stops them all. On a forwarder already
// closed it closes listener and returns nil without serving.
func (f *Forwarder) Serve(listener net.Listener) error {
	f.connMu.Lock()
	select {
	case <-f.closed:
		f.connMu.Unlock()
		_ = listener.Close()
		return nil
	default:
	}
	f.listeners = append(f.listeners, listener)
	f.connMu.Unlock()
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-f.closed:
				return nil
			default:
				return err
			}
		}
		if !f.admit(conn) {
			_ = conn.Close()
			return nil
		}
		go f.forward(conn)
	}
}

// Close stops the forwarder and closes active connections.
func (f *Forwarder) Close() error {
	f.connMu.Lock()
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	for _, listener := range f.listeners {
		_ = listener.Close()
	}
	for conn := range f.conns {
		_ = conn.Close()
	}
	f.connMu.Unlock()
	done := make(chan struct{})
	go func() {
		f.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
	}
	return nil
}

// Addr returns the address of the first listener served, once one is.
func (f *Forwarder) Addr() net.Addr {
	if f == nil {
		return nil
	}
	f.connMu.Lock()
	defer f.connMu.Unlock()
	if len(f.listeners) == 0 {
		return nil
	}
	return f.listeners[0].Addr()
}

func (f *Forwarder) forward(local net.Conn) {
	ctx, span := otel.Tracer(tracerName).Start(f.ctx, "proxy.bridge.connection",
		trace.WithAttributes(attribute.String("proxy.worker.address", f.worker.URL())),
	)
	defer span.End()
	defer f.wg.Done()
	defer f.untrackConn(local)

	client := bufio.NewReaderSize(local, maxRequestLine)
	if target, connect, ok := f.localTarget(client); ok {
		span.SetAttributes(attribute.String("proxy.bridge.direct", target))
		f.direct(ctx, local, client, target, connect)
		return
	}

	worker, err := f.worker.Dial(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		// Log as well as trace: closing here surfaces to the sandbox process as
		// a bare connection reset, so without a log line every proxy failure
		// (expired or misnamed certificates, an unreachable pool) is invisible
		// from inside the sandbox and from the pool's journal alike.
		slog.Error("sandbox proxy bridge could not reach the pool proxy",
			"worker", f.worker.URL(), "error", err)
		answerUnreachable(local, client, err)
		_ = local.Close()
		return
	}
	f.trackConn(worker)
	defer f.untrackConn(worker)

	splice(local, worker, func() error {
		_, err := io.Copy(worker, client)
		return err
	})
}

// unreachableAnswerWait bounds how long a client that could not be carried
// is waited on for the start of its request, which says whether it can be
// answered.
const unreachableAnswerWait = 5 * time.Second

// answerUnreachable tells a client whose connection starts with an HTTP proxy
// request that the pool could not be reached, and why, with a 502 rather
// than a bare reset; one refused at the pool's edge is marked so
// (EdgeRefusedHeader, ADR 26-12-01-339 §1). A client that speaks anything
// else, SOCKS or TLS, is left to be closed: nothing it reads would say more.
func answerUnreachable(local net.Conn, client *bufio.Reader, cause error) {
	_ = local.SetReadDeadline(time.Now().Add(unreachableAnswerWait))
	line, ok := "", false
	if first, err := client.Peek(1); err == nil && first[0] >= 'A' && first[0] <= 'Z' {
		line, ok = peekLine(client)
	}
	_ = local.SetReadDeadline(time.Time{})
	if !ok || !proxyRequestLine(line) {
		return
	}
	body := "the sandbox's proxy bridge could not reach its pool: " + cause.Error() + "\n"
	head := "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain; charset=utf-8\r\nConnection: close\r\n"
	if errors.Is(cause, errEdgeRefused) {
		head += EdgeRefusedHeader + ": " + strconv.Itoa(http.StatusUnauthorized) + "\r\n"
	}
	_ = local.SetWriteDeadline(time.Now().Add(unreachableAnswerWait))
	_, _ = io.WriteString(local, head+"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
}

// proxyRequestLine reports whether line starts an HTTP proxy request: a
// CONNECT, or a request in absolute form.
func proxyRequestLine(line string) bool {
	method, rest, ok := strings.Cut(line, " ")
	if !ok {
		return false
	}
	target, version, ok := strings.Cut(rest, " ")
	if !ok || !strings.HasPrefix(version, "HTTP/") {
		return false
	}
	return method == http.MethodConnect || strings.Contains(target, "://")
}

// spliceLinger bounds how long splice keeps reading a client after the remote
// side has ended.
const spliceLinger = 5 * time.Second

// spliceDrain is how long splice reads a client once spliceLinger has closed
// remote under a toRemote blocked writing to it: what the client sent while
// it waited is still unread, and closing over it would reset the client.
const spliceDrain = time.Second

// splice copies remote's bytes to local while toRemote sends local's the other
// way, until both directions have ended.
//
// When the client's direction ends at its EOF, remote is half-closed, not
// closed: a client that sends its request and shuts down its sending side
// still reads the answer. That EOF cannot tell a half-close from a client that
// has gone, so nothing bounds the wait for remote's answer; a client that has
// gone is found by the answer's write to it failing, which ends the other
// direction, and the caller's deferred untrackConn then closes remote. When
// the client's direction ends in an error instead (a reset, or Close closing
// local), the client is known to be gone and remote is closed outright.
//
// When remote ends first, local is half-closed in turn, not closed: a socket
// closed with input unread resets, and a client still sending (a WebSocket
// the pool proxy refused mid-stream) would lose its send and, on some hosts,
// what remote sent it. local is then read, still forwarded while remote takes
// it and discarded after, until the client ends its side or spliceLinger
// passes; at that bound remote is closed too, so a toRemote blocked writing to
// a far side that stopped reading returns, and the client is then read for
// spliceDrain more, so one that has finished its send ends cleanly.
func splice(local, remote net.Conn, toRemote func() error) {
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		if err := toRemote(); err != nil {
			_ = remote.Close()
			return
		}
		closeWrite(remote)
	}()
	_, _ = io.Copy(local, remote)

	closeWrite(local)
	_ = local.SetReadDeadline(time.Now().Add(spliceLinger))
	bound := time.AfterFunc(spliceLinger, func() { _ = remote.Close() })
	<-sent
	if !bound.Stop() {
		_ = local.SetReadDeadline(time.Now().Add(spliceDrain))
	}
	_, _ = io.Copy(io.Discard, local)
	_ = local.Close()
}

// closeWrite ends the sending direction of conn: a half-close where conn has
// one (a *tls.Conn to the pool, a *net.TCPConn to a local origin or to the
// client), and a full close where it does not or the half-close fails, so the
// far side is never left waiting on a direction that has ended.
func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok && half.CloseWrite() == nil {
		return
	}
	_ = conn.Close()
}

func (f *Forwarder) trackConn(conn net.Conn) {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	f.conns[conn] = struct{}{}
}

// admit tracks an accepted connection for Close to close and wait on, unless
// the forwarder has closed.
func (f *Forwarder) admit(conn net.Conn) bool {
	f.connMu.Lock()
	defer f.connMu.Unlock()
	select {
	case <-f.closed:
		return false
	default:
	}
	f.conns[conn] = struct{}{}
	f.wg.Add(1)
	return true
}

func (f *Forwarder) untrackConn(conn net.Conn) {
	_ = conn.Close()
	f.connMu.Lock()
	defer f.connMu.Unlock()
	delete(f.conns, conn)
}
