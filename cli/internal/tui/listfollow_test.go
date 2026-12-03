package tui

import (
	"testing"
)

// The data source saying the listing moved is read at once rather than on
// the next beat, and every read names the box under the cursor, which the
// data source reads afresh (ADR 26-12-03-793).
func TestAListingChangeIsReadAtOnceWithTheFocus(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(testSandboxes()...)
	ds.changed = make(chan struct{}, 1)
	m := newTestModel(t, ds)
	read := len(ds.listFocuses())

	listener, ok := asListener(run(t, m.awaitListingChange()))
	if !ok {
		t.Fatal("awaitListingChange is not a listener")
	}
	ds.changed <- struct{}{}
	send(t, m, run(t, listener.run))

	focuses := ds.listFocuses()
	if len(focuses) != read+1 {
		t.Fatalf("List was called %d times after the change, want once", len(focuses)-read)
	}
	current := m.list.current()
	if current == nil {
		t.Fatal("no row under the cursor")
	}
	if got := focuses[len(focuses)-1]; got.ID != current.ID {
		t.Fatalf("List focus = %+v, want the row under the cursor %q", got, current.ID)
	}
}

// A data source with nothing to say waits on the beat.
func TestNoListingChangeWithoutOne(t *testing.T) {
	t.Parallel()
	m := newTestModel(t, newFakeSource(testSandboxes()...))
	if cmd := m.awaitListingChange(); cmd != nil {
		t.Fatal("a data source with no changes to tell was waited on")
	}
}
