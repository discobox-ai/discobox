package shimproxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/x/shorttmp"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
)

type halfCloseProxyHarness struct {
	client   *net.TCPConn
	reader   *bufio.Reader
	proxyErr <-chan error
	shimErr  <-chan error
}

// halfCloseDeadline bounds every read in a half-close test, so a half-close
// that never arrives fails the test in seconds instead of hanging it until
// go test's timeout. Every failure there reports the shim's and the proxy's
// results (ends), so a shim that timed out waiting for EOF reads as that and
// not as output the proxy dropped.
const halfCloseDeadline = 10 * time.Second

// requireUnixHalfClose skips a test that waits for a Unix socket peer's
// half-close. On Windows a read pending on a socket while its peer shuts it
// down can stall instead of returning EOF (go.dev/issue/49352; Go's own
// TestCloseWrite sleeps around it), which hung these tests until go test's
// timeout (#473). That is not Windows being out of scope: a Windows build's
// Supervisor runs the same shim on a Unix socket, so an attach's half-close
// there is untested and known to stall, and a Windows attach that relies on
// it would not tear down.
func requireUnixHalfClose(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("untested on Windows: a read pending on a Windows socket can miss its peer's half-close (go.dev/issue/49352)")
	}
}

func newHalfCloseProxyHarness(t *testing.T, shim func(*net.UnixConn, *bufio.Reader) error) halfCloseProxyHarness {
	t.Helper()
	requireUnixHalfClose(t)
	socketPath := filepath.Join(shorttmp.Dir(t), "shim.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	shimErr := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			shimErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(halfCloseDeadline))
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil {
			shimErr <- err
			return
		}
		_ = req.Body.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-exec\r\n\r\n"); err != nil {
			shimErr <- err
			return
		}
		shimErr <- shim(conn, reader)
	}()

	proxyErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The fake shim takes one attach. Anything else reaching this
		// listener, such as the sandbox-agent's port probe (REVIEW.md), must
		// not spend it.
		if r.Method != http.MethodPost || r.URL.Path != "/attach" {
			http.NotFound(w, r)
			return
		}
		proxyErr <- AttachHTTPUpgrade(r.Context(), w, socketPath, "test-exec", true)
	}))
	t.Cleanup(server.Close)

	address := strings.TrimPrefix(server.URL, "http://")
	conn, err := net.DialTCP("tcp", nil, mustTCPAddr(t, address))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(halfCloseDeadline)); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/attach", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "test-exec")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("proxy status = %s", resp.Status)
	}
	return halfCloseProxyHarness{
		client:   conn,
		reader:   reader,
		proxyErr: proxyErr,
		shimErr:  shimErr,
	}
}

