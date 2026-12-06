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
	// provisionViewTail is how many of each item's lines the view reads
	// before following, and keeps of each item however many others wrote
	// after it, so the item picked still has its own tail;
	// provisionViewLines how many more it keeps, the newest of any item's;
	// and provisionViewMost how many it keeps in all, however many items
	// the discobox names.
	provisionViewTail  = 200
	provisionViewLines = 2000
	provisionViewMost  = 20000
)

// provisionWaitView is what a waiting dialog shows: the busy line's report,
// and under it the rows a provisioning wait draws.
type provisionWaitView struct {
	text string
	rows []string
	pick *provisionPick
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
// items and the log, followed while it is up.
type provisionView struct {
	box    Sandbox
	dialog *dialog
	ctx    context.Context
	stop   context.CancelFunc
	events chan provisionEvent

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

// provisionViewMsg is what the stream sent since the last.
type provisionViewMsg struct {
	view   *provisionView
	events []provisionEvent
}

// openProvisioning opens a box's provisioning view and follows its log until
// the card is closed or replaced.
func (m *Model) openProvisioning(box Sandbox) tea.Cmd {
	ctx, stop := context.WithCancel(m.ctx)
	v := &provisionView{box: box, ctx: ctx, stop: stop, events: make(chan provisionEvent, 64)}
	d := m.readableDialog(provisioningTitle, "reading the provisioning of "+displayName(box)+"…")
	d.titleRight = displayName(box)
	d.onCancel = func() tea.Cmd {
		stop()
		return nil
	}
	d.shortcuts = map[string]func() tea.Cmd{provisionItemKey: func() tea.Cmd {
		v.item = nextItem(sandboxcreate.ProvisionItems(v.status), v.item)
		m.drawProvisioning(v, true)
		return nil
	}}
	v.dialog = d
	if m.provisioning != nil {
		m.provisioning.stop()
	}
	m.provisioning = v
	m.dialog = d
	ds := m.ds.ForServer(box.Server)
	send := func(event provisionEvent) {
		select {
		case v.events <- event:
		case <-ctx.Done():
		}
	}
	stream := func() tea.Msg {
		err := ds.ProvisionLogs(ctx, box.ID, provisionViewTail, true, func(status provisionspec.Status) {
			send(provisionEvent{status: &status})
		}, func(record provisionspec.LogRecord) {
			send(provisionEvent{line: &record})
		})
		send(provisionEvent{end: true, err: err})
		return nil
	}
	return tea.Batch(listen(stream), m.nextProvisionEvents(v))
}

// nextProvisionEvents waits for the stream's next events, taking whatever
// else has arrived with them, so a tail of hundreds of lines is drawn once.
func (m *Model) nextProvisionEvents(v *provisionView) tea.Cmd {
	return listen(func() tea.Msg {
		var events []provisionEvent
		select {
		case event := <-v.events:
			events = append(events, event)
		case <-v.ctx.Done():
			return nil
		}
	drain:
		for len(events) < cap(v.events) {
			select {
			case event := <-v.events:
				events = append(events, event)
			default:
				break drain
			}
		}
		return provisionViewMsg{view: v, events: events}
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
	if m.provisioning != v {
		// Its card went, and syncProvisioning stopped it.
		return nil
	}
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
	v.lines = keepProvisionLines(v.lines)
	m.drawProvisioning(v, false)
	if v.ended {
		return nil
	}
	return m.nextProvisionEvents(v)
}

// keepProvisionLines is what the view keeps of lines, in their order: the
// newest provisionViewTail of each item's, and the newest provisionViewLines
// of the rest, no more than provisionViewMost in all.
func keepProvisionLines(lines []provisionspec.LogRecord) []provisionspec.LogRecord {
	if len(lines) <= provisionViewLines {
		return lines
	}
	keep := make([]bool, len(lines))
	tails := map[string]int{}
	rest, kept := provisionViewLines, 0
	for i := len(lines) - 1; i >= 0 && kept < provisionViewMost; i-- {
		switch item := lines[i].Item; {
		case tails[item] < provisionViewTail:
			tails[item]++
		case rest > 0:
			rest--
		default:
			continue
		}
		keep[i] = true
		kept++
	}
	kept = 0
	for i, line := range lines {
		if keep[i] {
			lines[kept] = line
			kept++
		}
	}
	clear(lines[kept:])
	return lines[:kept]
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
	if shown == 0 {
		b.WriteString("nothing written\n")
	}
	if v.ended && v.err != nil {
		// A box that cannot serve its log has given what it last reported
		// above, and this says why there are no lines under it.
		fmt.Fprintf(&b, "\nno log: %s\n", sandboxcreate.OneLine(v.err.Error()))
	}
	return strings.TrimSuffix(b.String(), "\n")
}
