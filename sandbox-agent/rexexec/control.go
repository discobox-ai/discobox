// Package rexexec is the sandbox agent's side of rex-server (ADR
// 26-12-08-817): its one control connection to the box's rex, the box's one
// session, the block calls behind execs.Manager's terminal methods, the launch
// socket a block's launcher reports to, and each rex run's live state.
//
// Nothing here knows an exec record: execs.Manager decides which runs go to
// rex and keeps their records, and calls in with what a run needs.
package rexexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

const (
	controlProtocol = "rex.control.v1"
	dataProtocol    = "rex.data.terminal.v1"
	// apiRevision is the control API revision this package speaks. A
	// connection that names none speaks revision 0, which lacks most of the
	// methods used here; a newer server still serves this one.
	apiRevision = 31
	// readLimit bounds one control message: rex's own limit is 1 MiB.
	readLimit = 4 << 20
	// callTimeout bounds one control call that was given no deadline.
	callTimeout = 10 * time.Second
)

// shellFlavor is the flavor of every terminal block an exec runs in.
const shellFlavor = rexrelay.TerminalCreator + ".shell"

// Error is a control call rex answered with an error.
type Error struct {
	Method  string
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("rex %s: %s (%s)", e.Method, e.Message, e.Code)
}

// IsNotFound reports whether err is rex saying what a call named is not
// there: a session, a block, or a result.
func IsNotFound(err error) bool {
	var rexErr *Error
	return errors.As(err, &rexErr) && (rexErr.Code == "not_found" || rexErr.Code == "session_not_found")
}

// IsRefused reports whether err is rex refusing what was asked, so that asking
// again would be refused again. Any other failure may pass, a fault of rex's
// own among them.
func IsRefused(err error) bool {
	var rexErr *Error
	if !errors.As(err, &rexErr) {
		return false
	}
	switch rexErr.Status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	case http.StatusNotImplemented:
		return true
	}
	return rexErr.Status >= 400 && rexErr.Status < 500
}

// ErrClosed is a call on a control connection that has closed.
var ErrClosed = errors.New("rex control connection closed")

type frame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Event is one block's event, as a session event carries it.
type Event struct {
	SessionID string
	BlockID   string
	Name      string
	Payload   json.RawMessage
}

// control is one control connection: calls answered by id, and block events
// handed to onEvent in the order they arrive. It ends for good when its
// connection does: the caller dials another.
type control struct {
	conn    *websocket.Conn
	onEvent func(Event)

	mu      sync.Mutex
	next    int
	waiting map[string]chan frame
	err     error
	done    chan struct{}
}

// unixHTTPClient reaches the server on socket. With main set, a connection
// whose other end is another process is refused.
func unixHTTPClient(socket string, main int) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
			if err != nil || main <= 0 {
				return conn, err
			}
			peer, err := peerPID(conn)
			if err == nil && peer != main {
				err = fmt.Errorf("pid %d answers on %s, not rex-server (%d)", peer, socket, main)
			}
			if err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}}
}

func dialWebSocket(ctx context.Context, socket string, main int, path, protocol string) (*websocket.Conn, error) {
	conn, response, err := websocket.Dial(ctx, "ws://rex"+path, &websocket.DialOptions{
		HTTPClient: unixHTTPClient(socket, main), Subprotocols: []string{protocol},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(readLimit)
	return conn, nil
}

// dialControl opens a control connection to the rex server on socket and
// makes its handshake.
func dialControl(ctx context.Context, socket string, onEvent func(Event)) (*control, error) {
	return dialControlFrom(ctx, socket, 0, onEvent)
}

// dialControlFrom is dialControl, refusing a server that is not the process
// main, when main is set.
func dialControlFrom(ctx context.Context, socket string, main int, onEvent func(Event)) (*control, error) {
	conn, err := dialWebSocket(ctx, socket, main, "/api/control", controlProtocol)
	if err != nil {
		return nil, err
	}
	hello := fmt.Sprintf(`{"type":"hello","protocol":%q,"api_revision":%d}`, controlProtocol, apiRevision)
	if err := conn.Write(ctx, websocket.MessageText, []byte(hello)); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex hello: %w", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex welcome: %w", err)
	}
	var welcome frame
	if err := json.Unmarshal(data, &welcome); err != nil || welcome.Type != "welcome" {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("rex answered its hello with %.200q", data)
	}
	c := &control{conn: conn, onEvent: onEvent, waiting: map[string]chan frame{}, done: make(chan struct{})}
	// The connection's reads last as long as it does: fail closes it, which
	// ends them.
	go c.read(context.WithoutCancel(ctx))
	return c, nil
}

