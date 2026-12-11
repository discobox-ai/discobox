package bridge

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A client direction that ends in an error, not an EOF (a reset, or Close
// closing the client's side while the far side was still being dialed),
// closes the far side outright: the client is known to be gone, so splice
// does not wait on a far side that stays silent.
func TestSpliceClosesTheFarSideWhenTheClientDirectionFails(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	silent := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		silent <- conn
	}()
	var dialer net.Dialer
	remote, err := dialer.DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	farSide := <-silent
	t.Cleanup(func() { _ = farSide.Close() })
	local, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })

	done := make(chan struct{})
	go func() {
		splice(local, remote, func() error { return errors.New("client reset") })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("splice held a silent far side after the client's direction failed")
	}
	_ = farSide.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(farSide); err != nil {
		t.Fatalf("the far side read %v; want the bridge's close as an EOF", err)
	}
}

// tcpPair returns both ends of a loopback TCP connection.
func tcpPair(t *testing.T) (dialed, accepted net.Conn) {
	t.Helper()
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		got <- c
	}()
	var dialer net.Dialer
	dialed, err = dialer.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	accepted = <-got
	t.Cleanup(func() { _ = dialed.Close(); _ = accepted.Close() })
	return dialed, accepted
}

// When the pool side ends first, while the client is still sending, the
// client is half-closed, not reset: it finishes sending without an error,
// then reads everything the pool side sent and a clean EOF.
func TestSpliceHalfClosesTheClientWhenTheRemoteEndsFirst(t *testing.T) {
	client, local := tcpPair(t)
	bridgeSide, pool := tcpPair(t)

	go splice(local, bridgeSide, func() error {
		_, err := io.Copy(bridgeSide, local)
		return err
	})

	// The pool side answers, stops reading and ends its side, as a pool
	// proxy refusing a message does once it half-closes rather than resets
	// (#2031).
	go func() {
		_, _ = pool.Write([]byte("refused"))
		_ = pool.(*net.TCPConn).CloseWrite()
	}()

	// The client keeps sending for a while after the pool side has ended.
	chunk := make([]byte, 16<<10)
	deadline := time.Now().Add(500 * time.Millisecond)
	var sendErr error
	for time.Now().Before(deadline) {
		_ = client.SetWriteDeadline(time.Now().Add(time.Second))
		if _, sendErr = client.Write(chunk); sendErr != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if errors.Is(sendErr, syscall.ECONNRESET) || errors.Is(sendErr, syscall.EPIPE) {
		t.Fatalf("client send error = %v, want the connection half-closed, not reset", sendErr)
	}
	_ = client.(*net.TCPConn).CloseWrite()

	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatalf("client read error = %v after %q, want the pool's bytes and a clean EOF", err, got)
	}
	if string(got) != "refused" {
		t.Fatalf("client read %q, want %q", got, "refused")
	}
}

// A client that never ends its side does not hold the splice open past
// spliceLinger, whether it keeps sending to a pool side that has stopped
// reading (toRemote blocked writing) or sends nothing (toRemote blocked
// reading), and it still reads what the pool side sent and an EOF.
func TestSpliceLingerIsBounded(t *testing.T) {
	for _, sending := range []bool{true, false} {
		name := "idle client"
		if sending {
			name = "client sending to a pool side that stopped reading"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, local := tcpPair(t)
			bridgeSide, pool := tcpPair(t)

			done := make(chan struct{})
			go func() {
				defer close(done)
				splice(local, bridgeSide, func() error {
					_, err := io.Copy(bridgeSide, local)
					return err
				})
			}()

			_, _ = pool.Write([]byte("refused"))
			_ = pool.(*net.TCPConn).CloseWrite()

			// Read the client as it goes, not after splice returns: a client
			// that never stops sending is reset at the bound, and a host other
			// than Linux drops what it had received but not read.
			read := make(chan string, 1)
			go func() {
				_ = client.SetReadDeadline(time.Now().Add(spliceLinger + 10*time.Second))
				got, _ := io.ReadAll(client)
				read <- string(got)
			}()

			if sending {
				go func() {
					chunk := make([]byte, 16<<10)
					for {
						if _, err := client.Write(chunk); err != nil {
							return
						}
					}
				}()
			}

			select {
			case <-done:
			case <-time.After(spliceLinger + 5*time.Second):
				t.Fatalf("splice still running %v after the pool side ended, want it bounded by spliceLinger", spliceLinger+5*time.Second)
			}

			if got := <-read; got != "refused" {
				t.Fatalf("client read %q, want %q", got, "refused")
			}
		})
	}
}

