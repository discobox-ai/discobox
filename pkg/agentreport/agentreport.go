// Package agentreport reduces a sandbox agent's status to what the control
// plane keeps of it: the facts the server acts on and what a listing shows
// (ADR 26-12-31-025 §2). Everything else in a status is read live, from the
// sandbox.
//
// The pool agent reduces a status before it sends it. The server reduces what
// it receives, and what an earlier release stored, by the same rules, because
// an older pool agent sends a status whole. A reduced report has the members
// of a status, with the names and types they have there, so a reader of a
// status reads a report.
//
// The CLI reduces a report that a server from before this package lists whole,
// so that `ls --full` prints the same of it. It tells a whole report by its
// ports, which every status has, so ports must stay out of what is reported.
package agentreport

import (
	"bytes"
	"encoding/json"
	"time"
)

// fields says what to keep of a JSON value. A nil value keeps the whole of it.
// Otherwise it names the members to keep of an object, or of each object in an
// array.
type fields map[string]fields

// reported is the closed set of what a report holds. A member that a sandbox
// agent adds to its status is not reported until it is added here. Add one only
// for something the server acts on or a listing shows.
var reported = fields{
	"observedAt": nil,
	// The sandbox's name, description and tags.
	"meta": nil,
	// Whether the agent takes what the pool sends of a sign-in.
	"signIns": nil,
	// What the agent has applied of the skills and source resets it was sent.
	"managedSkillsRevision": nil,
	"installedSkillNames":   nil,
	"appliedSourceResets":   nil,
	"oomKills":              nil,
	"autostop": {
		"idle":            nil,
		"blocked":         nil,
		"sleep":           nil,
		"primaryExitedAt": nil,
		"wakeAt":          nil,
	},
	"sessions": {
		"terminalId":     nil,
		"primary":        nil,
		"title":          nil,
		"execStatus":     nil,
		"startedAt":      nil,
		"attacherCount":  nil,
		"lastAccessedAt": nil,
		"programStatus": {
			"state":      nil,
			"kind":       nil,
			"progress":   nil,
			"app":        nil,
			"title":      nil,
			"msg":        nil,
			"reportedAt": nil,
		},
	},
	"sources": {
		"slug":                    nil,
		"clean":                   nil,
		"branch":                  nil,
		"headCommit":              nil,
		"error":                   nil,
		"diffBase":                nil,
		"diffFiles":               nil,
		"diffAdded":               nil,
		"diffDeleted":             nil,
		"uninitializedSubmodules": nil,
	},
	"provision": {
		"state":        nil,
		"ready":        nil,
		"error":        nil,
		"retry":        nil,
		"updatedAt":    nil,
		"run":          nil,
		"runStartedAt": nil,
		"features":     nil, // reduced by reduceFeatures
	},
}

// A feature is reported with what `discobox provision` shows of it: how it
// was provisioned, when, in which run, and why it is off. One that is neither
// ready nor off is also reported with its current step and why it failed.
var (
	settledFeature = fields{
		"state":     nil,
		"async":     nil,
		"how":       nil,
		"reason":    nil,
		"startedAt": nil,
		"endedAt":   nil,
		"run":       nil,
	}
	unsettledFeature = fields{
		"state":         nil,
		"async":         nil,
		"how":           nil,
		"reason":        nil,
		"startedAt":     nil,
		"endedAt":       nil,
		"run":           nil,
		"step":          nil,
		"stepStartedAt": nil,
		"error":         nil,
		"log":           nil,
		"progress":      nil,
	}
)

// Reduce is the report of a status. A member of the wrong type is kept as it
// is, for its reader to refuse. It fails only when status is not a JSON object.
func Reduce(status []byte) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(status, &members); err != nil {
		return nil, err
	}
	out := keep(members, reported)
	if provision, ok := out["provision"]; ok {
		out["provision"] = reduceFeatures(provision)
	}
	return json.Marshal(out)
}

func keep(members map[string]json.RawMessage, want fields) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(want))
	for name, nested := range want {
		if value, ok := members[name]; ok {
			out[name] = reduceValue(value, nested)
		}
	}
	return out
}