func mustTCPAddr(t *testing.T, address string) *net.TCPAddr {
	t.Helper()
	addr, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestAttachHTTPUpgradePreservesShimOutputAfterClientHalfClose(t *testing.T) {
	shimReceived := make(chan []byte, 1)
	harness := newHalfCloseProxyHarness(t, func(conn *net.UnixConn, reader *bufio.Reader) error {
		payload, err := io.ReadAll(reader)
		shimReceived <- payload
		if err != nil {
			return err
		}
		if _, err := conn.Write([]byte("from-shim")); err != nil {
			return err
		}
		return conn.CloseWrite()
	})

	if _, err := harness.client.Write([]byte("from-client")); err != nil {
		t.Fatal(err)
	}
	if err := harness.client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(harness.reader)
	if err != nil {
		t.Fatalf("read after client half-close: %v (%s)", err, harness.ends())
	}
	if string(output) != "from-shim" {
		t.Fatalf("output after client half-close = %q, want from-shim (%s)", output, harness.ends())
	}
	if got := string(<-shimReceived); got != "from-client" {
		t.Fatalf("shim input = %q, want from-client (%s)", got, harness.ends())
	}
	waitHalfCloseResult(t, "proxy", harness.proxyErr)
	waitHalfCloseResult(t, "shim", harness.shimErr)
}

func TestAttachHTTPUpgradePreservesClientInputAfterShimHalfClose(t *testing.T) {
	shimReceived := make(chan []byte, 1)
	harness := newHalfCloseProxyHarness(t, func(conn *net.UnixConn, reader *bufio.Reader) error {
		if _, err := conn.Write([]byte("from-shim")); err != nil {
			return err
		}
		if err := conn.CloseWrite(); err != nil {
			return err
		}
		payload, err := io.ReadAll(reader)
		shimReceived <- payload
		return err
	})

	output, err := io.ReadAll(harness.reader)
	if err != nil {
		t.Fatalf("read before shim half-close: %v (%s)", err, harness.ends())
	}
	if string(output) != "from-shim" {
		t.Fatalf("output before shim half-close = %q, want from-shim (%s)", output, harness.ends())
	}
	if _, err := harness.client.Write([]byte("from-client")); err != nil {
		t.Fatalf("write after shim half-close: %v (%s)", err, harness.ends())
	}
	if err := harness.client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got := string(<-shimReceived); got != "from-client" {
		t.Fatalf("shim input after its half-close = %q, want from-client (%s)", got, harness.ends())
	}
	waitHalfCloseResult(t, "proxy", harness.proxyErr)
	waitHalfCloseResult(t, "shim", harness.shimErr)
}

// ends says how the shim and the proxy have finished so far, without waiting,
// for a failure message. Only a failing test calls it: it consumes what it
// reads.
func (h halfCloseProxyHarness) ends() string {
	return "shim: " + peekResult(h.shimErr) + ", proxy: " + peekResult(h.proxyErr)
}

func peekResult(result <-chan error) string {
	select {
	case err := <-result:
		if err != nil {
			return err.Error()
		}
		return "finished"
	default:
		return "still running"
	}
}

func waitHalfCloseResult(t *testing.T, name string, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("%s error: %v", name, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not finish after both directions half-closed", name)
	}
}

// A shim may accept a connection but stall before headers or in its JSON body.
// Both must return so autostop can eventually honor its working ceiling.
func TestStatusBoundsTheWholeExchange(t *testing.T) {
	for _, body := range []string{"", "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{"} {
		t.Run(fmt.Sprint(len(body)), func(t *testing.T) {
			socket := filepath.Join(shorttmp.Dir(t), "status.sock")
			listenConfig := net.ListenConfig{}
			listener, err := listenConfig.Listen(context.Background(), "unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			release := make(chan struct{})
			defer close(release)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				_, _ = io.WriteString(conn, body)
				<-release
			}()
			result := make(chan error, 1)
			go func() { _, err := StatusJSON[map[string]any](context.Background(), socket); result <- err }()
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("stalled status succeeded")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("status exchange exceeded its timeout")
			}
		})
	}
}

// testKeepalive is a keepalive fast enough that a test's pause outlasts many
// pings and silences in seconds rather than the minutes the real timing
// takes: the in-band one's, and the websocket ping's for a client that did
// not agree it.
var testKeepalive = Keepalive{
	InBand:       keepalive.Timing{Interval: 300 * time.Millisecond, Silence: time.Second, MaxGrace: 10 * time.Second},
	PingInterval: 300 * time.Millisecond,
	PingTimeout:  200 * time.Millisecond,
}

// testKeepalivePause outlasts the test keepalive many times, and the five
// seconds the websocket gives a ping or pong to take its writer and be
// written, which a paused client holds behind a pending output write.
const testKeepalivePause = 8 * time.Second

// websocketAttach serves one websocket attach, with timing, of a shim that
// runs shim once the attach is upgraded, and dials it. proxyErr has the
// attach's result once it ends.
func websocketAttach(t *testing.T, opts *websocket.DialOptions, timing Keepalive, shim func(*net.UnixConn, *bufio.Reader)) (ws *websocket.Conn, proxyErr <-chan error) {
	t.Helper()
	requireUnixHalfClose(t)
	socketPath := filepath.Join(shorttmp.Dir(t), "shim.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		_ = req.Body.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-exec\r\n\r\n")
		shim(conn, reader)
	}()

	result := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result <- AttachWebSocket(r.Context(), w, r, socketPath, "test-exec", false, timing)
	}))
	t.Cleanup(server.Close)

	ws, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), opts)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws, result
}