// A client that finishes its send while the pool side has ended and stopped
// reading is not reset when spliceLinger frees toRemote's blocked write: what
// it sent meanwhile is drained before the bridge closes its side, and it reads
// the pool side's bytes and a clean EOF.
func TestSpliceDrainsTheClientAtTheBound(t *testing.T) {
	client, accepted := tcpPair(t)
	bridgeSide, pool := tcpPair(t)
	// The pool side stops reading as a far side whose Write blocks until it is
	// closed, so toRemote is held until the bound however the host sizes its
	// buffers, and the client's own send completes rather than waiting at a
	// zero window. A client send held at a zero window for spliceLinger
	// (#2373) reopened into a dropped segment now and then, whose
	// retransmission, backed off by the wait, came after spliceDrain.
	local := &countingConn{Conn: accepted}
	remote := &stalledConn{Conn: bridgeSide, closed: make(chan struct{})}

	done := make(chan struct{})
	go func() {
		defer close(done)
		splice(local, remote, func() error {
			_, err := io.Copy(remote, local)
			return err
		})
	}()

	_, _ = pool.Write([]byte("refused"))
	ended := time.Now()
	_ = pool.(*net.TCPConn).CloseWrite()

	// More than toRemote reads before its write blocks (io.Copy's 32 KiB),
	// and less than the client's and the bridge's default buffers hold, so the
	// send completes and the rest waits unread for the drain.
	const sent = 48 << 10
	if _, err := client.Write(make([]byte, sent)); err != nil {
		t.Fatalf("client send error = %v", err)
	}
	_ = client.(*net.TCPConn).CloseWrite()

	_ = client.SetReadDeadline(time.Now().Add(spliceLinger + 10*time.Second))
	got, err := io.ReadAll(client)
	if err != nil || string(got) != "refused" {
		t.Fatalf("client read %q, %v; want %q and a clean EOF", got, err, "refused")
	}
	<-done
	// Only the bound frees toRemote, spliceLinger after splice sees the pool
	// side end.
	if held := time.Since(ended); held < spliceLinger {
		t.Fatalf("splice returned %v after the pool side ended, want toRemote held until the bound at spliceLinger (%v)", held, spliceLinger)
	}
	// The client had received the bridge's FIN before the bound, so its reads
	// cannot see a reset after it: what the bridge read before closing can.
	if n := local.readAtClose.Load(); n != sent {
		t.Fatalf("splice closed the client's side having read %d of the %d bytes it sent, want it drained", n, sent)
	}
}

// countingConn counts what is read from a TCP connection, and how much had
// been read when it was closed. It embeds net.Conn, not *net.TCPConn, so
// io.Copy reads it through Read rather than TCPConn.WriteTo.
type countingConn struct {
	net.Conn
	read        atomic.Int64
	readAtClose atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingConn) CloseWrite() error {
	return c.Conn.(*net.TCPConn).CloseWrite()
}

func (c *countingConn) Close() error {
	c.readAtClose.Store(c.read.Load())
	return c.Conn.Close()
}

// stalledConn is a far side that has stopped reading: Write blocks until the
// conn is closed, and Read and the rest are Conn's.
type stalledConn struct {
	net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *stalledConn) Write([]byte) (int, error) {
	<-c.closed
	return 0, net.ErrClosed
}

func (c *stalledConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
