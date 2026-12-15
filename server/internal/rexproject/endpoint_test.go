package rexproject

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// A box's IDs are rewritten to the project's and back, and nothing a client
// types or a terminal holds is (ADR 26-12-08-817 §9).
func TestRewriteNamespacesIDsButNotText(t *testing.T) {
	ids := map[string]string{"session:box": "session:proj", "client:box": "client:proj"}
	labels := map[string]string{"session:proj": "web"}
	got, err := rewrite(json.RawMessage(`{
		"session":{"session_id":"session:box","label":"sbx_1","n":12345678901234567890},
		"window":{"session_id":"session:box","window_id":"w","label":"shell"},
		"block":{"session_id":"session:box","block_id":"b","label":"bash"},
		"clients":["client:box","client:other"],
		"args":{"data":"session:box"},
		"payload":{"text":"client:box"}}`), ids, labels, "")
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(got, &value); err != nil {
		t.Fatal(err)
	}
	session := value["session"].(map[string]any)
	if session["session_id"] != "session:proj" || session["label"] != "web" {
		t.Errorf("session = %v", session)
	}
	if !strings.Contains(string(got), "12345678901234567890") {
		t.Errorf("a large number did not survive: %s", got)
	}
	if window := value["window"].(map[string]any); window["session_id"] != "session:proj" || window["label"] != "shell" {
		t.Errorf("window = %v", window)
	}
	if block := value["block"].(map[string]any); block["session_id"] != "session:proj" || block["label"] != "bash" {
		t.Errorf("block = %v", block)
	}
	if clients := value["clients"].([]any); clients[0] != "client:proj" || clients[1] != "client:other" {
		t.Errorf("clients = %v", clients)
	}
	if data := value["args"].(map[string]any)["data"]; data != "session:box" {
		t.Errorf("typed data was rewritten: %v", data)
	}
	if text := value["payload"].(map[string]any)["text"]; text != "client:box" {
		t.Errorf("text was rewritten: %v", text)
	}
}

// A session query names boxes by session ID, its end, or the box's name.
// A box's message naming any session but its own is not passed on: the
// client would take it as that session's box's.
func TestABoxSpeaksOnlyForItsOwnSession(t *testing.T) {
	ids := map[string]string{"session:box": "session:proj"}
	if _, err := rewrite(json.RawMessage(`{"type":"session_destroyed","payload":{"session_id":"session:box"}}`), ids, nil, "session:proj"); err != nil {
		t.Fatalf("the box's own session: %v", err)
	}
	if _, err := rewrite(json.RawMessage(`{"type":"session_destroyed","payload":{"session_id":"session:sibling"}}`), ids, nil, "session:proj"); !errors.Is(err, errForeign) {
		t.Fatalf("another session: %v", err)
	}
	for _, message := range []string{
		`{"attach_session_ids":["session:box","session:sibling"]}`,
		`{"from_session_id":"session:sibling"}`,
		`{"sessions":[{"session_id":"session:sibling"}]}`,
	} {
		if _, err := rewrite(json.RawMessage(message), ids, nil, "session:proj"); !errors.Is(err, errForeign) {
			t.Errorf("%s: %v", message, err)
		}
	}
	// What only reads like a session ID: typed text, a terminal's content,
	// a title or a label a program set.
	for _, message := range []string{
		`{"block_event":{"data":"session:sibling","text":"session:sibling"}}`,
		`{"session_id":"session:box","title":"session: main","label":"session:x","cwd":"session:/tmp"}`,
	} {
		if _, err := rewrite(json.RawMessage(message), ids, nil, "session:proj"); err != nil {
			t.Errorf("%s: %v", message, err)
		}
	}
	e := New(t.Context(), nil, nil)
	if e.namedID("session", "sbx_1") == New(t.Context(), nil, nil).namedID("session", "sbx_1") {
		t.Fatal("a project session ID can be told from the box's ID alone")
	}
}

