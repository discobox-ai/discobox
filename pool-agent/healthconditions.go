package poolagent

import (
	"log/slog"
	"time"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
)

// healthTracker carries the agent's health conditions from one status report
// to the next: each condition's since is when its status last changed, and
// a change is logged once, not on every report. One reporter uses it, one
// report at a time.
type healthTracker struct {
	logger *slog.Logger
	poolID string
	last   map[string]poolhealth.Condition
}

// observe is conditions as this report carries them: a condition that names
// no since of its own takes the time its status last changed, now if it
// just did. A condition the agent could not measure carries none.
func (t *healthTracker) observe(now time.Time, conditions ...poolhealth.Condition) []poolhealth.Condition {
	if t.last == nil {
		t.last = map[string]poolhealth.Condition{}
	}
	out := make([]poolhealth.Condition, 0, len(conditions))
	for _, c := range conditions {
		previous, seen := t.last[c.Type]
		changed := !seen || previous.Status != c.Status
		if c.Since == nil && c.Status != poolhealth.StatusUnknown {
			if changed || previous.Since == nil {
				since := now.UTC()
				c.Since = &since
			} else {
				c.Since = previous.Since
			}
		}
		if changed && (seen || poolhealth.Wrong(c.Status)) {
			t.log(c)
		}
		t.last[c.Type] = c
		out = append(out, c)
	}
	return out
}

func (t *healthTracker) log(c poolhealth.Condition) {
	switch {
	case !poolhealth.Wrong(c.Status):
		t.logger.Info("pool health condition cleared", "poolID", t.poolID, "type", c.Type, "status", c.Status)
	case c.Healthy():
		t.logger.Warn("pool health condition reports the pool impaired; it still takes sandboxes", "poolID", t.poolID, "type", c.Type, "status", c.Status, "message", c.Message)
	default:
		t.logger.Warn("pool health condition holds the pool unschedulable", "poolID", t.poolID, "type", c.Type, "status", c.Status, "message", c.Message)
	}
}
