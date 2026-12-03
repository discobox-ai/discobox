package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"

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
			return strings.Contains(v, "download: EOF") && strings.Contains(v, "no log: discobox sbx_1 is not running")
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

// An item picked keeps the tail it was read with, however many lines the
// other items wrote after it, and the view keeps no more than its most
// however many items the discobox names.
func TestProvisioningViewKeepsEachItemsTail(t *testing.T) {
	t.Parallel()
	m := &Model{st: newStyles(true), width: 120, height: 40}
	features := map[string]provisionspec.FeatureStatus{}
	var events []provisionEvent
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	line := func(name string, j int) provisionEvent {
		record := provisionspec.LogRecord{Item: name, Time: at.Add(time.Duration(len(events)) * time.Millisecond), Text: fmt.Sprintf("%s line %d", name, j)}
		return provisionEvent{line: &record}
	}
	for i := range 20 {
		name := fmt.Sprintf("item%02d", i)
		features[name] = provisionspec.FeatureStatus{State: provisionspec.StateReady}
		for j := range provisionViewTail {
			events = append(events, line(name, j))
		}
	}
	status := provisionspec.Status{Features: features}
	events = append([]provisionEvent{{status: &status}}, events...)
	v := &provisionView{box: Sandbox{ID: "sbx_1"}, ctx: context.Background(), stop: func() {}, dialog: textDialog(provisioningTitle, "")}
	m.provisioning, m.dialog = v, v.dialog
	m.provisionViewed(provisionViewMsg{view: v, events: events})
	// One loud item writes more than the view keeps of everyone's.
	var loud []provisionEvent
	for j := range provisionViewLines + provisionViewTail*20 {
		loud = append(loud, line("loud", j))
	}
	v.ended = true
	m.provisionViewed(provisionViewMsg{view: v, events: loud})
	v.item = "item00"
	if text := v.text(at); !strings.Contains(text, "item00 line 0") || !strings.Contains(text, fmt.Sprintf("item00 line %d", provisionViewTail-1)) {
		t.Fatalf("item00's tail was dropped:\n%s", text[:min(len(text), 2000)])
	}
	if want := provisionViewTail*21 + provisionViewLines; len(v.lines) != want {
		t.Fatalf("kept %d lines, want %d", len(v.lines), want)
	}

	// However many items there are, no more than the most is kept.
	var many []provisionspec.LogRecord
	for i := range provisionViewMost/provisionViewTail + 10 {
		for j := range provisionViewTail {
			many = append(many, provisionspec.LogRecord{Item: fmt.Sprintf("many%d", i), Text: fmt.Sprint(j)})
		}
	}
	total, newest := len(many), many[len(many)-1]
	if kept := keepProvisionLines(many); len(kept) != provisionViewMost || kept[len(kept)-1] != newest {
		t.Fatalf("kept %d of %d lines, want the newest %d", len(kept), total, provisionViewMost)
	}
}
