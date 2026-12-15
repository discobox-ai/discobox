package rexrelay

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// NotSupported is the error code a request a hop refuses is answered with.
const NotSupported = "not_supported"

// TerminalCreator is the creator of every block in a box's session: each of
// the box's terminals is one of its blocks (ADR 26-12-08-817 §3).
const TerminalCreator = "com.superlogical.terminal"

// forwarded are the rex methods a hop passes to a box's rex-server, besides
// the terminal block's own that terminalMethods lists. The list is of what is
// allowed, not of what is refused: rex is not pinned (ADR 26-12-08-817 §8),
// so a method a later rex adds reaches no box until it is read and added
// here. Left out, and so refused:
//
//   - a session's creation, destruction, order, label and windows' moves
//     between sessions: the box has the one session its agent made and
//     finds by its label (session.create, session.destroy, session.move,
//     session.set_label, session.transfer_window);
//   - a block a client would open, or reopen: rex would start its program
//     outside any exec, with no scope, no exec user and no transcript, until
//     rex can start a client's block through the launcher (U3)
//     (session.new_block, session.new_split, session.new_window,
//     session.new_layer, client.undo_close);
//   - what runs code or actions in rex for a client, and the answers to
//     them, since a client's action can open a block or type into one past
//     the route (client.action, client.perform, client.set_script,
//     client.reply);
//   - rex's administration: every server.* method but its version, status
//     and identity, and the host list's changes (hosts.put, hosts.remove).
var forwarded = map[string]bool{
	"block.close":                   true,
	"block.event":                   true,
	"block.method":                  true,
	"block_creator.list":            true,
	"client.inspect":                true,
	"client.key":                    true,
	"client.keymap":                 true,
	"client.list":                   true,
	"client.set_label":              true,
	"data.connect":                  true,
	"focus_history.reverse":         true,
	"help.all":                      true,
	"hosts.list":                    true,
	"server.status":                 true,
	"server.version":                true,
	"server.whoami":                 true,
	"session.attach":                true,
	"session.attach_all":            true,
	"session.bootstrap":             true,
	"session.close_layer":           true,
	"session.close_window":          true,
	"session.describe_block":        true,
	"session.detach":                true,
	"session.detach_block":          true,
	"session.disown_block":          true,
	"session.float_block":           true,
	"session.focus_block":           true,
	"session.focus_direction":       true,
	"session.focus_next_pane":       true,
	"session.focus_next_window":     true,
	"session.focus_previous_pane":   true,
	"session.focus_previous_window": true,
	"session.focus_window":          true,
	"session.help":                  true,
	"session.list":                  true,
	"session.list_blocks":           true,
	"session.list_clients":          true,
	"session.lower_layer":           true,
	"session.move_block":            true,
	"session.move_window":           true,
	"session.own_block":             true,
	"session.raise_layer":           true,
	"session.resize_layer":          true,
	"session.resize_pane":           true,
	"session.set_block_label":       true,
	"session.set_layer_state":       true,
	"session.set_window_label":      true,
	"session.swap_blocks":           true,
	"session.view":                  true,
	"session.zoom_block":            true,
	"target.complete":               true,
	"target.resolve":                true,
}

// terminalMethods are the terminal block's own methods a hop passes on, by
// short name: by their full name, com.superlogical.terminal.<name>, or
// named in block.method. Listed one by one, as forwarded is, from rex's
// catalog. Left out: upload_begin, after which rex types the uploaded
// files' paths into the terminal itself, past the input the route records.
var terminalMethods = map[string]bool{
	"blob_read":              true,
	"clear":                  true,
	"clipboard_read":         true,
	"download_begin":         true,
	"format":                 true,
	"input_mode":             true,
	"list_dir":               true,
	"modes":                  true,
	"ports":                  true,
	"process":                true,
	"program_resume_records": true,
	"program_status":         true,
	"pwd":                    true,
	"reset":                  true,
	"resize":                 true,
	"set_theme":              true,
	"size":                   true,
	"title":                  true,
	"write":                  true,
}

