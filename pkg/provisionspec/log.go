package provisionspec

import "time"

// LogStream is which of a step's outputs a line of a feature's log came
// from, or the agent's own line (ADR 26-11-25-752 §1).
type LogStream string

const (
	LogStdout LogStream = "stdout"
	LogStderr LogStream = "stderr"
	// LogAgent is a line the agent wrote itself: where a run starts, where a
	// step starts and how it ended. A script cannot write one.
	LogAgent LogStream = "agent"
)

// LogRecord is one line of a feature's provisioning log, as the sandbox
// agent serves it (ADR 26-11-25-752 §4). Item is the feature. A line written
// before the agent stamped its logs has no time, run, step or stream. Text
// is the box's: a reader escapes it, and what looked like a credential in a
// URL has been replaced with REDACTED (§5).
type LogRecord struct {
	Item   string    `json:"item"`
	Time   time.Time `json:"time,omitzero"`
	Run    int       `json:"run,omitempty"`
	Step   string    `json:"step,omitempty"`
	Stream LogStream `json:"stream,omitempty"`
	Text   string    `json:"text"`
}

// MaxLogTail is the most lines the provisioning log stream sends before
// following: a tail is held in the agent's memory until it is sent. Every
// line, tail 0, is streamed instead.
const MaxLogTail = 10000

// The events of the provisioning log stream (ADR 26-11-25-752 §4): the
// document's status, first and on each change, and the log's lines.
const (
	LogEventStatus = "status"
	LogEventLine   = "line"
)
