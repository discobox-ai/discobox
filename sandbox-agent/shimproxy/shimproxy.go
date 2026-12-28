package shimproxy

import (
	"errors"

	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
	"github.com/discobox-ai/discobox/pkg/wskeepalive"

	"github.com/coder/websocket"
)

const defaultDialTimeout = 5 * time.Second

// statusTimeout bounds the entire status exchange, including response reads.
// Status reads are best-effort
// refresh inputs on hot paths (exec list/get), so an unreachable shim must fail
// fast rather than ride the generous retry used for start/attach.
const statusTimeout = 250 * time.Millisecond

// StatusJSON reads the shim's authoritative view of its exec. While the shim is
// alive it is the source of truth for the command's status: the systemd unit
// only mirrors the shim process, which deliberately outlives the command (it
// lingers so late attachers can replay output), so unit liveness says nothing
// about command liveness.
func StatusJSON[T any](ctx context.Context, socketPath string) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var zero T
	shimConn, err := Dial(ctx, socketPath, statusTimeout)
	if err != nil {
		return zero, err
	}
	defer shimConn.Close()
	deadline, _ := ctx.Deadline()
	if err := shimConn.SetDeadline(deadline); err != nil {
		return zero, err
	}
	stop := context.AfterFunc(ctx, func() { _ = shimConn.Close() })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/status", nil)
	if err != nil {
		return zero, err
	}
	if err := req.Write(shimConn); err != nil {
		return zero, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(shimConn), req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return zero, fmt.Errorf("shim status: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return zero, err
	}
	return out, nil
}

func StartJSON[T any](ctx context.Context, socketPath string) (T, error) {
	var zero T
	shimConn, err := Dial(ctx, socketPath, defaultDialTimeout)
	if err != nil {
		return zero, &UnreachedError{Err: err}
	}
	defer shimConn.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/start", nil)
	if err != nil {
		return zero, err
	}
	if err := req.Write(shimConn); err != nil {
		return zero, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(shimConn), req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return zero, fmt.Errorf("start shim: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return zero, err
	}
	return out, nil
}

// UnreachedError is a start that never got to its shim: nothing was asked of it.
type UnreachedError struct{ Err error }

func (e *UnreachedError) Error() string { return e.Err.Error() }

func (e *UnreachedError) Unwrap() error { return e.Err }

// ShimError is a shim answering a call with an error status.
type ShimError struct {
	Status  int
	Message string
}

func (e *ShimError) Error() string {
	return fmt.Sprintf("shim: %s: %s", http.StatusText(e.Status), e.Message)
}

// CallJSON makes one request of a shim's socket with an optional JSON body and
// decodes a JSON answer into T. A 204 decodes nothing. An error status comes
// back as a *ShimError, so a caller can tell a refusal from a shim that is gone.
func CallJSON[T any](ctx context.Context, socketPath, method, path string, body any) (T, error) {
	var zero T
	shimConn, err := Dial(ctx, socketPath, defaultDialTimeout)
	if err != nil {
		return zero, err
	}
	defer shimConn.Close()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return zero, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, reader)
	if err != nil {
		return zero, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The dial's deadline covers connecting; a wait holds the connection far
	// longer, and ctx is what bounds it.
	_ = shimConn.SetDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { _ = shimConn.Close() })
	defer stop()
	if err := req.Write(shimConn); err != nil {
		return zero, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(shimConn), req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return zero, &ShimError{Status: resp.StatusCode, Message: strings.TrimSpace(string(message))}
	}
	var out T
	if resp.StatusCode == http.StatusNoContent {
		return out, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return zero, err
	}
	return out, nil
}

func AttachHTTPUpgrade(ctx context.Context, w http.ResponseWriter, socketPath, protocol string, replay bool) error {
	shimConn, shimReader, err := attachShim(ctx, socketPath, protocol, replay)
	if err != nil {
		return err
	}
	defer shimConn.Close()

	clientConn, clientRW, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer clientConn.Close()
	// The http.Server's per-request read/write deadlines survive the hijack and
	// would kill this long-lived attach stream mid-session; the attach owns the
	// conn from here on, so clear them.
	_ = clientConn.SetDeadline(time.Time{})
	_, _ = clientRW.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + protocol + "\r\n\r\n")
	if err := clientRW.Flush(); err != nil {
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(shimConn, clientRW)
		closeWrite(shimConn)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, shimReader)
		closeWrite(clientConn)
	}()
	wg.Wait()
	return nil
}

