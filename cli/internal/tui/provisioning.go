package tui

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// A discobox's provisioning, as the console shows it (ADR 26-11-25-752 §8):
// under the waiting dialog while an attach waits on it, and in a view of its
// own from the box's menu, the item list and the log in both. Everything
// drawn was written by the discobox and is escaped by sandboxcreate.

const (
	// provisioningKey, in a box's menu, opens its provisioning view.
	provisioningKey = "p"
	// provisionItemKey picks whose log is shown: every item's, then each in
	// turn.
	provisionItemKey  = "i"
	provisioningTitle = "Provisioning"
	// provisionViewTail is how many lines the view reads before following:
	// the newest of every item's, or, once one is picked, of its own, read
	// again for it; provisionViewLines how many it keeps as it follows.
	provisionViewTail  = 200
	provisionViewLines = 2000
)

// provisionWaitView is what a waiting dialog shows: the busy line's report,
// and under it the rows a provisioning wait draws.
type provisionWaitView struct {
	text string
	rows []string
	pick *provisionPick
	// textWidth and rowsWidth are the widest the report and the rows have
	// been drawn in the opening workspace during this wait. viewOpening
	// centers on them, so shorter text does not move the left edge.
	textWidth, rowsWidth int
}

func (v provisionWaitView) body() string {
	if len(v.rows) == 0 {
		return v.text
	}
	return v.text + "\n\n" + strings.Join(v.rows, "\n")
}

// provisionPick is the item a waiting dialog's log shows, shared between the
// window, which cycles it, and the watch, which offers the items there are
// and draws the one picked.
type provisionPick struct {
	mu    sync.Mutex
	items []string
	item  string
}

// offer takes the items there are to pick from, and answers the one picked:
// none once the one picked is no longer among them.
func (p *provisionPick) offer(items []string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.items = items
	if !slices.Contains(items, p.item) {
		p.item = ""
	}
	return p.item
}

func (p *provisionPick) choices() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.items)
}

func (p *provisionPick) next() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.item = nextItem(p.items, p.item)
}

// nextItem is the pick after item: every item ("") is followed by the first,
// and the last by every item again.
func nextItem(items []string, item string) string {
	i := slices.Index(items, item)
	if item == "" {
		i = -1
	}
	if i+1 >= len(items) {
		return ""
	}
	return items[i+1]
}

// provisionView is a box's provisioning view: a readable card holding its
// items and the log, followed while it is up. Its stream reads the log of the
// item picked, or of every item, and is read again when the pick changes, so
// an item's tail is its own however much the others wrote after it.
type provisionView struct {
	box    Sandbox
	dialog *dialog
	ds     DataSource
	ctx    context.Context
	stop   context.CancelFunc
	// reading is the stream's, which events come from; stopReading stops
	// it, when the pick changes.
	reading     context.Context
	stopReading context.CancelFunc
	events      chan provisionEvent
	// waiting is a stream that has sent nothing yet, whose lines are
	// still to come rather than none.
	waiting bool

	status provisionspec.Status
	read   bool
	lines  []provisionspec.LogRecord
	item   string
	ended  bool
	err    error
}

// provisionEvent is one of the stream's events, or its end.
type provisionEvent struct {
	status *provisionspec.Status
	line   *provisionspec.LogRecord
	end    bool
	err    error
}

// provisionViewMsg is what the stream from sent since the last.
type provisionViewMsg struct {
	view   *provisionView
	from   chan provisionEvent
	events []provisionEvent
}

// openProvisioning opens a box's provisioning view and follows its log until
// the card is closed or replaced.
func (m *Model) openProvisioning(box Sandbox) tea.Cmd {
	ctx, stop := context.WithCancel(m.ctx)
	v := &provisionView{box: box, ds: m.ds.ForServer(box.Server), ctx: ctx, stop: stop}
	d := m.readableDialog(provisioningTitle, "reading the provisioning of "+displayName(box)+"…")
	d.titleRight = displayName(box)
	d.onCancel = func() tea.Cmd {
		stop()
		return nil
	}
	d.shortcuts = map[string]func() tea.Cmd{provisionItemKey: func() tea.Cmd {
		v.item = nextItem(sandboxcreate.ProvisionItems(v.status), v.item)
		read := m.readProvisioning(v)
		m.drawProvisioning(v, true)
		return read
	}}
	v.dialog = d
	if m.provisioning != nil {
		m.provisioning.stop()
	}
	m.provisioning = v
	m.dialog = d
	return m.readProvisioning(v)
}

