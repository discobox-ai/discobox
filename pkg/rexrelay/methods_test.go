package rexrelay

import (
	"encoding/json"
	"testing"
)

// What a hop passes to a box's rex, and what it refuses (ADR 26-12-08-817
// §§3, 9): a list of what is allowed, so a method rex adds is refused.
func TestForwarded(t *testing.T) {
	for method, forwarded := range map[string]bool{
		"session.list":                           true,
		"session.attach":                         true,
		"session.view":                           true,
		"block.method":                           true,
		"block.event":                            true,
		"client.key":                             true,
		"data.connect":                           true,
		"server.version":                         true,
		"server.status":                          true,
		"server.whoami":                          true,
		"com.superlogical.terminal.write":        true,
		"com.superlogical.terminal.format":       true,
		"session.create":                         false,
		"session.destroy":                        false,
		"session.move":                           false,
		"session.set_label":                      false,
		"session.transfer_window":                false,
		"session.new_block":                      false,
		"session.new_split":                      false,
		"session.new_window":                     false,
		"session.new_layer":                      false,
		"client.undo_close":                      false,
		"client.action":                          false,
		"client.perform":                         false,
		"client.set_script":                      false,
		"client.reply":                           false,
		"server.stop":                            false,
		"server.pairing.open":                    false,
		"hosts.put":                              false,
		"hosts.remove":                           false,
		"session.new_thing_a_later_rex_adds":     false,
		"com.superlogical.fs.upload_begin":       false,
		"com.superlogical.terminal.":             false,
		"com.superlogical.terminal.upload_begin": false,
		"com.superlogical.terminal.respawn_a_later_rex_adds": false,
		"com.superlogical.terminal.a.b":                      false,
		"":                                                   false,
	} {
		if got := Forwarded(method); got != forwarded {
			t.Errorf("Forwarded(%q) = %v, want %v", method, got, forwarded)
		}
		if !forwarded && Refusal(method) == "" {
			t.Errorf("%q is refused with no reason", method)
		}
	}
}

// A block.method request is refused unless the block method it names is
// one a hop passes on by its full name.
func TestRefusedChecksTheBlockMethodNamed(t *testing.T) {
	for payload, refused := range map[string]bool{
		`{"session_id":"s","block_id":"b","method":"write","args":{"data":"x"}}`: false,
		`{"session_id":"s","block_id":"b","method":"format"}`:                    false,
		`{"session_id":"s","block_id":"b","method":"upload_begin"}`:              true,
		`{"session_id":"s","block_id":"b","method":"respawn"}`:                   true,
		`{"session_id":"s","block_id":"b","method":"write","method":"respawn"}`:  true,
		`{"session_id":"s","block_id":"b","Method":"respawn","method":"write"}`:  false,
		`{"session_id":"s","block_id":"b"}`:                                      true,
	} {
		req, ok := ReadRequest([]byte(`{"type":"request","id":"1","method":"block.method","payload":` + payload + `}`))
		if !ok {
			t.Fatalf("%s: not read", payload)
		}
		if reason, got := Refused(req); got != refused || (got && reason == "") {
			t.Errorf("%s: refused %v (%q), want %v", payload, got, reason, refused)
		}
	}
	if _, refused := Refused(Request{Method: "block.method"}); !refused {
		t.Error("a block.method with no payload was passed on")
	}
	if _, refused := Refused(Request{Method: "session.create"}); !refused {
		t.Error("session.create was passed on")
	}
}

// A block.event request is refused unless its event is of a type a box's
// route records as the terminal's input: a key or a paste.
func TestRefusedChecksTheBlockEventType(t *testing.T) {
	for payload, refused := range map[string]bool{
		`{"block_id":"b","event":{"type":"key","payload":{"key":"enter"}}}`:      false,
		`{"block_id":"b","event":{"type":"paste","payload":{"text":"x"}}}`:       false,
		`{"block_id":"b","event":{"type":"type_a_later_rex_adds","payload":{}}}`: true,
		`{"block_id":"b","event":{"type":"mouse","payload":{}}}`:                 true,
		`{"block_id":"b","event":{"Type":"key","type":"input"}}`:                 true,
		`{"block_id":"b","event":{"type":"input","type":"key"}}`:                 false,
		`{"block_id":"b"}`: true,
	} {
		req, ok := ReadRequest([]byte(`{"type":"request","id":"1","method":"block.event","payload":` + payload + `}`))
		if !ok {
			t.Fatalf("%s: not read", payload)
		}
		if reason, got := Refused(req); got != refused || (got && reason == "") {
			t.Errorf("%s: refused %v (%q), want %v", payload, got, reason, refused)
		}
	}
	if _, refused := Refused(Request{Method: "block.event"}); !refused {
		t.Error("a block.event with no payload was passed on")
	}
}

// A request is read by its exact keys and passed on as read: a key spelled
// twice is its last, and one in other cases is another key.
func TestReadRequestIsCanonical(t *testing.T) {
	for _, tc := range []struct {
		message, method, forwarded string
		ok                         bool
	}{
		{`{"type":"request","id":"1","method":"session.list"}`, "session.list", `{"type":"request","id":"1","method":"session.list"}`, true},
		{`{"type":"request","id":"1","method":"server.version","method":"server.stop"}`, "server.stop", `{"type":"request","id":"1","method":"server.stop"}`, true},
		{`{"type":"request","id":"1","method":"server.version","Method":"server.stop","payload":{"a":1}}`, "server.version", `{"type":"request","id":"1","method":"server.version","payload":{"a":1}}`, true},
		{`{"type":"request","id":"1","method":"m","payload":{"b":"x","b":"y","B":"z","n":12345678901234567890}}`, "m", `{"type":"request","id":"1","method":"m","payload":{"B":"z","b":"y","n":12345678901234567890}}`, true},
		{`{"type":"request","id":"1","Method":"server.stop"}`, "", "", false},
		{`{"type":"Request","id":"1","method":"session.list"}`, "", "", false},
		{`{"type":"request","method":"session.list"}`, "", "", false},
		{`{"type":"request","id":1,"method":"session.list"}`, "", "", false},
		{`[1]`, "", "", false},
	} {
		req, ok := ReadRequest([]byte(tc.message))
		if ok != tc.ok || req.Method != tc.method {
			t.Errorf("%s: read %q, %v; want %q, %v", tc.message, req.Method, ok, tc.method, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		forwarded, err := json.Marshal(req)
		if err != nil || string(forwarded) != tc.forwarded {
			t.Errorf("%s: forwarded %s, %v; want %s", tc.message, forwarded, err, tc.forwarded)
		}
	}
	if hello, ok := CanonicalHello([]byte(`{"type":"hello","api_revision":31,"api_revision":30}`)); !ok || string(hello) != `{"api_revision":30,"type":"hello"}` {
		t.Errorf("hello = %s, %v", hello, ok)
	}
	if _, ok := CanonicalHello([]byte(`{"type":"request","id":"1","method":"server.stop"}`)); ok {
		t.Error("a request was taken for a hello")
	}
}

func TestLookupIsByExactKeys(t *testing.T) {
	var value any
	if err := json.Unmarshal([]byte(`{"args":{"data":"x"},"Args":{"data":"y"}}`), &value); err != nil {
		t.Fatal(err)
	}
	if got := LookupString(value, "args", "data"); got != "x" {
		t.Errorf("args.data = %q", got)
	}
	if got := LookupString(value, "ARGS", "data"); got != "" {
		t.Errorf("ARGS.data = %q", got)
	}
}
