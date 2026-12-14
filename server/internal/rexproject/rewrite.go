package rexproject

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// rewrite is message with each string in ids replaced by what ids maps it
// to: a box's session and client IDs for the project's, one way, and back
// the other. The values of data and text are left as they are: what a client
// types and what a terminal holds are never IDs. When labels is set, an
// object naming one of its sessions in session_id is given that session's
// label: a box's rex labels its session after the box's ID, and the project
// shows it by the box's name.
//
// When own is set, the message is a box's, and own is the one session it
// may name: one whose session fields (sessionField) name another, once
// rewritten, is errForeign. A box's rex has the one session, so a message
// naming another is a box speaking for a sibling, which the client would
// take as that sibling's.
func rewrite(message json.RawMessage, ids, labels map[string]string, own string) (json.RawMessage, error) {
	if len(message) == 0 {
		return message, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(message))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	r := rewriter{ids: ids, labels: labels, own: own}
	value = r.value(value)
	if r.foreign {
		return nil, errForeign
	}
	return json.Marshal(value)
}

// errForeign is a box's message that names a session not its own.
var errForeign = errors.New("a discobox's Rex server named a session not its own")

type rewriter struct {
	ids, labels map[string]string
	own         string
	foreign     bool
}

func (r *rewriter) value(value any) any {
	return r.field(value, false)
}

// field rewrites one value. session is whether it is a field that names a
// session (sessionField), which is all the own check reads: a title, a
// label or a directory a program sets may read like a session ID too.
func (r *rewriter) field(value any, session bool) any {
	switch v := value.(type) {
	case string:
		if replaced, ok := r.ids[v]; ok {
			v = replaced
		}
		if session && r.own != "" && v != r.own {
			r.foreign = true
		}
		return v
	case []any:
		for i := range v {
			v[i] = r.field(v[i], session)
		}
		return v
	case map[string]any:
		for key, field := range v {
			if key == "data" || key == "text" {
				continue
			}
			v[key] = r.field(field, sessionField(key))
		}
		// A session's own object, not a window's or a block's in it, which
		// name their session too and carry labels of their own.
		_, window := v["window_id"]
		_, block := v["block_id"]
		if session, ok := v["session_id"].(string); ok && !window && !block {
			if label, ok := r.labels[session]; ok {
				if _, has := v["label"]; has {
					v["label"] = label
				}
			}
		}
		return v
	}
	return value
}

// sessionField reports whether a key names a session, or sessions, by rex's
// naming: session_id, and any key ending in _session_id or _session_ids
// (attach_session_ids, from_session_id).
func sessionField(key string) bool {
	return key == "session_id" || key == "session_ids" ||
		strings.HasSuffix(key, "_session_id") || strings.HasSuffix(key, "_session_ids")
}
