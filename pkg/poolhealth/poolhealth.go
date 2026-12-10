// Package poolhealth is the typed health a pool's agent reports of its own
// host on every status report (ADR 26-11-26-003): one condition per thing it
// checks, each with its own status and message.
//
// The agent judges each condition and derives the pool's schedulable flag
// from them; the server never derives it. The server reads them only as
// typed signals: to repair a host that failed (ADR 26-12-01-798 §5), and to
// tell a create on a ready pool that takes no sandboxes why. Both sides live
// in different modules, so the shape belongs to neither.
package poolhealth

import (
	"strings"
	"time"
)

// The condition types an agent reports.
const (
	// TypeDisk is the free space on the disk its project's data is on. A
	// nearly full disk holds the pool: it is healthy, and takes no new
	// sandbox until space is freed.
	TypeDisk = "disk"
	// TypeHost is whether its host can write its own disk. One that cannot
	// has failed, and is repaired.
	TypeHost = "host"
	// TypeGitCache is whether its Git cache keeps its refs packed. One that
	// keeps failing to is impaired: every source pulled from that remote
	// slows as its loose refs pile up, but the pool still takes sandboxes.
	TypeGitCache = "gitCache"
)

// The statuses a condition takes.
const (
	StatusOK = "ok"
	// StatusUnknown is a condition the agent could not measure. It does not
	// keep the pool from scheduling.
	StatusUnknown = "unknown"
	// StatusLow is a disk under its threshold.
	StatusLow = "low"
	// StatusFailed is a host that cannot write.
	StatusFailed = "failed"
	// StatusImpaired is a part of the pool working worse than it should, as
	// a Git cache that keeps failing to pack does. It does not keep the pool
	// from scheduling: it is reported for a person to see and act on.
	StatusImpaired = "impaired"
)

// MaxMessage bounds a condition's message on the wire.
const MaxMessage = 1000

// Condition is one thing a pool's agent checked, as of one status report.
type Condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	// Message says what is wrong, in words for a person: set on a condition
	// that is not ok.
	Message string `json:"message,omitempty"`
	// Since is when the condition entered its status, as the agent saw it.
	Since *time.Time `json:"since,omitempty"`
}

// Healthy is a condition that does not keep the pool from taking sandboxes:
// ok, not measured, or impaired.
func (c Condition) Healthy() bool { return HealthyStatus(c.Status) }

// HealthyStatus is whether a condition of status leaves the pool free to take
// sandboxes. A reader holding only the status (a client of the API) asks
// this, so every side answers alike, a status added later included.
func HealthyStatus(status string) bool {
	return status == StatusOK || status == StatusUnknown || status == StatusImpaired
}

// Wrong is whether a condition of status says something is wrong, whether or
// not it keeps the pool from taking sandboxes: any status but ok and unknown.
func Wrong(status string) bool {
	return status != StatusOK && status != StatusUnknown
}

// Text is what a condition says for itself: its message, or, with none,
// its type and status.
func Text(conditionType, status, message string) string {
	if message != "" {
		return message
	}
	return conditionType + " is " + status
}

// Find is the condition of type t, and false when there is none.
func Find(conditions []Condition, t string) (Condition, bool) {
	for _, c := range conditions {
		if c.Type == t {
			return c, true
		}
	}
	return Condition{}, false
}

// Unhealthy is the conditions that keep the pool from taking sandboxes, in
// the order reported.
func Unhealthy(conditions []Condition) []Condition {
	var out []Condition
	for _, c := range conditions {
		if !c.Healthy() {
			out = append(out, c)
		}
	}
	return out
}

// Messages is the messages of conditions, joined for one line: what a
// create refused by them is told.
func Messages(conditions []Condition) string {
	messages := make([]string, 0, len(conditions))
	for _, c := range conditions {
		messages = append(messages, Text(c.Type, c.Status, c.Message))
	}
	return strings.Join(messages, "; ")
}
