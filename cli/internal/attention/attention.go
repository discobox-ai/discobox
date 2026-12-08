// Package attention is the one rule for when a discobox has started waiting on
// a person (ADR 26-12-02-939 §1), shared by `discobox notify` and the console's
// bell so the two announce the same things.
//
// A discobox has a set of occurrences of each kind: the approval requests it
// filed that are pending, and the refused credentials shown on it. Each is
// named as the console's band dismissals already name it, and the event
// stream carries those names (ADR 26-12-02-358 §1). An occurrence is new when
// the consumer has never seen it on that box.
//
// Nothing is forgotten while the box exists, and nothing has to be: a name is
// one occurrence's alone. A request ID is never reused, and a refusal cleared
// and recorded again has a new first-seen. So a read that comes back without
// a box's occurrences (its server did not answer, or the poll was cut short)
// cannot make them new again when the next read has them.
//
// A harness change is not a kind here: it is an offer that stops nothing, so
// neither consumer announces it.
package attention

import "time"

// Kind is what a discobox waits on a person for.
type Kind string

const (
	// Approval is a pending approval request the discobox filed, of any kind
	// the inbox lists, named by its request ID.
	Approval Kind = "approval"
	// Refusal is a credential an upstream refused, shown on the discobox,
	// named by RefusalName.
	Refusal Kind = "refusal"
)

// RefusalName names one refusal: the credential, the host that refused it, and
// when it was first seen. A refusal seen again keeps its name; one cleared and
// recorded again has a new first-seen, and so a new name.
func RefusalName(secretID, host string, firstSeen time.Time) string {
	return secretID + "\x00" + host + "\x00" + firstSeen.UTC().Format(time.RFC3339Nano)
}

// Box is one discobox: its server, since IDs are unique only within one, and
// its ID.
type Box struct {
	Server string
	ID     string
}

// Seen is every occurrence a consumer has seen on each discobox. The zero
// value is ready.
type Seen struct {
	seen map[Box]map[Kind]map[string]bool
}

// Observe records what box has of kind now and returns the names among them
// never seen on it before, in the order given.
func (s *Seen) Observe(box Box, kind Kind, names []string) []string {
	var fresh []string
	for _, name := range names {
		if s.seen[box][kind][name] {
			continue
		}
		if s.seen == nil {
			s.seen = map[Box]map[Kind]map[string]bool{}
		}
		if s.seen[box] == nil {
			s.seen[box] = map[Kind]map[string]bool{}
		}
		if s.seen[box][kind] == nil {
			s.seen[box][kind] = map[string]bool{}
		}
		s.seen[box][kind][name] = true
		fresh = append(fresh, name)
	}
	return fresh
}

// Forget drops everything seen on a discobox, as when it is deleted.
func (s *Seen) Forget(box Box) {
	delete(s.seen, box)
}
