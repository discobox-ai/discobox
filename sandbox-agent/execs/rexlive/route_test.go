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
	"github.com/discobox-ai/discobox/sandbox-agent/store"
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
	mux.HandleFunc("/control", func(w http.ResponseWriter, r *http.Request) { b.rex.ServeControl(w, r, testCaller) })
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
	// However often it typed, the connection is on the exec's trail as input
	// once, and so is what it closes (ADR 26-12-21-903 §4).
	if closed := c.call("block.close", map[string]any{"session_id": session, "block_id": run.BlockID}); closed["error"] != nil {
		t.Fatalf("close: %v", closed)
	}
	for _, typ := range []string{"exec.input", "exec.stop.requested"} {
		events, err := b.store.ListEvents(t.Context(), store.ExecEventFilter{ExecID: run.ID, Type: typ})
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Caller != testCaller {
			t.Errorf("%s: %+v, want one naming the client", typ, events)
		}
	}

	// A window or a floating layer names no block, so the route asks rex which
	// ones a close of it ends.
	inWindow, inLayer := b.start(t), b.start(t)
	if closed := c.call("session.close_window", map[string]any{"session_id": session, "window_id": c.window(session, inWindow.BlockID)["window_id"]}); closed["error"] != nil {
		t.Fatalf("close the window: %v", closed)
	}
	// Only a window with another block in it can float one of them.
	if moved := c.call("session.move_block", map[string]any{"session_id": session, "block_id": inLayer.BlockID, "anchor_block_id": b.start(t).BlockID}); moved["error"] != nil {
		t.Fatalf("move: %v", moved)
	}
	if floated := c.call("session.float_block", map[string]any{"session_id": session, "block_id": inLayer.BlockID, "bounds": []float64{0.1, 0.1, 0.5, 0.5}}); floated["error"] != nil {
		t.Fatalf("float: %v", floated)
	}
	if closed := c.call("session.close_layer", map[string]any{"session_id": session, "layer_id": c.layer(session, inLayer.BlockID)["layer_id"]}); closed["error"] != nil {
		t.Fatalf("close the layer: %v", closed)
	}
	for what, closed := range map[string]execs.Exec{"window": inWindow, "layer": inLayer} {
		b.awaitEnd(t, closed.ID)
		events, err := b.store.ListEvents(t.Context(), store.ExecEventFilter{ExecID: closed.ID, Type: "exec.stop.requested"})
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Caller != testCaller {
			t.Errorf("closing its %s left %+v, want one stop naming the client", what, events)
		}
	}
}

// window and layer are what session.view shows a block in.
func (c *routeClient) window(session, block string) map[string]any {
	c.t.Helper()
	window, _ := c.holding(session, block)
	return window
}

func (c *routeClient) layer(session, block string) map[string]any {
	c.t.Helper()
	_, layer := c.holding(session, block)
	return layer
}

func (c *routeClient) holding(session, block string) (map[string]any, map[string]any) {
	c.t.Helper()
	view := c.call("session.view", map[string]any{"session_id": session})
	payload, _ := view["payload"].(map[string]any)
	windows, _ := payload["windows"].([]any)
	for _, w := range windows {
		window := w.(map[string]any)
		layers, _ := window["layers"].([]any)
		for _, l := range layers {
			layer := l.(map[string]any)
			blocks, _ := layer["blocks"].([]any)
			for _, b := range blocks {
				if b.(map[string]any)["block_id"] == block {
					return window, layer
				}
			}
		}
	}
	c.t.Fatalf("no window of %v holds block %s", view, block)
	return nil, nil
}
