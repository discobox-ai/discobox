package tui

import (
	"errors"
	"testing"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// summaryOf is a box as a summary listing serves it: no ports or program
// text, which only its detail carries.
func summaryOf(s Sandbox) Sandbox {
	s.Summary = true
	s.Ports = nil
	s.Agent.Msg, s.Agent.Title = "", ""
	return s
}

// summarySource lists every box as a summary and reads each one's detail
// with its program saying "msg of <id>". A summary row's warning names a
// terminal by its id, as one with no sessions to read can only do; the
// detail names the primary terminal.
func summarySource() *fakeSource {
	var listed []Sandbox
	detailed := map[string]Sandbox{}
	for _, s := range testSandboxes() {
		summary := summaryOf(s)
		summary.Message = "out of memory: killed node in terminal t1"
		listed = append(listed, summary)
		s.Agent.Msg = "msg of " + s.ID
		s.Message = "out of memory: killed node in the primary terminal"
		s.Ports = []Port{{Number: 8080, Protocol: "http"}}
		detailed[s.ID] = s
	}
	ds := newFakeSource(listed...)
	ds.detailed = detailed
	// A one-server window names its server, as a real one does: its rows
	// carry no server, and the window's own keys name the primary.
	ds.session.PrimaryServer = "local"
	return ds
}

// A move of the cursor onto a summary row reads that box's detail then,
// once, and puts it on the row; a move back to a row already read reads
// nothing (ADR 26-12-07-683 §2).
func TestTheFocusIsReadInDetailWhenItMoves(t *testing.T) {
	t.Parallel()
	ds := summarySource()
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	first := m.list.current()
	if first == nil {
		t.Fatal("no row under the cursor")
	}
	if reads := ds.detailReads(); reads[first.ID] != 1 {
		t.Fatalf("detail reads = %v, want %s read once", reads, first.ID)
	}
	if first.Summary || first.Agent.Msg != "msg of "+first.ID || len(first.Ports) != 1 || first.Message != "out of memory: killed node in the primary terminal" {
		t.Fatalf("focused row = %+v, want its detail", *first)
	}

	send(t, m, keyPress("down"))
	second := m.list.current()
	if second == nil || second.ID == first.ID {
		t.Fatal("the cursor did not move")
	}
	send(t, m, keyPress("up"))
	reads := ds.detailReads()
	if reads[second.ID] != 1 || reads[first.ID] != 1 {
		t.Fatalf("detail reads = %v, want one each", reads)
	}
	for _, s := range m.list.all {
		if s.ID != first.ID && s.ID != second.ID && !s.Summary {
			t.Fatalf("%s was read without being focused", s.ID)
		}
	}
}

// A read that lands after the focus has moved on is dropped: the row it
// was for is no longer the one being read.
func TestADetailReadForAFocusSinceLeftIsDropped(t *testing.T) {
	t.Parallel()
	ds := summarySource()
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	var other Sandbox
	for _, s := range m.list.all {
		if s.ID != m.list.current().ID {
			other = s
			break
		}
	}
	send(t, m, detailLoadedMsg{ref: boxRef{other.Server, other.ID}, box: Sandbox{ID: other.ID, Agent: programstatus.Status{Msg: "late"}}, found: true})
	if got := m.boxByRef(m.boxRef(other)); !got.Summary || got.Agent.Msg != "" {
		t.Fatalf("row = %+v, want it left as listed", got)
	}
}

// A detail read that fails leaves the row as listed, still drawn.
func TestAFailedDetailReadKeepsTheRow(t *testing.T) {
	t.Parallel()
	ds := summarySource()
	ds.detailErr = errors.New("unavailable")
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	if s := m.list.current(); s == nil || !s.Summary || len(m.list.all) != len(testSandboxes()) {
		t.Fatalf("rows = %d, current = %+v, want every row as listed", len(m.list.all), s)
	}
}
