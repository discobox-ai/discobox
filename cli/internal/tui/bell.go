package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/discobox-ai/discobox/cli/internal/attention"
)

// The bell: the console telling its person that a discobox it is not showing
// has started waiting on them (ADR 26-12-02-939 §4).
//
// The box on screen has its band, which is the notification. Every other box
// has only its `!` in a list that may not be in view, so a request filed
// there rings the terminal's bell, and the terminal turns that into whatever
// its person asked it to: a dock bounce, an urgent hint, a mark on the tab.
//
// What is new is the rule `discobox notify` keeps (package attention): a
// request ID or a refusal the console has never seen on that box. A harness
// change rings nothing; it is an offer, and nothing
// stops while it waits.

// attentionRead is one of the reads a band is raised from.
type attentionRead int

const (
	attentionListing attentionRead = 1 << iota
	attentionRequests
	attentionRefusals

	// attentionBaseline is every read landed at least once. Before that the
	// console only looks: a window opening on a box that is already waiting
	// draws its `!` and its band, and ringing for what the first frame
	// already shows is noise.
	attentionBaseline = attentionListing | attentionRequests | attentionRefusals
)

// bellSequence is the terminal bell (BEL).
const bellSequence = "\a"

// ringForAttention looks at what every listed discobox is waiting on now that
// read has landed, and rings the bell once when something is new on a box the
// workspace is not showing.
//
// It goes over the listed boxes rather than every request the inbox read,
// because a refusal is shown on a box through its harness, which only the
// listing says. Nothing seen is forgotten while the window is open (package
// attention), so a read that comes back short — a server that missed a beat
// of the inbox, or dropped out of the listing — rings nothing when the next
// read has what it had.
func (m *Model) ringForAttention(read attentionRead) tea.Cmd {
	m.attentionReads |= read
	shown, showing := attention.Box{}, m.inPanes()
	if showing {
		shown = m.attentionBox(m.currentBox())
	}
	ring := false
	for _, box := range m.list.all {
		if box.ID == "" {
			continue
		}
		key := m.attentionBox(box)
		var approvals, refusals []string
		for _, req := range m.pendingFor(box) {
			approvals = append(approvals, req.ID)
		}
		for _, rejection := range m.rejectionsFor(box) {
			refusals = append(refusals, rejection.occurrence())
		}
		fresh := len(m.attention.Observe(key, attention.Approval, approvals)) > 0
		fresh = len(m.attention.Observe(key, attention.Refusal, refusals)) > 0 || fresh
		if fresh && (!showing || key != shown) {
			ring = true
		}
	}
	if !ring || m.attentionReads != attentionBaseline {
		return nil
	}
	return tea.Raw(bellSequence)
}

// attentionBox is a discobox as the rule names it: its server and its ID.
func (m *Model) attentionBox(box Sandbox) attention.Box {
	return attention.Box{Server: m.session.serverName(box.Server), ID: box.ID}
}