func reduceValue(value json.RawMessage, want fields) json.RawMessage {
	if want == nil {
		return value
	}
	var reduced any
	switch trimmed := bytes.TrimSpace(value); {
	case bytes.HasPrefix(trimmed, []byte("{")):
		var members map[string]json.RawMessage
		if json.Unmarshal(value, &members) != nil {
			return value
		}
		reduced = keep(members, want)
	case bytes.HasPrefix(trimmed, []byte("[")):
		var items []json.RawMessage
		if json.Unmarshal(value, &items) != nil {
			return value
		}
		for i := range items {
			items[i] = reduceValue(items[i], want)
		}
		reduced = items
	default:
		return value
	}
	out, err := json.Marshal(reduced)
	if err != nil {
		return value
	}
	return out
}

func reduceFeatures(provision json.RawMessage) json.RawMessage {
	var members map[string]json.RawMessage
	if json.Unmarshal(provision, &members) != nil {
		return provision
	}
	var features map[string]json.RawMessage
	if json.Unmarshal(members["features"], &features) != nil {
		return provision
	}
	for name, feature := range features {
		var status struct {
			State string `json:"state"`
		}
		want := unsettledFeature
		if json.Unmarshal(feature, &status) == nil && (status.State == "ready" || status.State == "off") {
			want = settledFeature
		}
		features[name] = reduceValue(feature, want)
	}
	reduced, err := json.Marshal(features)
	if err != nil {
		return provision
	}
	members["features"] = reduced
	out, err := json.Marshal(members)
	if err != nil {
		return provision
	}
	return out
}

// Key is equal for two reports that say the same thing. It leaves out the
// times that move while nothing else does: when the report was observed, when a
// client last used a session, and when a program last repeated its state.
// LastAccess reads the second.
func Key(report []byte) (string, error) {
	// Numbers are kept as written, and encoding an object sorts its members,
	// whose order in a status is not fixed.
	decoder := json.NewDecoder(bytes.NewReader(report))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil {
		return "", err
	}
	delete(document, "observedAt")
	sessions, _ := document["sessions"].([]any)
	for _, entry := range sessions {
		session, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		delete(session, "lastAccessedAt")
		delete(session, "attacherCount")
		if program, ok := session["programStatus"].(map[string]any); ok {
			delete(program, "reportedAt")
		}
	}
	key, err := json.Marshal(document)
	return string(key), err
}

// LastAccess is the newest client access a status or a report carries: the
// latest of its sessions' lastAccessedAt, or observedAt while a client is
// attached to one. It is zero when no client has used any. A time whose year
// is not 1 to 9999 is passed over: no reader could encode it.
func LastAccess(report []byte, observedAt time.Time) time.Time {
	// A local struct, not the generated type, which refuses a member it does
	// not declare: a newer sandbox agent may add one.
	var document struct {
		Sessions []struct {
			AttacherCount  int        `json:"attacherCount"`
			LastAccessedAt *time.Time `json:"lastAccessedAt"`
		} `json:"sessions"`
	}
	if json.Unmarshal(report, &document) != nil {
		return time.Time{}
	}
	var latest time.Time
	for _, session := range document.Sessions {
		if session.AttacherCount > 0 && observedAt.After(latest) {
			latest = observedAt
		}
		if at := session.LastAccessedAt; at != nil && at.After(latest) && at.UTC().Year() >= 1 && at.UTC().Year() <= 9999 {
			latest = *at
		}
	}
	return latest
}

// AsksForPowerDown reports whether the sandbox asks to be powered down: it is
// idle, it asked to sleep, or its primary terminal has ended.
func AsksForPowerDown(report []byte) bool {
	var document struct {
		Autostop struct {
			Idle            bool            `json:"idle"`
			Sleep           json.RawMessage `json:"sleep"`
			PrimaryExitedAt json.RawMessage `json:"primaryExitedAt"`
		} `json:"autostop"`
	}
	if json.Unmarshal(report, &document) != nil {
		return false
	}
	set := func(value json.RawMessage) bool { return len(value) > 0 && string(value) != "null" }
	return document.Autostop.Idle || set(document.Autostop.Sleep) || set(document.Autostop.PrimaryExitedAt)
}
