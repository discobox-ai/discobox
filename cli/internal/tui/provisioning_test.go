package tui

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// The waiting dialog draws a provisioning wait's rows under its report,
// offers the key that picks whose log they show once there is a choice, and
// the key moves the pick the watch reads.
func TestWaitingDialogDrawsTheProvisioningRows(t *testing.T) {
	t.Parallel()
	m := &Model{st: newStyles(true), width: 80, height: 24}
	m.dialog = m.waitDialog("Opening nimble_swan", "attaching")
	m.waiting("provisioning node")
	pick := &provisionPick{}
	m.provisionWait.pick = pick
	pick.offer([]string{"core", "node"})

	feed := narration{gen: m.busyGen, ch: make(chan narrationLine, 1)}
	m.narrated(narrationMsg{source: feed, drawRows: true, rows: []string{"  node  provisioning  install", "    node | added 3 packages"}})
	if want := "provisioning node\n\n  node  provisioning  install\n    node | added 3 packages"; m.dialog.body != want {
		t.Fatalf("body = %q, want %q", m.dialog.body, want)
	}
	if len(m.dialog.keys) == 0 || m.dialog.keys[0].text != provisionItemKey+" picks the log" {
		t.Fatalf("the pick is not offered: %+v", m.dialog.keys)
	}
	for _, want := range []string{"core", "node", ""} {
		m.dialog.update(keyPress(provisionItemKey))
		if got := pick.offer([]string{"core", "node"}); got != want {
			t.Fatalf("picked %q, want %q", got, want)
		}
	}
	// A new report keeps the rows; the wait's end takes them down.
	m.waiting("provisioning node / install")
	if !strings.Contains(m.dialog.body, "added 3 packages") {
		t.Fatalf("the report dropped the rows: %q", m.dialog.body)
	}
	m.update(provisioningDoneMsg{sandboxID: "sbx_1"})
	if len(m.provisionWait.rows) != 0 {
		t.Fatalf("rows outlived the wait: %q", m.provisionWait.rows)
	}
}

// A pick that is no longer among the items goes back to every item.
func TestProvisionPickForgetsAGoneItem(t *testing.T) {
	t.Parallel()
	pick := &provisionPick{}
	pick.offer([]string{"core", "node"})
	pick.next()
	if got := pick.offer([]string{"node"}); got != "" {
		t.Fatalf("picked %q after core went", got)
	}
}

// The box menu's provisioning view lists the items and the log, follows it,
// picks an item's, and stops reading when it is closed.
func TestProvisioningViewFollowsTheLog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := newFakeSource(testSandboxes()...)
		started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		ds.provisionStatus = provisionspec.Status{State: provisionspec.StateReady, Ready: true, Features: map[string]provisionspec.FeatureStatus{
			"core": {State: provisionspec.StateReady, How: provisionspec.HowInstalled, StartedAt: started, EndedAt: started.Add(41 * time.Second)},
			"node": {State: provisionspec.StateFailed, Async: true, Error: "exit status 1", StartedAt: started},
		}}
		ds.provisionLog = []provisionspec.LogRecord{
			{Item: "core", Time: started, Stream: provisionspec.LogStdout, Text: "core says hello"},
			{Item: "node", Time: started.Add(time.Second), Stream: provisionspec.LogStderr, Text: "npm ERR! \x1b[31mnope"},
		}
		ds.provisionFollow = make(chan provisionspec.LogRecord)
		d, m, _ := openWorkspace(t, ds, "enter")

		d.leader(boxMenuKey)
		d.key(provisioningKey)
		view := func() string { return m.View().Content }
		d.wait("the items and the log", func() bool {
			v := view()
			return strings.Contains(v, "41s") && strings.Contains(v, "exit status 1") && strings.Contains(v, "node | npm ERR! \\x1b[31mnope")
		})
		if strings.Contains(view(), "\x1b[31mnope") {
			t.Fatal("a raw escape from the box reached the screen")
		}

		ds.provisionFollow <- provisionspec.LogRecord{Item: "core", Time: started.Add(2 * time.Second), Stream: provisionspec.LogAgent, Step: "install", Text: "applied"}
		d.wait("the followed line", func() bool { return strings.Contains(view(), "core | -- install: applied") })

		d.key(provisionItemKey)
		d.wait("core's log alone", func() bool {
			v := view()
			return strings.Contains(v, "Log of core") && strings.Contains(v, "core says hello") && !strings.Contains(v, "npm ERR!")
		})

		d.key("esc")
		if m.dialog != nil {
			t.Fatalf("the view is still up: %q", m.dialog.title)
		}
	})
}