// Keepalive is the timing of an exec attach's keepalive: the in-band one
// (keepalive.Timing) on an attach whose client agreed keepalive.Subprotocol,
// and the websocket ping's (wskeepalive.Watch.Keepalive) on every other.
type Keepalive struct {
	InBand       keepalive.Timing
	PingInterval time.Duration
	PingTimeout  time.Duration
}

// AttachWebSocket bridges an exec attach to a websocket client, which it
// takes up as AcceptWebSocket does. On an attach that agreed the in-band
// keepalive the bridge reads frames (bridgeFrames); on any other it copies
// bytes and never decodes a frame.
func AttachWebSocket(ctx context.Context, w http.ResponseWriter, r *http.Request, socketPath, protocol string, replay bool, timing Keepalive) error {
	shimConn, shimReader, err := attachShim(ctx, socketPath, protocol, replay)
	if err != nil {
		return err
	}
	defer shimConn.Close()

	frames, clientConn, err := AcceptWebSocket(ctx, w, r, timing)
	if err != nil {
		return err
	}
	if frames != nil {
		defer frames.Close()
		bridgeFrames(frames, shimConn, shimReader)
		return nil
	}
	defer clientConn.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(shimConn, clientConn)
		closeWrite(shimConn)
		// A websocket whose reading has ended (the client closed it, or a
		// read failed) ends the attach: nothing reads the client from here
		// on, so no pong would ever be read, and the keepalive could not tell
		// a live client from a dead one. A copy that ended on a write to the
		// shim, which has stopped taking input, ends nothing: the shim's last
		// output and its exit frame are still to come, and the output copy
		// ends the attach once the shim has sent them.
		if clientConn.readEnded.Load() {
			_ = clientConn.Close()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, shimReader)
		_ = clientConn.Close()
	}()
	wg.Wait()
	return nil
}

// outputChunk is the most of a Stdout or Stderr payload the bridge holds and
// writes as one frame: a keepalive frame never waits behind more.
const outputChunk = 64 * 1024

// bridgeFrames bridges an attach that agreed the in-band keepalive (ADR
// 26-11-24-684 §§3, 7). The output copy reads from the shim with the frame
// writer free and takes it only to write what it read, a Stdout or Stderr
// payload as frames of at most outputChunk, so the keepalive's frames go out
// between them. The input copy strips the keepalive frames (client.Next) and
// forwards every other frame to the shim as it is.
//
// Once the shim's exit frame is written the agent writes nothing more but
// keepalive frames and waits for the client to close, reading it meanwhile:
// the agent's Close after the exit leaves the connection open
// (keepalive.Conn.Close), and bridgeFrames returns only once the input copy's
// read of the client has failed. Returning sooner would end the request
// context the Conn lives on, and so close it. The wait is there because the
// agent's own close frame would be a control write under coder/websocket's
// five-second bound, and started while a paused client leaves output queued
// it would cut off the queued tail and the exit. A shim stream that ends
// without an exit frame (a viewer the shim detached for falling behind, or a
// shim that died) closes the attach at once, so the client reconnects. A
// client whose reading ends (it closed, or was found gone) ends the attach.
func bridgeFrames(client *keepalive.Conn, shimConn net.Conn, shimReader *bufio.Reader) {
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		forwardInput(client, shimConn)
		// The client closed, broke or was found gone: the shim's end is
		// closed so its output copy stops too.
		_ = client.Close()
		_ = shimConn.Close()
	}()
	copyOutput(client, shimReader)
	_ = client.Close()
	_ = shimConn.Close()
	<-inputDone
}

// forwardInput passes the client's frames to the shim until a read of the
// client fails. A shim that stops taking input ends only the forwarding:
// what the client sends after is read and dropped, so its keepalive frames
// and its close are still read.
func forwardInput(client *keepalive.Conn, shimConn net.Conn) {
	buf := make([]byte, outputChunk)
	forwarding := true
	stopForwarding := func() {
		forwarding = false
		closeWrite(shimConn)
	}
	for {
		typ, size, payload, err := client.Next()
		if err != nil {
			return
		}
		if !forwarding {
			continue
		}
		if err := frame.WriteHeader(shimConn, typ, size); err != nil {
			stopForwarding()
			continue
		}
		for size > 0 {
			n, err := payload.Read(buf[:min(size, len(buf))])
			if n > 0 {
				if _, werr := shimConn.Write(buf[:n]); werr != nil {
					stopForwarding()
					break
				}
				size -= n
			}
			if err != nil {
				return
			}
		}
	}
}