// Forwarded reports whether a hop passes method to a box's rex-server: one
// of forwarded's, or a terminal block's own method, named in full, that
// terminalMethods lists. A block.method request is checked further, by the
// method it names (Refused).
func Forwarded(method string) bool {
	if forwarded[method] {
		return true
	}
	name, ok := strings.CutPrefix(method, TerminalCreator+".")
	return ok && terminalMethods[name]
}

// blockEvents are the block.event types a hop passes on: the ones a box's
// route records as the terminal's input (a key and a paste), by their type.
// Listed as forwarded is: an event type a later rex adds that types into
// the terminal would reach it unrecorded. Left out, and so refused, are the
// mouse, wheel and focus events rex 1.0.1 also takes from a client: each
// puts bytes into the terminal no input record holds.
var blockEvents = map[string]bool{
	"key":   true,
	"paste": true,
}

// Refused says why a hop refuses req, or false for one it passes on: a
// method Forwarded does not name, a block.method naming a block method
// terminalMethods does not list, or a block.event of a type blockEvents
// does not list.
func Refused(req Request) (string, bool) {
	if !Forwarded(req.Method) {
		return Refusal(req.Method), true
	}
	switch req.Method {
	case "block.method":
		var payload any
		if json.Unmarshal(req.Payload, &payload) != nil || !terminalMethods[LookupString(payload, "method")] {
			return "A discobox's Rex server does not take this block method from a Rex client.", true
		}
	case "block.event":
		var payload any
		if json.Unmarshal(req.Payload, &payload) != nil || !blockEvents[LookupString(payload, "event", "type")] {
			return "A discobox's Rex server takes only key and paste events from a Rex client.", true
		}
	}
	return "", false
}

// Refusal is what a refused method is answered with, in rex's error's words.
func Refusal(method string) string {
	switch {
	case method == "session.create", method == "session.destroy", method == "session.move",
		method == "session.set_label", method == "session.transfer_window":
		return "A discobox has one Rex session, made and ended with the discobox."
	case strings.HasPrefix(method, "session.new_"), method == "client.undo_close":
		return "A discobox's terminals are opened through Discobox, not by a Rex client."
	case strings.HasPrefix(method, "server."), strings.HasPrefix(method, "hosts."):
		return "A discobox's Rex server is administered by Discobox."
	}
	return "A discobox's Rex server does not take this method from a Rex client."
}

// Request is a control request, as a hop reads it and passes it on.
type Request struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ReadRequest reads one control message as a request, by its exact keys: a
// client sends only requests after its hello, so a message that is anything
// else is a protocol error, as rex would have it. The payload is re-encoded
// (Canonical), so what a hop reads of it and what it passes on are one
// reading: rex is never handed a key spelled twice, or in other cases, that
// it could read differently from the hop.
func ReadRequest(message []byte) (Request, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(message, &fields) != nil {
		return Request{}, false
	}
	var req Request
	if json.Unmarshal(fields["type"], &req.Type) != nil || req.Type != "request" ||
		json.Unmarshal(fields["id"], &req.ID) != nil || req.ID == "" ||
		json.Unmarshal(fields["method"], &req.Method) != nil || req.Method == "" {
		return Request{}, false
	}
	if payload, ok := fields["payload"]; ok && string(payload) != "null" {
		canonical, err := Canonical(payload)
		if err != nil {
			return Request{}, false
		}
		req.Payload = canonical
	}
	return req, true
}

// CanonicalHello is a client's hello, re-encoded as Canonical does.
func CanonicalHello(message []byte) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(message, &fields) != nil {
		return nil, false
	}
	var kind string
	if json.Unmarshal(fields["type"], &kind) != nil || kind != "hello" {
		return nil, false
	}
	hello, err := Canonical(message)
	return hello, err == nil
}

// Canonical is message re-encoded: every object's keys once each, the last
// of a key given twice, by its exact spelling, and numbers as written. Read
// as Canonical has it, by exact keys, a message means one thing to a hop and
// to rex.
func Canonical(message json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(message))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, errTrailing
	}
	return json.Marshal(value)
}

var errTrailing = errors.New("more than one JSON value")

// Lookup is the value at path in a decoded message, by exact keys.
func Lookup(value any, path ...string) any {
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// LookupString is the string at path in a decoded message, by exact keys, or
// empty.
func LookupString(value any, path ...string) string {
	s, _ := Lookup(value, path...).(string)
	return s
}