// A discobox that cannot serve its log shows what it last reported, and
// says why there are no lines; with nothing reported, why there is nothing.
func TestProvisioningViewSaysWhyThereIsNoLog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := newFakeSource(testSandboxes()...)
		ds.provisionErr = errors.New("discobox sbx_1 is not running")
		d, m, _ := openWorkspace(t, ds, "enter")
		d.leader(boxMenuKey)
		d.key(provisioningKey)
		d.wait("the refusal", func() bool { return strings.Contains(m.View().Content, "cannot read the provisioning") })

		d.key("esc")
		ds.provisionStatus = provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{
			"go": {State: provisionspec.StateFailed, Async: true, Error: "download: EOF"},
		}}
		d.leader(boxMenuKey)
		d.key(provisioningKey)
		d.wait("the recorded items and why there is no log", func() bool {
			v := m.View().Content
			return strings.Contains(v, "download: EOF") && strings.Contains(v, "not following the log: discobox sbx_1 is not running")
		})
	})
}

// A card that replaces the view stops its stream, though the box says
// nothing more that would end it.
func TestProvisioningViewStopsWhenReplaced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := newFakeSource(testSandboxes()...)
		ds.provisionStatus = provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{"core": {State: provisionspec.StateReady}}}
		ds.provisionFollow = make(chan provisionspec.LogRecord)
		d, m, _ := openWorkspace(t, ds, "enter")
		d.leader(boxMenuKey)
		d.key(provisioningKey)
		v := m.provisioning
		if v == nil {
			t.Fatal("no view")
		}
		d.wait("the items", func() bool { return strings.Contains(m.View().Content, "core") })
		m.dialog = textDialog("Something else", "…")
		d.dispatch(tea.WindowSizeMsg{Width: 120, Height: 40})
		if m.provisioning != nil || v.ctx.Err() == nil {
			t.Fatal("the stream outlived its card")
		}
	})
}

// The opening workspace draws the rows under what it waits on, as many as
// fit.
func TestOpeningWorkspaceDrawsTheProvisioningRows(t *testing.T) {
	t.Parallel()
	m := &Model{st: newStyles(true), width: 80, height: 24, busy: "provisioning node…"}
	m.provisionWait.rows = []string{"  node  provisioning  install", "    node | added 3 packages"}
	frame := m.viewOpening(60, 12)
	for _, want := range m.provisionWait.rows {
		if !strings.Contains(frame, strings.TrimSpace(want)) {
			t.Fatalf("frame lacks %q:\n%s", want, frame)
		}
	}
	if lines := strings.Split(m.viewOpening(60, 8), "\n"); len(lines) != 8 {
		t.Fatalf("a short frame is %d rows, want 8", len(lines))
	}
}

// While one wait is on, the block and the status line keep their left edges
// as their text gets shorter. A wider row moves them, a narrower window caps
// them, and the next wait starts over.
func TestOpeningWorkspaceKeepsItsLeftEdge(t *testing.T) {
	t.Parallel()
	m := &Model{st: newStyles(true), width: 80, height: 24}
	// edges draws the frame and returns the columns the status line and the
	// first row start at.
	edges := func(width int, status, row string) (int, int) {
		t.Helper()
		m.waiting(status)
		feed := narration{gen: m.busyGen, ch: make(chan narrationLine, 1)}
		m.narrated(narrationMsg{source: feed, drawRows: true, rows: []string{row}})
		at := func(text string) int {
			for _, line := range strings.Split(ansi.Strip(m.viewOpening(width, 12)), "\n") {
				if before, _, ok := strings.Cut(line, text); ok {
					return ansi.StringWidth(before)
				}
			}
			t.Fatalf("no %q in the frame", text)
			return 0
		}
		return at(status), at(row)
	}
	// waiting ends the status line with an ellipsis, one column more.
	text := func(r string, width int) string {
		if r == "s" {
			width--
		}
		return strings.Repeat(r, width)
	}
	check := func(when string, gotStatus, gotRow, wantStatus, wantRow int) {
		t.Helper()
		if gotStatus != wantStatus || gotRow != wantRow {
			t.Errorf("%s: status line at column %d and block at %d, want %d and %d", when, gotStatus, gotRow, wantStatus, wantRow)
		}
	}

	// 60 columns leave 58 inside the border, which is column 0.
	status, row := edges(60, text("s", 30), text("r", 40))
	check("first draw", status, row, 15, 10)
	status, row = edges(60, text("s", 10), text("r", 12))
	check("shorter text", status, row, 15, 10)
	status, row = edges(60, text("s", 40), text("r", 50))
	check("wider text", status, row, 10, 5)
	status, row = edges(60, text("s", 10), text("r", 12))
	check("shorter text after wider", status, row, 10, 5)
	status, row = edges(32, text("s", 10), text("r", 12))
	check("narrower window", status, row, 1, 1)

	m.endNarration()
	status, row = edges(60, text("s", 30), text("r", 40))
	check("next wait", status, row, 15, 10)
}