// copyOutput passes the shim's frames to the client until the shim's exit
// frame has been written, or the shim's stream or a write to the client
// fails.
func copyOutput(client *keepalive.Conn, shimReader *bufio.Reader) {
	buf := make([]byte, outputChunk)
	for {
		typ, size, err := frame.ReadHeader(shimReader)
		if err != nil {
			return
		}
		switch typ {
		case frame.Stdout, frame.Stderr:
			if size == 0 {
				if client.WriteFrame(typ, nil) != nil {
					return
				}
				continue
			}
			for size > 0 {
				n, err := shimReader.Read(buf[:min(size, len(buf))])
				if n > 0 {
					if client.WriteFrame(typ, buf[:n]) != nil {
						return
					}
					size -= n
				}
				if err != nil {
					return
				}
			}
		default:
			payload := make([]byte, size)
			if _, err := io.ReadFull(shimReader, payload); err != nil {
				return
			}
			if client.WriteFrame(typ, payload) != nil || typ == frame.Exit {
				return
			}
		}
	}
}

// AcceptWebSocket takes up an attach's websocket client. A client that asked
// for keepalive.Subprotocol gets it, and comes back as frames with the
// in-band keepalive. Any other comes back as a byte stream (clientConn),
// pinged every PingInterval to keep an idle tunnel alive across NATs and
// intermediate proxies and to find a client that is gone, which an idle
// raw-byte tunnel never would. A ping is judged after PingTimeout (see
// wskeepalive.Watch.Keepalive), and a client that is gone has its conn
// closed. Exactly one of frames and clientConn is non-nil.
func AcceptWebSocket(ctx context.Context, w http.ResponseWriter, r *http.Request, timing Keepalive) (frames *keepalive.Conn, clientConn *ClientConn, err error) {
	watch := wskeepalive.NewWatch()
	var agreed atomic.Bool
	wsConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{keepalive.Subprotocol},
		// No pong while an output write is pending: the writer is held
		// behind a client that is not reading, so it could only fail. On an
		// attach that agreed the in-band keepalive, no pong at all.
		OnPingReceived: func(ctx context.Context, payload []byte) bool {
			return !agreed.Load() && watch.AnswerPing(ctx, payload)
		},
	})
	if err != nil {
		return nil, nil, err
	}
	netConn := websocket.NetConn(ctx, wsConn, websocket.MessageBinary)
	if wsConn.Subprotocol() == keepalive.Subprotocol {
		agreed.Store(true)
		return keepalive.New(ctx, netConn, keepalive.Agent, timing.InBand), nil, nil
	}
	clientConn = &ClientConn{Conn: netConn, ws: wsConn, watch: watch}

	pingCtx, cancelPing := context.WithCancel(ctx)
	clientConn.cancelPing = cancelPing
	go func() {
		if err := watch.Keepalive(pingCtx, wsConn, timing.PingInterval, timing.PingTimeout); err != nil {
			// The peer is gone; close the tunnel so its reads and writes unblock.
			_ = clientConn.Conn.Close()
		}
	}()
	return nil, clientConn, nil
}

// ClientConn is the client end of an attach that did not agree the in-band
// keepalive, marking its reads and output writes on the websocket
// keepalive's watch (see pkg/wskeepalive), and whether its reading has ended.
type ClientConn struct {
	net.Conn
	ws         *websocket.Conn
	watch      *wskeepalive.Watch
	cancelPing context.CancelFunc
	// readEnded is set once a Read of the client has failed: the websocket
	// is closed or broken, and nothing more can be read from it.
	readEnded atomic.Bool
}

func (c *ClientConn) Read(p []byte) (int, error) {
	c.watch.ReadStarted()
	defer c.watch.ReadEnded()
	n, err := c.Conn.Read(p)
	if err != nil {
		c.readEnded.Store(true)
	}
	return n, err
}

