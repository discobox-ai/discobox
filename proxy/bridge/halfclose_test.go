package bridge_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// answerAfterEOF reads conn to its end, then answers with what it read and
// closes: a server that only replies once its client has finished sending.
func answerAfterEOF(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	request, err := io.ReadAll(conn)
	if err != nil {
		return
	}
	time.Sleep(50 * time.Millisecond)
	_, _ = io.WriteString(conn, "answer to "+string(request))
}

// A client that sends its request and half-closes reads the whole answer and
// a clean EOF, whether the bridge carries it to the pool or to a local origin.
func TestForwarderPassesAClientHalfCloseThrough(t *testing.T) {
	t.Run("pool", func(t *testing.T) {
		conn := poolForwarder(t, func(conn *tls.Conn) { answerAfterEOF(conn) })
		halfCloseAndRead(t, conn, "\x05\x01\x00", "answer to \x05\x01\x00")
	})

	t.Run("direct", func(t *testing.T) {
		var listenConfig net.ListenConfig
		origin, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = origin.Close() })
		go func() {
			for {
				conn, err := origin.Accept()
				if err != nil {
					return
				}
				go answerAfterEOF(conn)
			}
		}()
		conn := localForwarder(t, "127.0.0.0/8")
		target := origin.Addr().String()
		if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		reader := bufio.NewReader(conn)
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("read CONNECT response: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT = %s; want 200", resp.Status)
		}
		halfCloseAndRead(t, &bufferedConn{conn, reader}, "ping", "answer to ping")
	})
}

// poolForwarder starts a bridge to a pool service that hands each connection
// to serve, and returns a client connection to the bridge.
func poolForwarder(t *testing.T, serve func(*tls.Conn)) net.Conn {
	t.Helper()
	prepared := poolMaterial(t)
	address := serveForwarder(t, dialConfig(prepared.Clients["sandbox-1"], unixPool(t, prepared.Bundle, serve), poolServerName))
	var dialer net.Dialer
	conn, err := dialer.DialContext(context.Background(), "tcp", address)
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func halfCloseAndRead(t *testing.T, conn net.Conn, request, want string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw := conn
	if b, ok := conn.(*bufferedConn); ok {
		raw = b.Conn
	}
	if err := raw.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil || string(answer) != want {
		t.Fatalf("after a half-close the client read %q, %v; want %q and a clean EOF", answer, err, want)
	}
}

// A client that sends its request and closes fully, rather than half-closing,
// does not leave the bridge holding the far side: the answer's write to the
// gone client fails, and the bridge closes its connection to the far side,
// whose own writes then fail.
func TestForwarderDropsTheFarSideOfAClientThatHasGone(t *testing.T) {
	t.Run("pool", func(t *testing.T) {
		dropped := make(chan error, 1)
		conn := poolForwarder(t, func(conn *tls.Conn) { dropped <- answerUntilDropped(conn) })
		if _, err := io.WriteString(conn, "\x05\x01\x00"); err != nil {
			t.Fatalf("write: %v", err)
		}
		_ = conn.Close()
		waitDropped(t, dropped)
	})

	t.Run("direct", func(t *testing.T) {
		var listenConfig net.ListenConfig
		origin, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = origin.Close() })
		dropped := make(chan error, 1)
		go func() {
			conn, err := origin.Accept()
			if err != nil {
				return
			}
			dropped <- answerUntilDropped(conn)
		}()
		conn := localForwarder(t, "127.0.0.0/8")
		target := origin.Addr().String()
		if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("read CONNECT response: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT = %s; want 200", resp.Status)
		}
		if _, err := io.WriteString(conn, "ping"); err != nil {
			t.Fatalf("write: %v", err)
		}
		_ = conn.Close()
		waitDropped(t, dropped)
	})
}

// answerUntilDropped reads conn to its end, then writes to it until a write
// fails, and returns that failure: a far side that answers at length, which
// only the bridge closing its connection stops.
func answerUntilDropped(conn net.Conn) error {
	defer func() { _ = conn.Close() }()
	if _, err := io.ReadAll(conn); err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
	for {
		if _, err := io.WriteString(conn, "more of the answer\n"); err != nil {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitDropped(t *testing.T, dropped <-chan error) {
	t.Helper()
	select {
	case err := <-dropped:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("the far side's writes ran to their deadline: the bridge held the connection after its client closed")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the far side was never dropped after its client closed")
	}
}
