package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"
)

// poolsLoadedMsg is the configured server's pools, for the run options' Pool
// row.
type poolsLoadedMsg struct {
	// server is the server the listing was read from; see harnessesLoadedMsg.
	server string
	pools  []Pool
	err    error
}

// loadPools reads the configured server's pools. It is read at startup, on a
// change of server, and whenever the run options are opened: pools change
// rarely, and the panel is where a stale listing would be seen.
func (m *Model) loadPools() tea.Cmd {
	server := m.configServer()
	return func() tea.Msg {
		pools, err := m.ds.Pools(m.ctx, server)
		return poolsLoadedMsg{server: server, pools: pools, err: err}
	}
}

// poolsLoaded takes a listing. A refused one leaves the row on the default
// without a word: a caller the server will not show its pools to creates on
// the default all the same, and the strip saying so on every start would be a
// complaint about something nobody asked for.
func (m *Model) poolsLoaded(msg poolsLoadedMsg) {
	if m.session.serverName(msg.server) != m.configServer() || msg.err != nil {
		return
	}
	m.pools = msg.pools
	m.opts.setPools(msg.pools)
	m.layout()
}

// The pool cards are the console's view of a pool's snapshots (ADR
// 26-11-17-316 §7): what each pool holds, builds and failed to build, and what
// one discobox was made from. Both are palette commands with no key: they are
// for somebody who knows there are pools, the way `discobox admin pool get`
// is, and the window otherwise never names one (DESIGN.md). The text is the
// data source's, written by the commands' own code.

// Their titles.
const (
	poolSnapshotsTitle = "Pool snapshots"
	startedFromTitle   = "Started from"
)

// poolCardMsg is one pool card read, with the wait card it was read behind.
type poolCardMsg struct {
	wait              *dialog
	title, titleRight string
	body              string
	err               error
}

// openPoolSnapshots reads the configured server's pools for their card.
func (m *Model) openPoolSnapshots() tea.Cmd {
	server := m.configServer()
	wait := statusDialog(poolSnapshotsTitle, "reading the pools…")
	m.dialog = wait
	ctx, ds := m.ctx, m.ds
	return func() tea.Msg {
		body, err := ds.PoolSnapshots(ctx, server)
		if err != nil {
			err = fmt.Errorf("cannot read the pools: %w", err)
		}
		return poolCardMsg{wait: wait, title: poolSnapshotsTitle, body: body, err: err}
	}
}

// openStartedFrom reads what one discobox was made from, on its own server.
func (m *Model) openStartedFrom(box Sandbox) tea.Cmd {
	name := displayName(box)
	wait := statusDialog(startedFromTitle, "reading what "+name+" started from…")
	m.dialog = wait
	ctx, ds, server, id := m.ctx, m.ds.ForServer(box.Server), box.Server, box.ID
	return func() tea.Msg {
		body, err := ds.StartedFrom(ctx, server, id)
		if err != nil {
			err = fmt.Errorf("cannot read what %s started from: %w", name, err)
		}
		return poolCardMsg{wait: wait, title: startedFromTitle, titleRight: name, body: body, err: err}
	}
}

// poolCard replaces the wait card with what was read, and only that card:
// one given up, or replaced by something else, is left as it is (REVIEW.md).
func (m *Model) poolCard(msg poolCardMsg) tea.Cmd {
	if m.dialog != msg.wait {
		return nil
	}
	if msg.err != nil {
		m.dialog = errorDialog(msg.title, msg.err.Error())
		return nil
	}
	d := m.readableDialog(msg.title, cardText(msg.body))
	d.titleRight = msg.titleRight
	m.dialog = d
	return nil
}