func (c *ClientConn) Write(p []byte) (int, error) {
	c.watch.WriteStarted()
	defer c.watch.WriteEnded()
	return c.Conn.Write(p)
}

// Close ends the attach: the websocket is closed as done and its keepalive
// stopped.
func (c *ClientConn) Close() error {
	c.cancelPing()
	err := c.Conn.Close()
	_ = c.ws.Close(websocket.StatusNormalClosure, "done")
	return err
}

// OneShot is a connected non-interactive attach. Connecting and running are
// split so a caller can guarantee ordering: the attach must be connected before
// the exec starts, or a fast command's output is broadcast to nobody and lost.
type OneShot struct {
	conn   net.Conn
	reader *bufio.Reader
}

// ConnectOneShot opens the attach for a one-shot run. The caller starts the exec
// only after this returns, then calls Run.
//
// A streaming attach is a raw byte tunnel — the frame protocol is spoken
// end-to-end between the remote client and the shim, and this process is only a
// pipe. A one-shot caller has no tunnel to speak over, so this is the one place
// the agent speaks the frame protocol itself, keeping that protocol from leaking
// into callers that only want "feed it bytes, give me its output".
func ConnectOneShot(ctx context.Context, socketPath, protocol string) (*OneShot, error) {
	shimConn, shimReader, err := attachShim(ctx, socketPath, protocol, false)
	if err != nil {
		return nil, err
	}
	return &OneShot{conn: shimConn, reader: shimReader}, nil
}

// NewOneShot is a one-shot over an attach the caller has already connected
// and that speaks frames, as a shim's attach does.
func NewOneShot(conn net.Conn) *OneShot {
	return &OneShot{conn: conn, reader: bufio.NewReader(conn)}
}

func (o *OneShot) Close() { _ = o.conn.Close() }

// Run writes stdin, closes the input side, and returns everything the exec
// emitted, output and error streams interleaved as produced. The exit status is
// not returned: the exec record is authoritative for that, and the caller reads
// it there.
func (o *OneShot) Run(ctx context.Context, stdin []byte) ([]byte, error) {
	// Write failures here are benign when the command has already finished: a
	// fast-exiting command leads the shim to send the exit frame and close the
	// attach before these writes land, and the output is still buffered on the
	// socket for the read loop below. A command that actually needed the input
	// surfaces through its exit status, which the caller checks.
	if len(stdin) > 0 {
		if err := frame.Write(o.conn, frame.Input, stdin); err != nil {
			return o.drain(ctx)
		}
	}
	// Close the input side so a command reading to EOF (cat, tee) terminates.
	if err := frame.Write(o.conn, frame.CloseInput, nil); err != nil {
		return o.drain(ctx)
	}
	return o.drain(ctx)
}

// drain reads attach frames to completion, returning the exec's output.
func (o *OneShot) drain(ctx context.Context) ([]byte, error) {
	var out []byte
	for {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		f, err := frame.Read(o.reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// The shim hung up without an explicit exit frame; whatever it
				// emitted is still the exec's output.
				return out, nil
			}
			return out, err
		}
		switch f.Type {
		case frame.Stdout, frame.Stderr, frame.Error:
			out = append(out, f.Payload...)
		case frame.Exit:
			return out, nil
		}
	}
}

func attachShim(ctx context.Context, socketPath, protocol string, replay bool) (net.Conn, *bufio.Reader, error) {
	shimConn, err := Dial(ctx, socketPath, defaultDialTimeout)
	if err != nil {
		return nil, nil, err
	}
	attachURL := "http://unix/attach"
	if replay {
		attachURL += "?replay=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, attachURL, nil)
	if err != nil {
		_ = shimConn.Close()
		return nil, nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", protocol)
	if err := req.Write(shimConn); err != nil {
		_ = shimConn.Close()
		return nil, nil, err
	}
	shimReader := bufio.NewReader(shimConn)
	resp, err := http.ReadResponse(shimReader, req)
	if err != nil {
		_ = shimConn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		_ = shimConn.Close()
		return nil, nil, fmt.Errorf("attach shim: %s", resp.Status)
	}
	return shimConn, shimReader, nil
}

func Dial(ctx context.Context, socketPath string, timeout time.Duration) (net.Conn, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, fmt.Errorf("shim socket path is required")
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("timed out waiting for shim socket")
	}
	return nil, lastErr
}

func closeWrite(conn net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}