func TestMatchBoxes(t *testing.T) {
	e := New(t.Context(), nil, nil)
	boxes := []Box{{ID: "sbx_1", Label: "Web"}, {ID: "sbx_2", Label: "api"}, {ID: "sbx_3", Label: "web"}}
	two := e.namedID("session", "sbx_2")
	for _, tc := range []struct {
		query, caller string
		want          []string
	}{
		{"", "", []string{"sbx_1"}},
		{"", two, []string{"sbx_2"}},
		{two, "", []string{"sbx_2"}},
		{two[len(two)-8:], "", []string{"sbx_2"}},
		{"API", "", []string{"sbx_2"}},
		{"web", "", []string{"sbx_1", "sbx_3"}},
		{"nothing", "", nil},
	} {
		var got []string
		for _, i := range matchBoxes(boxes, e.sessionIDs(boxes), tc.query, tc.caller) {
			got = append(got, boxes[i].ID)
		}
		if len(got) != len(tc.want) || (len(got) > 0 && got[0] != tc.want[0]) || (len(got) > 1 && got[1] != tc.want[1]) {
			t.Errorf("matchBoxes(%q, %q) = %v, want %v", tc.query, tc.caller, got, tc.want)
		}
	}
	if e.namedID("session", "sbx_1") == e.namedID("client", "sbx_1") || e.namedID("session", "sbx_1") == e.namedID("session", "sbx_2") {
		t.Error("named IDs collide")
	}
}

// A data ticket and a stream's token work once, for the caller they were
// handed to, and for no longer than they are good for.
func TestDataTicketsAreTheCallers(t *testing.T) {
	e := New(t.Context(), nil, nil)
	owner := caller{projectID: "proj_a", userID: "usr_a"}
	boxTicket := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	issue := func() []byte {
		t.Helper()
		id, err := e.issueTicket(owner, "sbx_1", boxTicket)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(id)
		if err != nil || len(decoded) != 16 {
			t.Fatalf("ticket %q", id)
		}
		return decoded
	}
	for _, other := range []caller{
		{projectID: "proj_b", userID: "usr_a"},
		{projectID: "proj_a", userID: "usr_b"},
		{projectID: "proj_a", userID: "usr_a", issuer: "elsewhere"},
	} {
		if _, ok := e.takeTicket(issue(), other); ok {
			t.Errorf("%+v took the owner's ticket", other)
		}
	}
	id := issue()
	if got, ok := e.takeTicket(id, owner); !ok || got.sandboxID != "sbx_1" {
		t.Fatalf("the owner's ticket was refused")
	}
	if _, ok := e.takeTicket(id, owner); ok {
		t.Fatal("a ticket worked twice")
	}
	if _, err := e.issueTicket(owner, "sbx_1", "short"); err == nil {
		t.Fatal("a box's malformed ticket was passed on")
	}
	id = issue()
	e.mu.Lock()
	e.projects["proj_a"].tickets[base64.RawURLEncoding.EncodeToString(id)].expires = time.Now().Add(-time.Second)
	e.mu.Unlock()
	if _, ok := e.takeTicket(id, owner); ok {
		t.Fatal("an expired ticket worked")
	}

	token := e.keepStream(&stream{caller: owner, sandboxID: "sbx_1"})
	if _, ok := e.takeStream(token, caller{projectID: "proj_a", userID: "usr_b"}); ok {
		t.Fatal("another caller resumed the owner's stream")
	}
	token = e.keepStream(&stream{caller: owner, sandboxID: "sbx_1"})
	e.endStream("proj_a", token, -time.Second)
	if _, ok := e.takeStream(token, owner); ok {
		t.Fatal("a stream resumed after its keep")
	}
	token = e.keepStream(&stream{caller: owner, sandboxID: "sbx_1"})
	if s, ok := e.takeStream(token, owner); !ok || s.sandboxID != "sbx_1" {
		t.Fatal("the owner could not resume its stream")
	}
}
