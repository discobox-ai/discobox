package tui

import (
	"context"
	"errors"
	"slices"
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

// A listing asked for before the cursor moved reads the box the cursor left,
// and lands with the new focus as a summary row over the detail its own read
// gave it: the new focus is read again, so it does not go without its detail
// until the next beat. A listing for the focus itself reads nothing more.
func TestAListingForAFocusSinceLeftHasTheFocusReadAgain(t *testing.T) {
	t.Parallel()
	ds := summarySource()
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	left := m.listFocus()
	send(t, m, keyPress("down"))
	now := m.list.current()
	if now == nil || now.ID == left.ID || now.Summary {
		t.Fatalf("focus = %+v, want another box, read in detail", now)
	}
	listing, err := ds.List(context.Background(), left)
	if err != nil {
		t.Fatal(err)
	}
	send(t, m, listLoadedMsg{listing: listing, focus: left})
	if reads := ds.detailReads(); reads[now.ID] != 2 {
		t.Fatalf("detail reads = %v, want %s read again", reads, now.ID)
	}
	if got := m.list.current(); got == nil || got.ID != now.ID || got.Summary || got.Agent.Msg != "msg of "+now.ID {
		t.Fatalf("focus = %+v, want its detail back", got)
	}

	send(t, m, listLoadedMsg{listing: listing, focus: m.listFocus()})
	if reads := ds.detailReads(); reads[now.ID] != 2 {
		t.Fatalf("detail reads = %v, want none for a listing that read the focus", reads)
	}
}

// A cursor run through the list holds one detail read at a time: each move
// cancels the read still out for the row it left, and a read that answers
// after a later one was asked for is not put on any row.
func TestAMoveCancelsTheDetailReadStillOut(t *testing.T) {
	t.Parallel()
	ds := summarySource()
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	_, first := m.Update(keyPress("down"))
	passed := m.listFocus()
	_, second := m.Update(keyPress("up"))
	landed := m.listFocus()
	if passed.ID == "" || landed.ID == "" || passed.ID == landed.ID {
		t.Fatalf("focus went %v then %v, want two boxes", passed, landed)
	}
	drain(t, m, first, 0)
	drain(t, m, second, 0)
	ds.mu.Lock()
	cancelled := slices.Clone(ds.cancelledDetails)
	ds.mu.Unlock()
	if !slices.Equal(cancelled, []string{passed.ID}) {
		t.Fatalf("cancelled reads = %v, want the read for %s alone", cancelled, passed.ID)
	}
	if got := m.boxByRef(m.boxRef(Sandbox{Server: passed.Server, ID: passed.ID})); !got.Summary {
		t.Fatalf("%s = %+v, want it left as listed", passed.ID, got)
	}
	if got := m.list.current(); got == nil || got.ID != landed.ID || got.Summary {
		t.Fatalf("focus = %+v, want %s in detail", got, landed.ID)
	}
}