// framedAttach is websocketAttach for a client that asks for the in-band
// keepalive, as the CLI and the SSH server do. It fails the test unless the
// agent agreed it.
func framedAttach(t *testing.T, timing Keepalive, shim func(*net.UnixConn, *bufio.Reader)) (ws *websocket.Conn, proxyErr <-chan error) {
	t.Helper()
	ws, proxyErr = websocketAttach(t, &websocket.DialOptions{
		Subprotocols:   []string{keepalive.Subprotocol},
		OnPingReceived: func(context.Context, []byte) bool { return false },
	}, timing, shim)
	if got := ws.Subprotocol(); got != keepalive.Subprotocol {
		t.Fatalf("agent agreed subprotocol %q, want %q", got, keepalive.Subprotocol)
	}
	return ws, proxyErr
}

// keepaliveClient is the client's end of a framedAttach, with the in-band
// keepalive running, as the CLI's is.
func keepaliveClient(t *testing.T, ws *websocket.Conn, timing keepalive.Timing) *keepalive.Conn {
	t.Helper()
	client := keepalive.New(t.Context(), websocket.NetConn(t.Context(), ws, websocket.MessageBinary), keepalive.Client, timing)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func writeExit(conn net.Conn) {
	payload, _ := frame.EncodeExit("exited", nil, "")
	_ = frame.Write(conn, frame.Exit, payload)
}

// A websocket attach whose client pauses reading, long enough for the agent's
// output to fill every buffer toward it and for any control frame behind that
// to outlive coder/websocket's five seconds, must hold the exec back the way
// a pipe does and deliver every byte and the exit once the client reads
// again, not end the attach (#1408, #1695). The keepalive is in the attach's
// own frames, so it queues behind the output with no deadline of its own.
func TestAttachWebSocketHoldsAPausedClient(t *testing.T) {
	const outputSize = 8 << 20
	ws, proxyErr := framedAttach(t, testKeepalive, func(conn *net.UnixConn, _ *bufio.Reader) {
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for range outputSize / len(chunk) {
			_ = frame.Write(conn, frame.Stdout, chunk)
		}
		writeExit(conn)
		_ = conn.CloseWrite()
	})
	client := keepaliveClient(t, ws, testKeepalive.InBand)

	// The client's consumer pauses: nothing reads the socket. Its keepalive
	// goes on pinging the agent, as the CLI's does, so the agent has pongs to
	// queue behind its pending output.
	time.Sleep(testKeepalivePause)

	var got int
	for {
		next, err := client.ReadFrame()
		if err != nil {
			t.Fatalf("read %d bytes (err %v) after a %s pause, want %d and the exit: the agent ended the attach (%s)",
				got, err, testKeepalivePause, outputSize, peekResult(proxyErr))
		}
		if next.Type == frame.Exit {
			break
		}
		if next.Type != frame.Stdout {
			t.Fatalf("read frame type %d, want Stdout", next.Type)
		}
		got += len(next.Payload)
	}
	if got != outputSize {
		t.Fatalf("read %d bytes before the exit, want %d", got, outputSize)
	}
	// The client closed the attach once it read the exit, and the agent then
	// ends it.
	select {
	case err := <-proxyErr:
		if err != nil {
			t.Fatalf("attach ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the attach did not end after the client closed it")
	}
}

// An attach whose shim is not reading its input, with the client's input
// backed up behind it, leaves the agent not reading the client: that holds
// the attach back too, and is not a dead client. No keepalive frame reaches
// the shim.
func TestAttachWebSocketHoldsAnInputBackedUpBehindTheShim(t *testing.T) {
	const inputSize = 8 << 20
	ws, proxyErr := framedAttach(t, testKeepalive, func(conn *net.UnixConn, reader *bufio.Reader) {
		// The command reads no input until the pause is over.
		time.Sleep(testKeepalivePause)
		var n int
		for n < inputSize {
			next, err := frame.Read(reader)
			if err != nil {
				_ = frame.Write(conn, frame.Stdout, fmt.Appendf(nil, "read %d, then %v", n, err))
				return
			}
			if next.Type != frame.Input {
				_ = frame.Write(conn, frame.Stdout, fmt.Appendf(nil, "read frame type %d", next.Type))
				return
			}
			n += len(next.Payload)
		}
		_ = frame.Write(conn, frame.Stdout, fmt.Appendf(nil, "read %d", n))
		writeExit(conn)
		_ = conn.CloseWrite()
	})
	client := keepaliveClient(t, ws, testKeepalive.InBand)
	go func() {
		chunk := bytes.Repeat([]byte("i"), 64*1024)
		for range inputSize / len(chunk) {
			if client.WriteFrame(frame.Input, chunk) != nil {
				return
			}
		}
	}()

	next, err := client.ReadFrame()
	if want := fmt.Sprintf("read %d", inputSize); err != nil || string(next.Payload) != want {
		t.Fatalf("got %q (err %v), want %q: the agent ended the attach while its shim was not reading (%s)", next.Payload, err, want, peekResult(proxyErr))
	}
}

// A client that agreed the in-band keepalive and then sends nothing at all,
// while the agent waits on it, is gone: the agent ends the attach once the
// silence has passed, and closes the shim's end.
func TestAttachWebSocketEndsAnAttachWhoseClientIsSilent(t *testing.T) {
	shimEOF := make(chan struct{})
	_, proxyErr := framedAttach(t, testKeepalive, func(_ *net.UnixConn, reader *bufio.Reader) {
		_, _ = io.Copy(io.Discard, reader)
		close(shimEOF)
	})
	select {
	case err := <-proxyErr:
		if err != nil {
			t.Fatalf("attach ended with %v", err)
		}
	case <-time.After(testKeepalive.InBand.Silence + 5*time.Second):
		t.Fatal("the attach of a client that sends nothing was not ended")
	}
	select {
	case <-shimEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("the attach ended without closing the shim's end")
	}
}

// Once the agent has written the shim's exit frame, it leaves the closing to
// the client: its own close is a control write with five seconds, which a
// paused client's queued output would outlast.
func TestAttachWebSocketLeavesTheCloseToTheClientAfterTheExit(t *testing.T) {
	quiet := testKeepalive
	quiet.InBand.Silence = time.Minute
	ws, proxyErr := framedAttach(t, quiet, func(conn *net.UnixConn, _ *bufio.Reader) {
		_ = frame.Write(conn, frame.Stdout, []byte("out"))
		writeExit(conn)
		_ = conn.Close()
	})
	// A raw client, not a keepalive.Conn, which would close on the exit.
	raw := websocket.NetConn(t.Context(), ws, websocket.MessageBinary)
	for _, want := range []byte{frame.Stdout, frame.Exit} {
		next, err := readSkippingKeepalive(raw)
		if err != nil || next.Type != want {
			t.Fatalf("read frame type %d (err %v), want %d", next.Type, err, want)
		}
	}
	select {
	case err := <-proxyErr:
		t.Fatalf("the agent ended the attach after the exit, before the client closed it (%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
	select {
	case <-proxyErr:
	case <-time.After(10 * time.Second):
		t.Fatal("the attach did not end after the client closed it")
	}
}

// A shim stream that ends without an exit frame (a viewer the shim detached
// for falling behind, or a shim that died) is closed at once, so the client
// reconnects.
func TestAttachWebSocketClosesAStreamThatEndsWithoutAnExit(t *testing.T) {
	quiet := testKeepalive
	quiet.InBand.Silence = time.Minute
	ws, proxyErr := framedAttach(t, quiet, func(conn *net.UnixConn, _ *bufio.Reader) {
		_ = frame.Write(conn, frame.Stdout, []byte("out"))
		_ = conn.Close()
	})
	raw := websocket.NetConn(t.Context(), ws, websocket.MessageBinary)
	if next, err := readSkippingKeepalive(raw); err != nil || next.Type != frame.Stdout {
		t.Fatalf("read frame type %d (err %v), want Stdout", next.Type, err)
	}
	read := make(chan error, 1)
	go func() {
		_, err := readSkippingKeepalive(raw)
		read <- err
	}()
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("read another frame after the stream ended")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the attach was not closed when the shim's stream ended without an exit (%s)", peekResult(proxyErr))
	}
}

// A shim that stops taking input before it has sent the rest of its output
// ends only the agent's forwarding of input: the client's frames are still
// read, and it gets every frame the shim sends after.
func TestAttachWebSocketWithKeepaliveDeliversOutputAfterTheShimStopsTakingInput(t *testing.T) {
	inputRefused := make(chan struct{})
	ws, _ := framedAttach(t, testKeepalive, func(conn *net.UnixConn, _ *bufio.Reader) {
		_ = conn.CloseRead()
		<-inputRefused
		_ = frame.Write(conn, frame.Stdout, []byte("END"))
		writeExit(conn)
		_ = conn.CloseWrite()
	})
	client := keepaliveClient(t, ws, testKeepalive.InBand)
	for range 20 {
		_ = client.WriteFrame(frame.Input, []byte("input"))
		time.Sleep(25 * time.Millisecond)
	}
	close(inputRefused)
	next, err := client.ReadFrame()
	if err != nil || string(next.Payload) != "END" {
		t.Fatalf("got %q (err %v), want END: the attach ended when the shim stopped taking input", next.Payload, err)
	}
}

// readSkippingKeepalive reads the next frame from an attach that agreed the
// in-band keepalive, passing over the agent's keepalive frames.
func readSkippingKeepalive(r io.Reader) (frame.Frame, error) {
	for {
		next, err := frame.Read(r)
		if err != nil || (next.Type != frame.KeepalivePing && next.Type != frame.KeepalivePong) {
			return next, err
		}
	}
}

// A client that did not agree the in-band keepalive and stops answering while
// its attach is idle (a dead peer: no output is pending and the agent is
// waiting on the client) is found by the websocket keepalive, which ends the
// attach and closes the shim's end.
func TestAttachWebSocketEndsAnIdleAttachWhoseClientIsGone(t *testing.T) {
	shimEOF := make(chan struct{})
	_, proxyErr := websocketAttach(t, nil, testKeepalive, func(_ *net.UnixConn, reader *bufio.Reader) {
		// A command that is running and quiet; the attach is idle until the
		// agent hangs up.
		_, _ = io.Copy(io.Discard, reader)
		close(shimEOF)
	})
	// The client never reads again, so it answers no ping: to the agent it
	// is gone.
	deadline := time.After(testKeepalive.PingInterval + testKeepalive.PingTimeout + 5*time.Second)
	select {
	case err := <-proxyErr:
		if err != nil {
			t.Fatalf("attach ended with %v", err)
		}
	case <-deadline:
		t.Fatal("the attach of a client that answers no ping was not ended")
	}
	select {
	case <-shimEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("the attach ended without closing the shim's end")
	}
}

// A shim that stops taking input before it has sent the rest of its output
// (its command's input closed, its exit frame still to come) fails the
// agent's input copy on a write to the shim, not on a read of the client:
// on an attach that did not agree the in-band keepalive that must not end
// the attach either, and the client still gets every byte the shim sends
// after.
func TestAttachWebSocketDeliversOutputAfterTheShimStopsTakingInput(t *testing.T) {
	inputRefused := make(chan struct{})
	ws, _ := websocketAttach(t, nil, testKeepalive, func(conn *net.UnixConn, _ *bufio.Reader) {
		_ = conn.CloseRead()
		<-inputRefused
		_, _ = io.WriteString(conn, "END")
		_ = conn.CloseWrite()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	// Input the shim no longer takes, sent until the agent's write of it to
	// the shim has had time to fail.
	for range 20 {
		_, _ = client.Write([]byte("input"))
		time.Sleep(25 * time.Millisecond)
	}
	close(inputRefused)

	output, err := io.ReadAll(client)
	if string(output) != "END" {
		t.Fatalf("got %q (err %v), want END: the attach ended when the shim stopped taking input", output, err)
	}
}