// readProvisioning starts the view's stream of the log of the item picked,
// or of every item, in place of the one before, whose lines it drops.
func (m *Model) readProvisioning(v *provisionView) tea.Cmd {
	if v.stopReading != nil {
		v.stopReading()
	}
	ctx, cancel := context.WithCancel(v.ctx)
	events := make(chan provisionEvent, 64)
	v.reading, v.stopReading, v.events = ctx, cancel, events
	v.lines, v.ended, v.err, v.waiting = nil, false, nil, true
	var items []string
	if v.item != "" {
		items = []string{v.item}
	}
	send := func(event provisionEvent) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	}
	box := v.box
	stream := func() tea.Msg {
		err := v.ds.ProvisionLogs(ctx, box.ID, items, provisionViewTail, true, func(status provisionspec.Status) {
			send(provisionEvent{status: &status})
		}, func(record provisionspec.LogRecord) {
			send(provisionEvent{line: &record})
		})
		send(provisionEvent{end: true, err: err})
		return nil
	}
	return tea.Batch(listen(stream), m.nextProvisionEvents(ctx, v, events))
}

// nextProvisionEvents waits for the stream's next events, taking whatever
// else has arrived with them, so a tail of hundreds of lines is drawn once.
func (m *Model) nextProvisionEvents(ctx context.Context, v *provisionView, from chan provisionEvent) tea.Cmd {
	return listen(func() tea.Msg {
		var events []provisionEvent
		select {
		case event := <-from:
			events = append(events, event)
		case <-ctx.Done():
			return nil
		}
	drain:
		for len(events) < cap(from) {
			select {
			case event := <-from:
				events = append(events, event)
			default:
				break drain
			}
		}
		return provisionViewMsg{view: v, from: from, events: events}
	})
}

// syncProvisioning stops the provisioning view's stream once its card is
// gone: closed, replaced, or under a card that does not go back to it. A
// box done provisioning sends nothing more, so its next event, which would
// say so, may never come.
func (m *Model) syncProvisioning() {
	v := m.provisioning
	if v == nil {
		return
	}
	for d := m.dialog; d != nil; d = d.back {
		if d == v.dialog {
			return
		}
		if d.back == d {
			break
		}
	}
	v.stop()
	m.provisioning = nil
}

// provisionViewed draws what the stream sent, while the view is the card up.
func (m *Model) provisionViewed(msg provisionViewMsg) tea.Cmd {
	v := msg.view
	if m.provisioning != v || msg.from != v.events {
		// Its card went, and syncProvisioning stopped it; or it is the
		// stream of the pick before.
		return nil
	}
	v.waiting = false
	for _, event := range msg.events {
		switch {
		case event.status != nil:
			v.status, v.read = *event.status, true
		case event.line != nil:
			v.lines = append(v.lines, *event.line)
		case event.end:
			v.ended, v.err = true, event.err
		}
	}
	if extra := len(v.lines) - provisionViewLines; extra > 0 {
		v.lines = slices.Delete(v.lines, 0, extra)
	}
	m.drawProvisioning(v, false)
	if v.ended {
		return nil
	}
	return m.nextProvisionEvents(v.reading, v, v.events)
}

// drawProvisioning writes the view's card. A card read to its end stays at
// its end as lines arrive, the way a followed log does; one scrolled back
// stays where it was, unless the pick changed what it shows.
func (m *Model) drawProvisioning(v *provisionView, picked bool) {
	d := v.dialog
	atEnd := picked || d.page == 0 || d.offset >= len(d.wrapped.lines)-d.page
	d.body = v.text(time.Now())
	if atEnd {
		d.offset = math.MaxInt32
	}
}

// text is the view's body: the items, then the log of the one picked or of
// all, then how the stream ended.
func (v *provisionView) text(now time.Time) string {
	if !v.read {
		if v.ended && v.err != nil {
			return "cannot read the provisioning of " + displayName(v.box) + ": " + sandboxcreate.OneLine(v.err.Error())
		}
		return "reading the provisioning of " + displayName(v.box) + "…"
	}
	var b strings.Builder
	b.WriteString(sandboxcreate.ProvisionTable(v.status, now))
	b.WriteString("\n")
	if v.item == "" {
		b.WriteString("Log of every item")
	} else {
		fmt.Fprintf(&b, "Log of %s", sandboxcreate.OneLine(v.item))
	}
	if len(v.status.Features) > 0 {
		fmt.Fprintf(&b, " (%s picks an item)", provisionItemKey)
	}
	b.WriteString("\n")
	shown := 0
	for _, record := range v.lines {
		if v.item != "" && record.Item != v.item {
			continue
		}
		at := "        "
		if !record.Time.IsZero() {
			at = record.Time.Local().Format(time.TimeOnly)
		}
		fmt.Fprintf(&b, "%s %s\n", at, sandboxcreate.ProvisionLogText(record, v.item == ""))
		shown++
	}
	switch {
	case shown == 0 && v.waiting:
		b.WriteString("reading…\n")
	case shown == 0:
		b.WriteString("nothing written\n")
	}
	if v.ended && v.err != nil {
		// A box that cannot serve its log has given what it last reported
		// above, and a stream cut stops following: this says why.
		fmt.Fprintf(&b, "\nnot following the log: %s\n", sandboxcreate.OneLine(v.err.Error()))
	}
	return strings.TrimSuffix(b.String(), "\n")
}
