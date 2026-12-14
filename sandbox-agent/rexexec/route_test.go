package rexexec

import (
	"context"
	"testing"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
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
		var got string
		rt := New(Config{RecordInput: func(_ context.Context, unit string, data []byte) { got = unit + ":" + string(data) }})
		rt.runs["u"] = &Run{unit: "u", block: "b", activity: make(chan struct{})}
		req, ok := rexrelay.ReadRequest([]byte(`{"type":"request","id":"1","method":"` + tc.method + `","payload":` + tc.payload + `}`))
		if !ok {
			t.Fatalf("%s: not read", tc.payload)
		}
		(&routeControl{rt: rt}).recordInput(t.Context(), req)
		want := ""
		if tc.typed != "" {
			want = "u:" + tc.typed
		}
		if got != want {
			t.Errorf("%s %s recorded %q, want %q", tc.method, tc.payload, got, want)
		}
	}
}
