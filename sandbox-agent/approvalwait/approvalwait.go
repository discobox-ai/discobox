// Package approvalwait records the waits for a person's answer that are in
// flight in the sandbox: the credential and trust requests whose pending
// status the credentials relay has just carried back to a caller
// (ADR 26-12-02-054 §1).
//
// The relay records; the idle policy reads. A wait is in flight while its
// request was last answered pending within Freshness: a waiting client polls
// every couple of seconds, so a wait that ended — answered, timed out,
// killed — ages out on its own, and nothing has to tell the tracker so.
package approvalwait

import (
	"sort"
	"sync"
	"time"
)

// Freshness is how long a pending answer keeps its wait in flight.
const Freshness = time.Minute

// The kinds of request a wait is for: the protocol's two verbs that a person
// answers.
const (
	KindRequest = "request"
	KindTrust   = "trust"
)

// Wait is one request a caller in the sandbox is waiting on: its kind, as
// `discobox-access wait` names it, and its ID.
type Wait struct {
	Kind string
	ID   string
}

// Tracker holds the waits in flight. The zero value is ready; a nil Tracker
// records nothing and reports none.
type Tracker struct {
	mu      sync.Mutex
	pending map[Wait]time.Time
}

// Pending records that the request was answered pending at at.
func (t *Tracker) Pending(kind, id string, at time.Time) {
	if t == nil || id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		t.pending = map[Wait]time.Time{}
	}
	t.pending[Wait{Kind: kind, ID: id}] = at
}

// Settled forgets the request: it was answered, and nobody waits on it now.
func (t *Tracker) Settled(kind, id string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, Wait{Kind: kind, ID: id})
}

// InFlight is the waits answered pending within Freshness of now, by kind and
// then ID. Older ones are forgotten.
func (t *Tracker) InFlight(now time.Time) []Wait {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Wait
	for wait, at := range t.pending {
		if now.Sub(at) >= Freshness {
			delete(t.pending, wait)
			continue
		}
		out = append(out, wait)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID < out[j].ID
	})
	return out
}
