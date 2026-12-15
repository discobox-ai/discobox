//go:build linux

package rexconformance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	controlProtocol = "rex.control.v1"
	dataProtocol    = "rex.data.terminal.v1"
	// apiRevision is the revision these tests were written against, which a
	// newer server still serves.
	apiRevision = 31
	callTimeout = 10 * time.Second
	// Data messages a terminal sends can be as large as its whole snapshot.
	readLimit = 16 << 20
)

func unixHTTPClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

func dial(ctx context.Context, socket, path, protocol string) (*websocket.Conn, error) {
	conn, response, err := websocket.Dial(ctx, "ws://rex"+path, &websocket.DialOptions{
		HTTPClient: unixHTTPClient(socket), Subprotocols: []string{protocol},
	})
	if response != nil && response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(readLimit)
	return conn, nil
}

// control is one control connection: calls answered by id, and every event
// kept in the order it arrived.
type control struct {
	conn   *websocket.Conn
	socket string

	mu      sync.Mutex
	next    int
	waiting map[string]chan frame
	events  []json.RawMessage
	arrived chan struct{}
	err     error
}

func openControl(t *testing.T, socket string) *control {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	conn, err := dial(ctx, socket, "/api/control", controlProtocol)
	if err != nil {
		t.Fatalf("open control connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	// A connection that names no API revision speaks revision 0, which has few
	// of the methods used here.
	hello := fmt.Sprintf(`{"type":"hello","protocol":%q,"api_revision":%d}`, controlProtocol, apiRevision)
	if err := conn.Write(ctx, websocket.MessageText, []byte(hello)); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	var welcome struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &welcome); err != nil || welcome.Type != "welcome" {
		t.Fatalf("want a welcome, got %s (%v)", data, err)
	}
	c := &control{conn: conn, socket: socket, waiting: map[string]chan frame{}, arrived: make(chan struct{})}
	// The test's context ends before its cleanups run, which close conn.
	go c.read(context.WithoutCancel(t.Context()))
	return c
}

func (c *control) read(ctx context.Context) {
	for {
		_, data, err := c.conn.Read(ctx)
		var message frame
		if err == nil {
			err = json.Unmarshal(data, &message)
		}
		c.mu.Lock()
		switch {
		case err != nil:
			c.err = err
			for _, waiter := range c.waiting {
				close(waiter)
			}
			c.waiting = map[string]chan frame{}
		case message.Type == "event":
			c.events = append(c.events, data)
		case message.Type == "response":
			if waiter, ok := c.waiting[message.ID]; ok {
				delete(c.waiting, message.ID)
				waiter <- message
			}
		}
		close(c.arrived)
		c.arrived = make(chan struct{})
		c.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// send makes one request and returns its response frame, an error response
// included.
func (c *control) send(t *testing.T, method string, payload any) frame {
	t.Helper()
	answer := make(chan frame, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		t.Fatalf("control connection closed: %v", c.err)
	}
	c.next++
	id := fmt.Sprintf("control-%d", c.next)
	c.waiting[id] = answer
	c.mu.Unlock()

	request := map[string]any{"type": "request", "id": id, "method": method}
	if payload != nil {
		request["payload"] = payload
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	select {
	case response, ok := <-answer:
		if !ok {
			t.Fatalf("%s: control connection closed", method)
		}
		return response
	case <-ctx.Done():
		t.Fatalf("%s: no response", method)
		return frame{}
	}
}

// call makes a request that must succeed and decodes its payload into result,
// when result is not nil.
func (c *control) call(t *testing.T, method string, payload, result any) {
	t.Helper()
	response := c.send(t, method, payload)
	if response.Error != nil {
		t.Fatalf("%s: %s (%d): %s", method, response.Error.Code, response.Error.Status, response.Error.Message)
	}
	if result != nil {
		decode(t, response.Payload, result)
	}
}

// await returns the first event match accepts, among those received and
// those that follow.
func (c *control) await(t *testing.T, what string, match func(event) bool) event {
	t.Helper()
	deadline := time.After(callTimeout)
	for seen := 0; ; {
		c.mu.Lock()
		pending, arrived, err := c.events[seen:], c.arrived, c.err
		seen = len(c.events)
		c.mu.Unlock()
		for _, data := range pending {
			if next, ok := blockEvent(data); ok && match(next) {
				return next
			}
		}
		if err != nil {
			t.Fatalf("waiting for %s: control connection closed: %v", what, err)
		}
		select {
		case <-arrived:
		case <-deadline:
			t.Fatalf("no %s event", what)
		}
	}
}

// event is a block's event, as a session event carries it.
type event struct {
	BlockID string
	Name    string
	Payload json.RawMessage
	// Frame is the whole event frame.
	Frame json.RawMessage
}

func blockEvent(data json.RawMessage) (event, bool) {
	var message struct {
		Payload struct {
			Payload struct {
				Event struct {
					Type    string `json:"type"`
					Payload struct {
						BlockID string          `json:"block_id"`
						Name    string          `json:"name"`
						Payload json.RawMessage `json:"payload"`
					} `json:"payload"`
				} `json:"event"`
			} `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &message); err != nil {
		return event{}, false
	}
	inner := message.Payload.Payload.Event
	if inner.Type != "block_event" {
		return event{}, false
	}
	return event{BlockID: inner.Payload.BlockID, Name: inner.Payload.Name, Payload: inner.Payload.Payload, Frame: data}, true
}

// openData opens a terminal's data connection and returns it with the
// server's answer to its HELLO.
func (c *control) openData(t *testing.T, sessionID, blockID string) (*websocket.Conn, []byte) {
	t.Helper()
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	c.call(t, "data.connect", map[string]any{
		"session_id": sessionID, "block_id": blockID, "data_ref_id": "terminal", "subprotocol": dataProtocol,
	}, &ticket)
	id, err := base64.RawURLEncoding.DecodeString(ticket.Ticket)
	if err != nil {
		t.Fatalf("data ticket %q: %v", ticket.Ticket, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	conn, err := dial(ctx, c.socket, "/api/data", dataProtocol)
	if err != nil {
		t.Fatalf("open data connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(ctx, websocket.MessageBinary, append([]byte{1}, id...)); err != nil {
		t.Fatalf("send HELLO: %v", err)
	}
	return conn, readData(t, conn)
}

func readData(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read data connection: %v", err)
	}
	return data
}