// An item picked is read again for its own tail, however many lines the
// others wrote after it; every item's read keeps the newest of them all.
func TestProvisioningViewReadsThePickedItemsTail(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := newFakeSource(testSandboxes()...)
		at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		ds.provisionStatus = provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{
			"loud":  {State: provisionspec.StateReady},
			"quiet": {State: provisionspec.StateReady},
		}}
		ds.provisionLog = []provisionspec.LogRecord{{Item: "quiet", Time: at, Text: "quiet says hello"}}
		for j := range provisionViewTail * 3 {
			ds.provisionLog = append(ds.provisionLog, provisionspec.LogRecord{Item: "loud", Time: at.Add(time.Duration(j+1) * time.Millisecond), Text: fmt.Sprintf("loud line %d", j)})
		}
		ds.provisionFollow = make(chan provisionspec.LogRecord)
		d, m, _ := openWorkspace(t, ds, "enter")
		d.leader(boxMenuKey)
		d.key(provisioningKey)
		v := m.provisioning
		d.wait("every item's tail", func() bool { return len(v.lines) == provisionViewTail })
		if slices.ContainsFunc(v.lines, func(r provisionspec.LogRecord) bool { return r.Item == "quiet" }) {
			t.Fatal("every item's tail holds quiet's line, which loud wrote past")
		}

		d.key(provisionItemKey) // loud
		d.key(provisionItemKey) // quiet
		d.wait("quiet's own tail", func() bool {
			return strings.Contains(m.View().Content, "Log of quiet") && len(v.lines) == 1 && v.lines[0].Text == "quiet says hello"
		})
		ds.mu.Lock()
		reads := slices.Clone(ds.provisionReads)
		ds.mu.Unlock()
		want := []provisionRead{{tail: provisionViewTail}, {items: []string{"loud"}, tail: provisionViewTail}, {items: []string{"quiet"}, tail: provisionViewTail}}
		if !reflect.DeepEqual(reads, want) {
			t.Fatalf("reads %+v, want %+v", reads, want)
		}
		ds.provisionFollow <- provisionspec.LogRecord{Item: "quiet", Time: at.Add(time.Hour), Text: "quiet again"}
		d.wait("quiet's followed line", func() bool { return strings.Contains(m.View().Content, "quiet again") })
	})
}

// A follow cut before the card closes says so under the lines it read.
func TestProvisioningViewSaysTheFollowWasCut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := newFakeSource(testSandboxes()...)
		ds.provisionStatus = provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{"core": {State: provisionspec.StateProvisioning}}}
		ds.provisionLog = []provisionspec.LogRecord{{Item: "core", Text: "core says hello"}}
		ds.provisionFollow = make(chan provisionspec.LogRecord)
		d, m, _ := openWorkspace(t, ds, "enter")
		d.leader(boxMenuKey)
		d.key(provisioningKey)
		d.wait("the line", func() bool { return strings.Contains(m.View().Content, "core says hello") })
		close(ds.provisionFollow)
		v := m.provisioning
		d.wait("the cut", func() bool {
			text := v.text(time.Now())
			return strings.Contains(text, "core says hello") && strings.Contains(text, "not following the log: read the provisioning log: the stream ended")
		})
	})
}

// A pick's stream that has sent nothing yet is read, not empty.
func TestProvisioningViewSaysItIsReading(t *testing.T) {
	t.Parallel()
	v := &provisionView{box: Sandbox{ID: "sbx_1"}, read: true, item: "core", waiting: true,
		status: provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{"core": {State: provisionspec.StateReady}}}}
	if text := v.text(time.Now()); !strings.Contains(text, "reading…") || strings.Contains(text, "nothing written") {
		t.Fatalf("waiting view:\n%s", text)
	}
	v.waiting = false
	if text := v.text(time.Now()); !strings.Contains(text, "nothing written") {
		t.Fatalf("read view:\n%s", text)
	}
}
