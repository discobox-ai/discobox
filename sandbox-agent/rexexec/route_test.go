package rexexec

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/x/shorttmp"
)

// What a request types into a terminal, as the route records it.
func TestTheRexRouteReadsWhatARequestTypes(t *testing.T) {
	for _, tc := range []struct {
		method, payload, typed string
	}{
		{terminalWrite, `{"block_id":"b","args":{"data":"ls\r"}}`, "ls\r"},
		{"block.method", `{"block_id":"b","method":"write","args":{"data":"x"}}`, "x"},
		{"block.method", `{"block_id":"b","method":"resize","args":{"data":"x"}}`, ""},
		{"block.event", `{"block_id":"b","event":{"type":"paste","payload":{"text":"p"}}}`, "p"},
		{"block.event", `{"block_id":"b","event":{"type":"key","payload":{"text":"k","action":"release"}}}`, ""},
		{"block.event", `{"block_id":"b","event":{"type":"mouse","payload":{"text":"m"}}}`, ""},
		{"client.key", `{"block_id":"b","key":{"key":"a","text":"a"}}`, "a"},
		// A key that types no text is recorded as the bytes a terminal
		// sends for it: the Enter that runs a command, the Ctrl+C that
		// stops one.
		{"client.key", `{"block_id":"b","key":{"key":"enter","mods":"","text":"","action":"press"}}`, "\r"},
		{"client.key", `{"block_id":"b","key":{"key":"key_c","mods":"ctrl","text":"","action":"press"}}`, "\x03"},
		{"client.key", `{"block_id":"b","key":{"key":"key_c","mods":"ctrl","text":"c","action":"press"}}`, "\x03"},
		{"client.key", `{"block_id":"b","key":{"key":"tab","mods":"shift","text":"","action":"press"}}`, "\x1b[Z"},
		{"client.key", `{"block_id":"b","key":{"key":"arrow_up","mods":"","text":"","action":"repeat"}}`, "\x1b[A"},
		{"client.key", `{"block_id":"b","key":{"key":"enter","mods":"","text":"","action":"release"}}`, ""},
		{"client.key", `{"block_id":"b","key":{"key":"shift_left","mods":"shift","text":"","action":"press"}}`, ""},
		{"block.event", `{"block_id":"b","event":{"type":"key","payload":{"key":"backspace","text":"","action":"press"}}}`, "\x7f"},
		{"block.event", `{"block_id":"b","event":{"type":"paste","payload":{"key":"enter","text":""}}}`, ""},
		// Read by exact keys, as rex reads them: a key in other cases is
		// not the key, and a key given twice is its last.
		{terminalWrite, `{"block_id":"b","args":{"data":"real","Data":""}}`, "real"},
		{terminalWrite, `{"block_id":"b","Args":{"data":"decoy"},"args":{"data":"real"}}`, "real"},
		{terminalWrite, `{"block_id":"b","args":{"Data":"decoy"}}`, ""},
		{terminalWrite, `{"block_id":"other","block_id":"b","args":{"data":"real"}}`, "real"},
		{terminalWrite, `{"block_id":"b","Block_ID":"other","args":{"data":"real"}}`, "real"},
	} {
		record := &clientRecord{}
		rt := New(Config{})
		rt.runs["u"] = &Run{unit: "u", block: "b", activity: make(chan struct{})}
		req, ok := rexrelay.ReadRequest([]byte(`{"type":"request","id":"1","method":"` + tc.method + `","payload":` + tc.payload + `}`))
		if !ok {
			t.Fatalf("%s: not read", tc.payload)
		}
		(&routeControl{rt: rt, record: record}).recordInput(t.Context(), req)
		want := ""
		if tc.typed != "" {
			want = "u:" + tc.typed
		}
		if got := strings.Join(record.did, " "); got != want {
			t.Errorf("%s %s recorded %q, want %q", tc.method, tc.payload, got, want)
		}
	}
}

// clientRecord keeps what a Rex client was recorded as doing.
type clientRecord struct{ did []string }

func (r *clientRecord) Input(_ context.Context, unit string, data []byte) {
	r.did = append(r.did, unit+":"+string(data))
}

func (r *clientRecord) Close(_ context.Context, unit string) {
	r.did = append(r.did, "close "+unit)
}

// Every request that closes a block is recorded against the run in it: the
// block it names, the one a named or the active window focuses, and every one
// in a window or a layer (ADR 26-12-21-903 §4). What takes a block out of a
// window without ending it is not.
func TestRouteRecordsWhatAClientCloses(t *testing.T) {
	view := `{"active_window_id":"w1","windows":[
		{"window_id":"w1","focused_block_id":"b2","layers":[
			{"layer_id":"tiled","blocks":[{"block_id":"b1"},{"block_id":"b2"}]},
			{"layer_id":"float","blocks":[{"block_id":"b3"}]}]},
		{"window_id":"w2","focused_block_id":"b4","layers":[{"layer_id":"tiled2","blocks":[{"block_id":"b4"},{"block_id":"not-ours"}]}]}]}`
	for _, tc := range []struct {
		method, payload, want string
	}{
		{"block.close", `{"session_id":"s","block_id":"b1"}`, "close u1"},
		{"block.close", `{"session_id":"s","block_id":"not-ours"}`, ""},
		{"block.close", `{"session_id":"s","window_id":"w2"}`, "close u4"},
		{"session.close_window", `{"session_id":"s","window_id":"w2"}`, "close u4"},
		{"session.close_window", `{"session_id":"s","window_id":null}`, "close u1 close u2 close u3"},
		{"session.close_window", `{"session_id":"s"}`, "close u1 close u2 close u3"},
		{"session.close_window", `{"session_id":"s","window_id":"gone"}`, ""},
		{"session.close_layer", `{"session_id":"s","layer_id":"float"}`, "close u3"},
		{"session.close_layer", `{"session_id":"s","layer_id":null}`, ""},
		{"session.detach_block", `{"session_id":"s","block_id":"b1"}`, ""},
	} {
		rt := New(Config{})
		for _, n := range []string{"1", "2", "3", "4"} {
			rt.runs["u"+n] = &Run{unit: "u" + n, block: "b" + n, activity: make(chan struct{})}
		}
		answerSessionView(t, rt, view)
		record := &clientRecord{}
		(&routeControl{rt: rt, record: record}).recordClose(t.Context(), rexrelay.Request{Method: tc.method, Payload: []byte(tc.payload)})
		if got := strings.Join(record.did, " "); got != tc.want {
			t.Errorf("%s %s recorded %q, want %q", tc.method, tc.payload, got, tc.want)
		}
	}
}

// answerSessionView connects rt to a rex that answers session.view with view.
func answerSessionView(t *testing.T, rt *Runtime, view string) {
	t.Helper()
	socket := filepath.Join(shorttmp.Dir(t), "rex.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{controlProtocol}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		answer := `{"type":"welcome"}`
		for {
			_, message, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var request frame
			if json.Unmarshal(message, &request) == nil && request.Type == "request" {
				answer = `{"type":"response","id":"` + request.ID + `","payload":` + view + `}`
			}
			if conn.Write(r.Context(), websocket.MessageText, []byte(answer)) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	ctl, err := dialControl(t.Context(), socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ctl.close)
	rt.current = &session{ctl: ctl, id: "s"}
}
