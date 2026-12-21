package sandboxdiagnostic

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// MaxDocumentBytes is the largest snapshot the server takes, serialized. The
// sections' bounds add up to 62 KiB, and the rest is the envelope's.
const MaxDocumentBytes = 64 << 10

// The sections' bounds, each on the section as it is serialized
// (ADR 26-12-12-243 §3).
const (
	OperationBytes = 6 << 10
	StepsBytes     = 12 << 10
	PoolBytes      = 4 << 10
	ProviderBytes  = 8 << 10
	GuestBytes     = 32 << 10
	// GuestAnswerBytes bounds each guest answer but the journal.
	GuestAnswerBytes = 2 << 10
	// SignalBytes bounds a signal's last value.
	SignalBytes = 256
)

// Bound trims every section to its size. Text keeps its end, and the journal
// loses its oldest lines, since the last thing written is nearest the failure.
func (d *Document) Bound() {
	d.Operation.bound()
	if d.Steps != nil {
		d.Steps.bound()
	}
	if d.Pool != nil {
		d.Pool.bound()
	}
	if d.Provider != nil {
		d.Provider.bound()
	}
	if d.Guest != nil {
		d.Guest.bound()
	}
}

func (o *Operation) bound() {
	fit(o, &o.Status, OperationBytes, &o.Message, &o.Error, &o.Step, &o.ProblemType, &o.Kind, &o.Trigger)
}

func (s *Steps) bound() {
	for i := range s.Steps {
		for j := range s.Steps[i].Signals {
			signal := &s.Steps[i].Signals[j]
			for _, text := range []*string{&signal.Name, &signal.Value} {
				if kept := Tail(*text, SignalBytes); kept != *text {
					*text, s.Truncated = kept, true
				}
			}
		}
	}
	for len(s.Steps) > 0 && size(s) > StepsBytes {
		s.Steps, s.Truncated = s.Steps[1:], true
	}
	fit(s, &s.Status, StepsBytes, &s.Error)
}

func (p *Pool) bound() {
	for len(p.Pins) > 0 && size(p) > PoolBytes {
		p.Pins, p.Truncated = p.Pins[:len(p.Pins)-1], true
	}
	for len(p.AbandonedCalls) > 0 && size(p) > PoolBytes {
		p.AbandonedCalls, p.Truncated = p.AbandonedCalls[:len(p.AbandonedCalls)-1], true
	}
	fit(p, &p.Status, PoolBytes, &p.StartedReason, &p.Error, &p.Layer, &p.SandboxAgentVersion, &p.PoolAgentVersion)
}

func (p *Provider) bound() {
	fit(p, &p.Status, ProviderBytes, &p.LogTail, &p.Failure, &p.Error, &p.ExitReason, &p.State, &p.Name, &p.ID)
}

func (g *Guest) bound() {
	for _, answer := range []*string{&g.SystemState, &g.Jobs, &g.FailedUnits, &g.Error} {
		if kept := Tail(*answer, GuestAnswerBytes); kept != *answer {
			*answer, g.Truncated = kept, true
		}
	}
	if over := size(g) - GuestBytes; over > 0 {
		g.Truncated = true
		g.Journal = Tail(g.Journal, max(serialized(g.Journal)-(size(g)-GuestBytes), 0))
		// A line cut in its middle is dropped, unless it is all there is.
		if _, whole, ok := strings.Cut(g.Journal, "\n"); ok {
			g.Journal = whole
		}
	}
	fit(g, &g.Status, GuestBytes, &g.Journal)
}

// fit trims section's texts, in the order given, until it serializes to at
// most limit bytes.
func fit(section any, status *Status, limit int, texts ...*string) {
	for _, text := range texts {
		if size(section) <= limit {
			return
		}
		status.Truncated = true
		*text = Tail(*text, max(serialized(*text)-(size(section)-limit), 0))
	}
}

// Tail is the longest end of text whose serialized form is at most limit
// bytes, its quotes included, cut between characters.
func Tail(text string, limit int) string {
	if serialized(text) <= limit {
		return text
	}
	kept, start := 2, len(text)
	for start > 0 {
		r, width := utf8.DecodeLastRuneInString(text[:start])
		cost := width
		if r == utf8.RuneError || r < 0x20 || r == '"' || r == '\\' || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029' || r == 0x7f {
			cost = serialized(text[start-width:start]) - 2
		}
		if kept+cost > limit {
			break
		}
		kept, start = kept+cost, start-width
	}
	return text[start:]
}

func serialized(text string) int { return size(text) }

// size is how many bytes v serializes to. Nothing here fails to serialize.
func size(v any) int {
	encoded, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(encoded)
}
