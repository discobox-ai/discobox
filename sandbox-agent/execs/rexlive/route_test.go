//go:build linux

package rexlive_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// routeClient is a Rex client's control connection through the box's Rex
// route.
type routeClient struct {
	t    *testing.T
	conn *websocket.Conn
	next int
}

func (b box) routeServer(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/control", b.rex.ServeControl)
	mux.HandleFunc("/data", b.rex.ServeData)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func dialRoute(t *testing.T, url string) *routeClient {
	t.Helper()
	conn, response, err := websocket.Dial(t.Context(), url+"/control", &websocket.DialOptions{Subprotocols: []string{rexrelay.ControlProtocol}})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(rexrelay.MaxControlMessage)
	t.Cleanup(func() { _ = conn.CloseNow() })
	c := &routeClient{t: t, conn: conn}
	c.send(`{"type":"hello","api_revision":31}`)
	if welcome := c.read(); welcome["type"] != "welcome" {
		t.Fatalf("hello answered %v", welcome)
	}
	return c
}

func (c *routeClient) send(message string) {
	c.t.Helper()
	if err := c.conn.Write(c.t.Context(), websocket.MessageText, []byte(message)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *routeClient) read() map[string]any {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 15*time.Second)
	defer cancel()
	_, message, err := c.conn.Read(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	var frame map[string]any
	if err := json.Unmarshal(message, &frame); err != nil {
		c.t.Fatal(err)
	}
	return frame
}

// raw sends a request as written and returns its response, by its id.
func (c *routeClient) raw(id, message string) map[string]any {
	c.t.Helper()
	c.send(message)
	for {
		if frame := c.read(); frame["type"] == "response" && frame["id"] == id {
			return frame
		}
	}
}

func (c *routeClient) call(method string, payload any) map[string]any {
	c.t.Helper()
	c.next++
	id := fmt.Sprintf("route-%d", c.next)
	data, err := json.Marshal(map[string]any{"type": "request", "id": id, "method": method, "payload": payload})
	if err != nil {
		c.t.Fatal(err)
	}
	return c.raw(id, string(data))
}

func refused(response map[string]any) bool {
	failed, _ := response["error"].(map[string]any)
	return failed["code"] == "not_supported"
}

// TestRexRoute drives the box's Rex route as a Rex client would: what it
// types into an exec's terminal reaches the program and is recorded as the
// exec's input, what the route refuses never reaches rex, and a terminal's
// data stream opens through it.
func TestRexRoute(t *testing.T) {
	b := newBox(t)
	run := b.start(t)
	url := b.routeServer(t)
	c := dialRoute(t, url)

	listed := c.call("session.list", nil)
	sessions, _ := listed["payload"].(map[string]any)["sessions"].([]any)
	var session string
	for _, s := range sessions {
		if s.(map[string]any)["label"] == "rexlive" {
			session = s.(map[string]any)["session_id"].(string)
		}
	}
	if session == "" {
		t.Fatalf("no rexlive session in %v", listed)
	}
	if attached := c.call("session.attach", map[string]any{"session_id": session}); attached["error"] != nil {
		t.Fatalf("attach: %v", attached)
	}

	written := c.call("com.superlogical.terminal.write", map[string]any{
		"session_id": session, "block_id": run.BlockID, "args": map[string]any{"data": "echo via-$((6*7))-route\r"},
	})
	if written["error"] != nil {
		t.Fatalf("write: %v", written)
	}
	b.awaitScreen(t, run.ID, "via-42-route")
	pasted := c.call("block.event", map[string]any{
		"session_id": session, "block_id": run.BlockID, "event": map[string]any{"type": "paste", "payload": map[string]any{"text": "echo pasted-$((1+2))"}},
	})
	if pasted["error"] != nil {
		t.Fatalf("paste: %v", pasted)
	}
	// A shell reads a paste as text alone, run on the Enter after it.
	c.call("com.superlogical.terminal.write", map[string]any{"session_id": session, "block_id": run.BlockID, "args": map[string]any{"data": "\r"}})
	b.awaitScreen(t, run.ID, "pasted-3")

	for _, method := range []string{"session.create", "session.destroy", "session.new_split", "session.new_window", "client.perform", "client.set_script", "server.stop", "hosts.put"} {
		if response := c.call(method, map[string]any{"session_id": session}); !refused(response) {
			t.Errorf("%s answered %v", method, response)
		}
	}
	// A request rex might read as another method than the route did: a
	// repeated method is read as its last, and one spelled with other cases
	// is not the method at all; rex is handed what the route read.
	if response := c.raw("dup", `{"type":"request","id":"dup","method":"server.version","method":"server.stop"}`); !refused(response) {
		t.Errorf("a repeated method answered %v", response)
	}
	if response := c.raw("case", `{"type":"request","id":"case","method":"server.version","Method":"server.stop","payload":{}}`); response["error"] != nil {
		t.Errorf("server.version answered %v", response)
	}
	if response := c.call("server.status", nil); response["error"] != nil {
		t.Errorf("rex stopped, or refused its status: %v", response)
	}

	// The terminal's data stream, through the route.
	connected := c.call("data.connect", map[string]any{
		"session_id": session, "block_id": run.BlockID, "data_ref_id": "terminal", "subprotocol": rexrelay.TerminalDataProtocol,
	})
	ticket, _ := connected["payload"].(map[string]any)["ticket"].(string)
	id, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatalf("data.connect: %v", connected)
	}
	data, response, err := websocket.Dial(t.Context(), url+"/data", &websocket.DialOptions{Subprotocols: []string{rexrelay.TerminalDataProtocol}})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = data.CloseNow() }()
	data.SetReadLimit(-1)
	if data.Subprotocol() != rexrelay.TerminalDataProtocol {
		t.Fatalf("data subprotocol %q", data.Subprotocol())
	}
	if err := data.Write(t.Context(), websocket.MessageBinary, append([]byte{0x01}, id...)); err != nil {
		t.Fatal(err)
	}
	_, welcome, err := data.Read(t.Context())
	if err != nil || len(welcome) != 32 || welcome[0] != 0x81 {
		t.Fatalf("data handshake answered %x, %v", welcome, err)
	}

	entries, err := b.manager.Logs(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var input strings.Builder
	for _, entry := range entries {
		if entry.Stream == execs.LogStreamInput {
			input.Write(entry.Data)
		}
	}
	for _, want := range []string{"echo via-$((6*7))-route", "echo pasted-$((1+2))"} {
		if !strings.Contains(input.String(), want) {
			t.Errorf("the exec's input has no %q: %q", want, input.String())
		}
	}
}