func (c *control) read(ctx context.Context) {
	for {
		_, data, err := c.conn.Read(ctx)
		var message frame
		if err == nil {
			err = json.Unmarshal(data, &message)
		}
		if err != nil {
			c.fail(err)
			return
		}
		switch message.Type {
		case "response":
			c.mu.Lock()
			waiter, ok := c.waiting[message.ID]
			delete(c.waiting, message.ID)
			c.mu.Unlock()
			if ok {
				waiter <- message
			}
		case "event":
			if event, ok := blockEvent(message.Payload); ok && c.onEvent != nil {
				c.onEvent(event)
			}
		}
	}
}

func (c *control) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	for id, waiter := range c.waiting {
		close(waiter)
		delete(c.waiting, id)
	}
	close(c.done)
	_ = c.conn.CloseNow()
}

// close ends the connection as a client leaving for good, with a close
// frame: rex keeps a client whose connection merely dropped for a while, to
// reconnect, and with it the data streams it opened.
func (c *control) close() {
	c.mu.Lock()
	open := c.err == nil
	c.mu.Unlock()
	if open {
		_ = c.conn.Close(websocket.StatusNormalClosure, "")
	}
	c.fail(ErrClosed)
}

// call makes one request and decodes its answer into result, when result is
// not nil.
func (c *control) call(ctx context.Context, method string, payload, result any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
	}
	answer := make(chan frame, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		// Nothing was sent.
		return fmt.Errorf("rex %s: %w: %w", method, ErrNotUp, ErrClosed)
	}
	c.next++
	id := fmt.Sprintf("agent-%d", c.next)
	c.waiting[id] = answer
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}

	request := map[string]any{"type": "request", "id": id, "method": method}
	if payload != nil {
		request["payload"] = payload
	}
	data, err := json.Marshal(request)
	if err != nil {
		forget()
		return err
	}
	// The send is bounded however long the answer is waited for: one that
	// cannot finish holds the connection's write lock, and every other call
	// with it. Cut off, it closes the connection, so rex never has part of a
	// request.
	send, sendCancel := context.WithTimeout(ctx, callTimeout)
	defer sendCancel()
	if err := c.conn.Write(send, websocket.MessageText, data); err != nil {
		forget()
		return fmt.Errorf("rex %s: %w", method, err)
	}
	select {
	case response, ok := <-answer:
		if !ok {
			return fmt.Errorf("rex %s: %w", method, ErrClosed)
		}
		if response.Error != nil {
			response.Error.Method = method
			return response.Error
		}
		if result != nil && len(response.Payload) > 0 {
			if err := json.Unmarshal(response.Payload, result); err != nil {
				return fmt.Errorf("rex %s: decode answer: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		forget()
		return fmt.Errorf("rex %s: %w", method, ctx.Err())
	}
}

// blockEvent is the block event a session event frame carries, if it carries
// one.
func blockEvent(payload json.RawMessage) (Event, bool) {
	var message struct {
		Type    string `json:"type"`
		Payload struct {
			SessionID string `json:"session_id"`
			Event     struct {
				Type    string `json:"type"`
				Payload struct {
					BlockID string          `json:"block_id"`
					Name    string          `json:"name"`
					Payload json.RawMessage `json:"payload"`
				} `json:"payload"`
			} `json:"event"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(payload, &message); err != nil || message.Type != "session_event" {
		return Event{}, false
	}
	inner := message.Payload.Event
	if inner.Type != "block_event" {
		return Event{}, false
	}
	return Event{
		SessionID: message.Payload.SessionID,
		BlockID:   inner.Payload.BlockID,
		Name:      inner.Payload.Name,
		Payload:   inner.Payload.Payload,
	}, true
}
