package rexproject

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

// control is a raw control connection to the endpoint.
type control struct {
	t    *testing.T
	conn *websocket.Conn
	next int
	// events are the events read while waiting for a response.
	events []map[string]any
}

// dialControl opens a control connection to endpoint, a project's Rex
// endpoint's URL, as user, holding scopes where the test's router reads
// them.
func dialControl(t *testing.T, endpoint, user, scopes, token string) (*control, map[string]any) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(endpoint, "http") + "/api/control"
	conn, response, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{
		Subprotocols: []string{rexrelay.ControlProtocol}, HTTPHeader: http.Header{"X-Test-User": {user}, "X-Test-Scopes": {scopes}},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(maxControl)
	t.Cleanup(func() { _ = conn.CloseNow() })
	hello := map[string]any{"type": "hello", "api_revision": apiRevision}
	if token != "" {
		hello["reconnect_token"] = token
	}
	data, err := json.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(t.Context(), websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
	_, answer, err := conn.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var welcome map[string]any
	if err := json.Unmarshal(answer, &welcome); err != nil || welcome["type"] != "welcome" {
		t.Fatalf("welcome: %s", answer)
	}
	return &control{t: t, conn: conn}, welcome
}

// call makes a request and returns its response, keeping the events that
// came before it.
func (c *control) call(method string, payload any) map[string]any {
	c.t.Helper()
	c.next++
	id := fmt.Sprintf("test-%d", c.next)
	data, err := json.Marshal(map[string]any{"type": "request", "id": id, "method": method, "payload": payload})
	if err != nil {
		c.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), 30*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, data); err != nil {
		c.t.Fatal(err)
	}
	for {
		_, message, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatalf("%s: %v", method, err)
		}
		var frame map[string]any
		if err := json.Unmarshal(message, &frame); err != nil {
			c.t.Fatal(err)
		}
		if frame["type"] == "event" {
			c.events = append(c.events, frame)
			continue
		}
		if frame["type"] == "response" && frame["id"] == id {
			return frame
		}
	}
}

func payloadOf(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	if response["error"] != nil {
		t.Fatalf("call failed: %v", response["error"])
	}
	payload, _ := response["payload"].(map[string]any)
	return payload
}
