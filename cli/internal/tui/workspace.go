package tui

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxservices"
	"github.com/discobox-ai/discobox/termpane"
)

// The workspace screen is the discobox as the server has it, not as this
// window remembers it. Opening it attaches to the primary terminal and to
// every other live TTY session the discobox has; while it is open, a poll of
// the exec listing keeps the tabs following the server, so a shell started
// from another window appears here on its own. Detaching leaves the workspace:
// every stream is closed at once, and every session keeps running.
//
// Which side a session is drawn on is the server's own answer rather than a
// layout this window remembers: a declared service goes at the head of the
// left column and a harness terminal on the left beside the primary, while
// everything else is a shell and goes on the right. See terminalExec.
//
// The poll is a poll rather than a subscription because the control plane has
// no exec event stream yet — exec state lives on the sandbox and is proxied
// through — and it only has to notice *new* sessions: the attach streams
// themselves already deliver every exit. The seam (DataSource.Execs) is a
// snapshot so that a stream, when one exists, replaces the tick loop and
// nothing else.

// workspacePollEvery is how often the exec listing is re-read while the
// workspace is open. It only has to catch sessions started elsewhere, so it is
// paced like a refresh rather than a keystroke.
const workspacePollEvery = 2 * time.Second

// workspacePollTimeout bounds one listing of the workspace poll. Each listing
// is read one at a time (execsPoll, servicesPoll), so a request that never
// ends would end that listing with it; this is what turns that request into a
// failed listing and the poll into one that carries on.
const workspacePollTimeout = 15 * time.Second

// workspaceExecsMsg is one answer from the exec listing: the first one opens
// the workspace's terminals, and every one after reconciles the tabs.
type workspaceExecsMsg struct {
	gen   int
	execs []Exec
	err   error
}

// workspaceTermMsg carries one connected workspace session back to the model:
// the primary, an existing session's attach, or a terminal or shell the leader
// asked for — which arrives with focus.
type workspaceTermMsg struct {
	gen  int
	exec Exec
	term Terminal
	err  error
	// asked is what the leader asked for, empty for a session the poll opened
	// on its own. A create that failed carries no session record to say what
	// it would have been, so this is what such a failure is reported as.
	asked Interaction
	focus bool
}

// workspaceTickMsg asks for the next poll of the exec and service listings.
type workspaceTickMsg struct{ gen int }

// workspaceServicesMsg is one answer from the service listing.
type workspaceServicesMsg struct {
	gen      int
	services []Service
	err      error
}

// serviceTermMsg carries one opened service pane back to the model: the
// service it is for, and the stream it draws — an attach to its running
// process, or the card describing why there is none.
type serviceTermMsg struct {
	gen     int
	service Service
	order   int
	term    Terminal
	err     error
}

// workspaceForwardMsg carries the port forward the workspace opened with, or
// the reason there is none.
type workspaceForwardMsg struct {
	gen     int
	forward Forward
	err     error
}

// workspaceForwardChangedMsg is the forward saying its bindings differ. It
// carries only which forward: the header redraws from the forward itself.
type workspaceForwardChangedMsg struct{ forward Forward }

// workspace is one discobox's workspace: what a window holds for it while it
// is open, and all of what has to survive for it to come back as it was left
// when it is switched away from in the tree (parkWorkspace). Model embeds the
// live one; the parked ones are kept whole beside it (Model.parked).
//
// What is not here is the live screen's alone and goes with the generation
// that ran it — the opens in flight, the polls, the audit.
type workspace struct {
	// paneBox is the discobox the workspace is showing. Every pane on it is
	// that one, and so is everything the leader's keys act on.
	paneBox Sandbox

	terminals column
	shells    column
	// onShells is which of the two columns has the keys.
	onShells bool
	// maximized is whether one column has the whole window instead of the two
	// sharing it. Which column that is follows the focus — onShells — so there
	// is one visible box and it is always the one the keys go to. See
	// toggleMaximized.
	maximized bool
	// ending is the exec ids this window has asked the server to kill, so the
	// poll running behind the kill does not open the pane straight back up.
	// Entries live for the workspace: exec ids are not reused, so keeping one
	// costs nothing. See endPane.
	ending map[string]bool
	// desktop is what the box's service listing said of its desktop, which
	// the desktop link is drawn from (desktopField).
	desktop desktopAccess
	// forward holds the workspace's port forward: the local ports standing in
	// for what the discobox is serving, which the header draws as arrows. It
	// lives as long as the attach, parked or not, and closes with the
	// workspace's streams. See workspace.go.
	forward Forward
	// pushHeld is the commit each source's automatic push failed on, keyed by
	// slug, for as long as the workspace is open. A source is not pushed again
	// while its branch still names the commit that was refused; see push.go.
	pushHeld map[string]string
	// pushGen is the generation the workspace's push loop runs under: the one
	// it was opened in. It outlives the screen's own generation, because a
	// parked workspace is still attached and so still pushes, and its loop
	// carries on unbroken when it is shown again (pushLoop).
	pushGen int
	// toolShown is the tool with the whole window, or nil when the workspace
	// is on screen. A tool's pane lives in the shells column, after the
	// shells, whether or not it is showing: put away, it is a tab there like
	// any other, still attached and still running. See tools.go.
	toolShown *pane
	// fileTree is what the files panel shows of this box: its root, what
	// has been read and what is open. See files.go.
	fileTree fileTree
}

// attached is every pane the workspace holds, either column.
func (w *workspace) attached() []*pane {
	return append(append([]*pane{}, w.terminals.panes...), w.shells.panes...)
}

// closeStreams lets go of everything the workspace holds — its panes'
// streams and its port forward. Every session keeps running: this closes a
// window onto them.
func (w *workspace) closeStreams() {
	w.terminals.closeAll()
	// The tools go with the shells they sit after, and like every other
	// session they keep running; the next attach picks them back up off the
	// listing.
	w.shells.closeAll()
	if w.forward != nil {
		// The local ports go with the attach that opened them. A forward left
		// running behind a closed workspace is a listener nothing in the
		// window accounts for.
		_ = w.forward.Close()
		w.forward = nil
	}
}

// openFromList opens a terminal screen from the list, on the discobox under
// the cursor. It replaces whatever was open: this is a different discobox, or
// the same one started over, and either way what was on screen was about
// something else.
func (m *Model) openFromList(act Interaction, sandbox Sandbox) tea.Cmd {
	// The workspace on screen is parked rather than closed, so the tree can
	// switch back to it without attaching again. See tree.go.
	m.parkWorkspace()
	if ws := m.parked[m.boxRef(sandbox)]; ws != nil {
		cmd := m.unparkWorkspace(ws)
		if act == InteractShell {
			cmd = tea.Batch(cmd, m.newShell())
		}
		return cmd
	}
	m.paneBox = sandbox
	// The workspace is the screen either way; asking for a shell opens it
	// with a fresh one, focused.
	return m.openWorkspace(sandbox, act == InteractShell)
}

// openWorkspace attaches to a discobox's workspace: list what is running,
// then open the primary and a tab for every live session the listing reports.
// The poll starts alongside and follows the server for as long as the screen
// is up.
func (m *Model) openWorkspace(sandbox Sandbox, freshShell bool) tea.Cmd {
	m.paneBox = sandbox
	// Nothing else can still have the window. The prompt can start a discobox
	// and be on the harnesses screen by the time it is created, which is the
	// one way the two ever meet.
	m.harnessesOpen = false
	m.busy = "attach…"
	if m.attach == nil {
		m.showOpening()
	}
	m.connecting = map[string]bool{}
	m.ending = map[string]bool{}
	// Nothing is held against a workspace that is only now opening: a refusal
	// belongs to the session it happened in, and the first thing this one does
	// is try again. See push.go.
	m.pushHeld = map[string]string{}
	gen := m.wsGen
	m.pushGen = gen
	if sandbox.AwaitsDelivery {
		return m.deliverSource(gen, sandbox, freshShell)
	}
	return m.attachWorkspace(gen, sandbox, freshShell)
}

// showOpening makes the workspace of paneBox the screen, tree and all, while
// it is on its way up: the attach waiting, or a create that has the discobox
// still delivering its source (watchCreate). Its frame says what the wait is
// for (viewOpening), and the keys are the leader's until a pane arrives.
func (m *Model) showOpening() {
	m.wsOpening = true
	m.listFront, m.treeExpanded = false, false
	m.closePages()
	m.focus = focusPane
	m.prompt.Blur()
}

// attachWorkspace starts everything an open workspace runs: the listings, the
// attach they lead to, the port forward, and the automatic push.
func (m *Model) attachWorkspace(gen int, sandbox Sandbox, freshShell bool) tea.Cmd {
	// The attach waits for the discobox to become attachable, which behind a
	// cold image pull is minutes (ADR 0039). Say what it is waiting for while
	// it does; the watch reports nothing for a discobox that is already up, so
	// attaching to a running one still shows only "attach…" (ADR 0060).
	cmds := []tea.Cmd{m.listExecs(gen), m.listServices(gen), m.workspaceTick(gen), m.startForward(gen), m.watchProvisioning(sandbox), m.autoPush(m.boxRef(sandbox), gen)}
	if freshShell {
		cmds = append(cmds, m.newShell())
	}
	return tea.Batch(cmds...)
}

// sourceDeliveredMsg is the delivery a workspace ran before attaching, done.
type sourceDeliveredMsg struct {
	gen        int
	sandbox    Sandbox
	freshShell bool
	err        error
}

// deliverSource hands a discobox the source it is still waiting for, and only
// then attaches (ADR 26-09-24-005). Its create stopped after it parked and before the
// push was reported, so attaching alone would wait on a push nobody is making.
//
// Before the attach, not beside it: the attach wait gives up after a stall
// budget, and nothing it watches moves while this client pushes.
//
// It outlives a workspace left while it runs, on purpose. A push cut off
// part way leaves nothing better than one that finishes, and the discobox is
// still owed it; opening the workspace again joins the delivery still running
// rather than starting a second beside it (deliverBeforeAttach), and takes its
// answer, failure included.
func (m *Model) deliverSource(gen int, sandbox Sandbox, freshShell bool) tea.Cmd {
	feed, next := m.narrate()
	ctx, ds := m.ctx, m.ds.ForServer(sandbox.Server)
	deliver := func() tea.Msg {
		defer feed.close()
		err := ds.DeliverSource(ctx, sandbox.ID, feed.report, feed.credentials())
		return sourceDeliveredMsg{gen: gen, sandbox: sandbox, freshShell: freshShell, err: err}
	}
	return tea.Batch(deliver, next)
}

// sourceDelivered attaches once the source is in, or closes the workspace the
// way a primary that never came up closes it.
func (m *Model) sourceDelivered(msg sourceDeliveredMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		return nil
	}
	if msg.err != nil {
		m.endNarration()
		m.busy = ""
		m.closeWorkspace()
		if m.attach != nil {
			return m.exit(fmt.Errorf("%s: %w", InteractAttach, msg.err))
		}
		m.layout()
		return tea.Batch(m.refresh(), m.report(true, "%s: %v", InteractAttach, msg.err))
	}
	return m.attachWorkspace(msg.gen, msg.sandbox, msg.freshShell)
}

// startForward opens the workspace's port forward. It is opened with the
// workspace rather than on a key: the header already lists what the discobox is
// serving, and a port you can see and cannot open is the gap this closes — so
// the reachable form of that list is what the screen shows from the moment it
// is up.
func (m *Model) startForward(gen int) tea.Cmd {
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		forward, err := ds.Forward(ctx, id)
		return workspaceForwardMsg{gen: gen, forward: forward, err: err}
	}
}

// workspaceForward takes ownership of the forward, or reports why there is
// none. A workspace that was left while it was opening closes it here: nothing
// else holds it, and the local ports it bound are this window's.
func (m *Model) workspaceForward(msg workspaceForwardMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		if msg.forward != nil {
			_ = msg.forward.Close()
		}
		return nil
	}
	if msg.err != nil {
		// The terminals are the screen; the ports are what rides on its
		// header. Losing them is worth saying once and is not worth closing
		// anything over.
		return status("ports are not being forwarded: %v", msg.err)
	}
	if msg.forward == nil {
		return nil
	}
	m.forward = msg.forward
	return m.forwardEvents(msg.forward)
}

// forwardEvents waits for the next change to what is bound. Like the panes'
// connection events it re-arms itself, and like them it stops when the window's
// context ends or the channel closes. It is the forward's wait rather than the
// screen's: one runs for each forward as long as it is open, parked or on
// screen (forwardChanged).
func (m *Model) forwardEvents(forward Forward) tea.Cmd {
	ctx := m.ctx
	return listen(func() tea.Msg {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-forward.Events():
			if !ok {
				return nil
			}
			return workspaceForwardChangedMsg{forward: forward}
		}
	})
}

// forwardChanged re-arms the wait of a forward the window still holds, on
// screen or parked. Nothing else needs doing: the header reads the forward
// itself, and this message is its redraw. A forward the window no longer
// holds has been closed, and its wait ends here.
func (m *Model) forwardChanged(msg workspaceForwardChangedMsg) tea.Cmd {
	if m.forward == msg.forward {
		return m.forwardEvents(msg.forward)
	}
	for _, ws := range m.parked {
		if ws.forward == msg.forward {
			return m.forwardEvents(msg.forward)
		}
	}
	return nil
}

// forwardedPorts is what the header draws its arrows from: the sandbox port a
// local one stands in for. Empty while nothing is forwarded, which is also what
// every screen but the workspace sees.
func (m *Model) forwardedPorts() map[portKey]int {
	if m.forward == nil {
		return nil
	}
	bindings := m.forward.Bindings()
	if len(bindings) == 0 {
		return nil
	}
	forwarded := make(map[portKey]int, len(bindings))
	for _, binding := range bindings {
		forwarded[binding.key()] = binding.Local
	}
	return forwarded
}

// listServices asks the server what the discobox's repository declares.
//
// It is a second poll beside the exec listing, which the tabs were otherwise
// drawn from alone. That listing only knows about services that are running —
// a service is an exec, and one that never started or that failed at boot has
// no exec to report — so a tab strip drawn from it alone is silent about
// exactly the service you need to hear about.
func (m *Model) listServices(gen int) tea.Cmd {
	if !m.servicesPoll.start(m.now()) {
		return nil
	}
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, workspacePollTimeout)
		defer cancel()
		services, err := ds.Services(ctx, id)
		return workspaceServicesMsg{gen: gen, services: services, err: err}
	}
}

// listExecs asks the server what is running in the workspace's discobox.
func (m *Model) listExecs(gen int) tea.Cmd {
	if !m.execsPoll.start(m.now()) {
		return nil
	}
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, workspacePollTimeout)
		defer cancel()
		execs, err := ds.Execs(ctx, id)
		return workspaceExecsMsg{gen: gen, execs: execs, err: err}
	}
}

// workspaceTick schedules the next poll. The generation is the loop's own
// off-switch: detaching bumps it, and a tick from a workspace that is gone is
// dropped rather than answered.
func (m *Model) workspaceTick(gen int) tea.Cmd {
	return tick(workspacePollEvery, func(time.Time) tea.Msg {
		return workspaceTickMsg{gen: gen}
	})
}

// workspaceExecs reconciles the tabs against one answer from the listing:
// every live TTY session that is not the primary and not already on screen is
// opened as a tab. Nothing is ever closed here — the attach streams deliver
// their own exits, and a held pane is a local artifact the listing knows
// nothing about — so each transition has exactly one writer.
//
// A listing that failed is not reported. The workspace is opened on a sandbox
// that may still be provisioning, where the listing is answered "not yet" and
// only the attach waits for the sandbox to become reachable (ADR 0039) — so
// the listing's error would be noise the user cannot act on, and the poll
// retries it seconds later. The attach is the reporter: it waits, and if it
// fails the workspace closes saying why.
func (m *Model) workspaceExecs(msg workspaceExecsMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		return nil
	}
	m.execsPoll.landed()
	var cmds []tea.Cmd
	first := m.primary() == nil && !m.connecting[ExecPrimary]
	if first {
		// The primary is opened from the first answer whatever it says: a
		// workspace is above all a view onto that session, and the sandbox
		// resolves — and revives — it under the virtual id.
		m.connecting[ExecPrimary] = true
	}

	var open []Exec
	newShells := 0
	if msg.err == nil {
		for _, exec := range msg.execs {
			// The primary's working directory is the box's source, which is
			// where the files panel is rooted.
			if exec.Primary {
				cmds = append(cmds, m.filesRooted(exec.Workdir))
			}
			// Services come from their own listing, not this one: a service
			// that is not running has no exec here at all, and it is exactly
			// the one whose absence has to be visible. See workspaceServices.
			// A pull request's files changed are drawn by the issue tab
			// that started them (pullreview.go), never as a tab here.
			if !exec.Live || !exec.Tty || exec.Primary || exec.ID == "" || serviceExec(exec) || exec.FilesChanged {
				continue
			}
			if m.paneByExec(exec.ID) != nil {
				continue
			}
			// Above the tool branch, because a tool is killed the same way a
			// shell is and the listing is the same poll behind either one.
			if m.ending[exec.ID] {
				continue
			}
			if toolExec(exec) {
				// A tool is picked up so that a diff left running by a window
				// that has since exited is the same diff when you ask for it
				// again — put away, as a tab after the shells, because
				// attaching to a discobox should show you the discobox.
				if !m.toolOpening[exec.Tool] && m.toolPane(exec.Tool) == nil {
					cmds = append(cmds, m.openToolExec(msg.gen, exec))
					// It lands in the shells column, so it splits the window
					// the way a shell would.
					newShells++
				}
				continue
			}
			if m.connecting[exec.ID] {
				continue
			}
			open = append(open, exec)
			if !terminalExec(exec) {
				newShells++
			}
		}
		sort.SliceStable(open, func(i, j int) bool { return execBefore(open[i], open[j]) })
	}

	// Sized for the box they will be drawn in, counting the shells and tools
	// about to arrive as well as the ones already here: the full window when
	// there is one box, the halves when there are two. Only the right column
	// decides that — another terminal is a tab in the box the primary already
	// has. See columns.
	term, shells := m.columns(newShells + m.shells.len())
	if first {
		cmds = append(cmds, m.openExec(msg.gen, Exec{ID: ExecPrimary, Primary: true}, term))
	}
	for _, exec := range open {
		m.connecting[exec.ID] = true
		width := shells
		if terminalExec(exec) {
			width = term
		}
		cmds = append(cmds, m.openExec(msg.gen, exec, width))
	}
	return tea.Batch(cmds...)
}

// workspaceServices reconciles the service tabs against one answer from the
// service listing.
//
// Unlike the exec listing this one both opens and closes: a service is a
// declaration, and the listing is the whole truth about it, so a pane whose
// service has stopped, been fixed, or been deleted from the repository has
// nothing left to draw. Each service therefore has exactly one writer — this —
// and the pane follows the service rather than any one run of it.
//
// A failed listing is not reported, for the reason the exec listing's is not:
// a workspace can be opened on a sandbox that is still coming up, where this is
// answered "not yet" and the poll retries seconds later.
func (m *Model) workspaceServices(msg workspaceServicesMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		return nil
	}
	m.servicesPoll.landed()
	if msg.err != nil {
		return nil
	}
	declared := make(map[string]bool, len(msg.services))
	var cmds []tea.Cmd
	m.desktop = desktopAccess{listed: true}
	for i, service := range msg.services {
		declared[service.ID] = true
		if service.ID == sandboxservices.DesktopID {
			m.desktop.token = service.AccessToken
		}
		paneID := servicePaneID(service.ID)
		existing := m.paneByExec(paneID)
		if !service.paneWorthy() {
			// Stopped on purpose: the tab goes, because its absence is the
			// right thing to say and a pane to dismiss would not be.
			if existing != nil {
				m.closeTab(existing)
			}
			continue
		}
		if m.connecting[paneID] {
			continue
		}
		if existing != nil {
			if existing.serviceRun == service.runKey() {
				continue
			}
			// The run moved on under it — restarted, stopped, fixed — so what
			// it is drawing is not what the server is reporting.
			m.closeTab(existing)
		}
		m.connecting[paneID] = true
		cmds = append(cmds, m.openService(msg.gen, service, i))
	}
	// A declaration deleted from the repository takes its tab with it.
	for _, p := range append(m.terminals.all(), m.shells.all()...) {
		if p.service != "" && !declared[p.service] {
			m.closeTab(p)
		}
	}
	return tea.Batch(cmds...)
}

// openService connects one service's pane: its running process when it has
// one, and otherwise the card saying why it does not, with whatever its last
// run printed under it.
func (m *Model) openService(gen int, service Service, order int) tea.Cmd {
	term, _ := m.columns(m.shells.len())
	cols, rows := m.paneCells(term)
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		// The transcript is read for both kinds of pane, and read first.
		//
		// A plain exec has no screen to repaint from, so attaching to a running
		// service starts at "now": without this the pane sits empty until the
		// service next says something, which for a server that has finished
		// booting is a long time. It is read before the attach rather than
		// after, so the seam between the two can only lose a moment of output
		// rather than repeat one — a repeated chunk reads as the service having
		// done something twice, which is worse than a gap.
		logs, err := ds.ServiceLogs(ctx, id, service.ID)
		if err != nil {
			// Not fatal to the pane: a live one still has its stream, and a
			// card without the transcript still says what happened, which is
			// more than an absent tab does.
			logs = nil
		}
		history := tailHistory(logs)
		if service.live() && service.ExecID != "" {
			stream, err := ds.OpenExec(ctx, id, service.ExecID, cols, rows)
			if err != nil {
				return serviceTermMsg{gen: gen, service: service, order: order, err: err}
			}
			return serviceTermMsg{
				gen: gen, service: service, order: order,
				term: &historyTerminal{history: history, Terminal: stream},
			}
		}
		// A service that is not running has no stream, so the pane is handed
		// the one thing there is to say about it. Its output is part of that:
		// after a crash the output is the reason, and a reason you have to go
		// and ask for is one you find out about later than you needed to.
		return serviceTermMsg{gen: gen, service: service, order: order, term: newTextTerminal(service.card(history))}
	}
}

// serviceTermOpened starts drawing one service, or drops it and lets the poll
// try again. A service that cannot be opened is not worth reporting on the
// status line: the poll is on a two-second cadence and would say it again and
// again about a sandbox that is simply still coming up.
func (m *Model) serviceTermOpened(msg serviceTermMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		if msg.term != nil {
			_ = msg.term.Close()
		}
		return nil
	}
	paneID := servicePaneID(msg.service.ID)
	delete(m.connecting, paneID)
	if msg.err != nil || msg.term == nil {
		return nil
	}
	if existing := m.paneByExec(paneID); existing != nil {
		_ = msg.term.Close()
		return nil
	}
	m.nextPaneID++
	p := &pane{
		id:     m.nextPaneID,
		term:   termpane.New(m.paneOptions(true)...),
		stream: msg.term,
		// A service is never typed at, so its pane is read-only whether it is
		// drawing a live process or a card.
		action:       InteractService,
		sandbox:      m.paneBox,
		execID:       paneID,
		title:        msg.service.displayName() + msg.service.tabMark(),
		service:      msg.service.ID,
		serviceName:  msg.service.displayName(),
		serviceOrder: msg.order,
		serviceRun:   msg.service.runKey(),
	}
	if !msg.service.live() {
		p.status = msg.service.paneStatus()
	}
	// A service never takes the keys on arrival. Nobody asked for it — it
	// appeared because the discobox is running it — and it is read-only, so
	// focus there is focus nowhere. The pane being worked in stays the pane
	// being worked in, by pointer rather than by index: the arrival may have
	// shifted it along the strip.
	working := m.terminals.visible()
	m.terminals.insert(p, Exec{
		ID: paneID, Service: msg.service.ID, ServiceName: msg.service.Name, ServiceOrder: msg.order,
	}, m.column() == &m.terminals)
	if working != nil {
		if i := m.terminals.index(working); i >= 0 {
			m.terminals.active = i
		}
	}
	if m.inPanes() {
		// The first pane to arrive may be a service — the primary is still
		// launching its harness, which takes seconds — and a window drawing a
		// pane with the keys still in the prompt takes them nowhere.
		m.focus = focusPane
		m.prompt.Blur()
		m.layout()
	}
	return tea.Batch(
		fromPane(p.id, p.term.Attach(msg.term)),
		fromPane(p.id, m.paneEvents(msg.term)),
	)
}

// terminalExec reports whether a session belongs on the workspace's left: the
// primary, another of the discobox's harness terminals, or one of its declared
// services. Everything else is a shell and goes on the right — everything, that
// is, that is on the strip at all: a tool session is neither, and is taken out
// before this is asked. See toolExec.
//
// It is the server's own record that answers, not a layout this window keeps:
// a terminal is created in harness mode and carries the harness it runs, a
// service carries the service it runs, so reopening the workspace draws the
// same two columns anyone else's window would.
func terminalExec(exec Exec) bool {
	// A service is drawn on the left too, ahead of the terminals: it is the
	// discobox running your own work, which belongs beside the harness working
	// on it rather than among the shells you opened by hand.
	return exec.Primary || exec.Harness != "" || serviceExec(exec)
}

// serviceExec reports whether a session is one of the discobox's declared
// services, and so whether its pane is read-only and its lifecycle keys apply.
func serviceExec(exec Exec) bool { return exec.Service != "" }

// openExec connects one workspace terminal. The pane is sized before it is
// opened: the size is what the far end is told, and a terminal that starts at
// the wrong size draws itself wrong before anything can correct it.
func (m *Model) openExec(gen int, exec Exec, width int) tea.Cmd {
	cols, rows := m.paneCells(width)
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		term, err := ds.OpenExec(ctx, id, exec.ID, cols, rows)
		return workspaceTermMsg{gen: gen, exec: exec, term: term, err: err}
	}
}

// newShell creates a fresh shell in the discobox and opens it as a focused
// tab. The tab is keyed by the exec id the server hands back, which is what
// keeps the poll from opening a second pane onto it when the listing catches
// up.
func (m *Model) newShell() tea.Cmd {
	m.busy = "shell…"
	gen := m.wsGen
	_, shells := m.columns(m.shells.len() + 1)
	cols, rows := m.paneCells(shells)
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		exec, term, err := ds.NewShell(ctx, id, cols, rows)
		return workspaceTermMsg{gen: gen, exec: exec, term: term, err: err, asked: InteractShell, focus: true}
	}
}

// newTerminal opens another of the discobox's own terminals — the same harness
// the primary runs — as a focused tab beside it. It is the left column's
// counterpart of newShell, and like it the tab is keyed by the exec id the
// server hands back, which is what keeps the poll from opening a second pane
// onto the same session.
//
// The left box does not change width for it: another terminal is a tab in the
// box the primary already has, not a third column.
func (m *Model) newTerminal() tea.Cmd {
	m.busy = "terminal…"
	gen := m.wsGen
	term, _ := m.columns(m.shells.len())
	cols, rows := m.paneCells(term)
	ctx, ds, id := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	return func() tea.Msg {
		exec, term, err := ds.NewTerminal(ctx, id, cols, rows)
		return workspaceTermMsg{gen: gen, exec: exec, term: term, err: err, asked: InteractTerminal, focus: true}
	}
}

// workspaceTermOpened starts drawing one connected workspace session, or
// reports why there is none. A failed terminal or shell degrades to a report —
// the workspace is still a workspace without it, and the poll retries while
// the listing still says it is live — but a failed primary closes the screen:
// a workspace without its primary terminal is not one.
func (m *Model) workspaceTermOpened(msg workspaceTermMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		// From a workspace that has since been left; its stream must not leak.
		if msg.term != nil {
			_ = msg.term.Close()
		}
		return nil
	}
	// A connected session is the end of the wait this screen narrates: the
	// discobox agent accepts the attach only once the terminal is launched and
	// installed, so there is nothing left to say about getting here.
	m.endNarration()
	m.busy = ""
	delete(m.connecting, msg.exec.ID)
	primary := msg.exec.ID == ExecPrimary
	if primary {
		m.wsOpening = false
	}
	terminal := primary || terminalExec(msg.exec) || msg.asked == InteractTerminal

	// What this pane is, in the words the list uses: the primary is the
	// attach, another harness session is a terminal, and everything else is a
	// shell. A create that failed carries no session record, so there what was
	// asked for is what is reported.
	action := InteractShell
	switch {
	case primary:
		action = InteractAttach
	case serviceExec(msg.exec):
		action = InteractService
	case msg.asked != "":
		action = msg.asked
	case terminal:
		action = InteractTerminal
	}

	if msg.err != nil {
		if primary {
			box := m.paneBox
			m.closeWorkspace()
			if m.attach != nil {
				// The window was opened to be this attach and the attach never
				// came up, so it ends the way the command would have: with the
				// failure, and nothing on screen behind it.
				return m.exit(fmt.Errorf("%s: %w", action, msg.err))
			}
			// The attach error is the transport's account and cannot say the
			// box failed on an image its pool cannot get. A listing read after
			// the failure can, so the offer asks for one of its own.
			m.layout()
			return tea.Batch(m.refresh(), m.checkImageOffer(box), m.report(true, "%s: %v", action, msg.err))
		}
		// Re-fit what did open: a primary sized for a split whose tabs never
		// arrived should take the width back.
		m.layout()
		return m.report(true, "%s: %v", action, msg.err)
	}

	if primary {
		m.recordPaletteVisit(m.paneBox)
	}
	if !primary {
		if existing := m.paneByExec(msg.exec.ID); existing != nil {
			// The poll and a leader key race onto the same session; the tab
			// that arrived first is the tab.
			_ = msg.term.Close()
			if msg.focus {
				m.focusPane(existing)
			}
			return nil
		}
	}

	m.nextPaneID++
	// A service runs on pipes, so its pane draws and is navigated but is never
	// typed at: there is no stdin at the far end to reach (ADR 0070 §7).
	service := serviceExec(msg.exec)
	// The primary is attached under the virtual id, which carries no session
	// record to name it by: until its harness titles its own terminal it is
	// what it is, the attach.
	title := ""
	if !primary {
		title = execTitle(msg.exec)
	}
	p := &pane{
		id:      m.nextPaneID,
		stream:  msg.term,
		action:  action,
		sandbox: m.paneBox,
		execID:  msg.exec.ID,
		title:   title,
		primary: primary,
		service: msg.exec.Service,
	}
	opts := m.paneOptions(service)
	if primary {
		// The primary is the box's agent, whose status the window speaks
		// for while this box is the one it is on (programstatus.go).
		opts = append(opts,
			termpane.WithOSC(programstatus.Code, p.observeProgramStatus),
			termpane.WithOSC(133, p.observePrompt),
		)
	}
	p.term = termpane.New(opts...)

	col := &m.shells
	if terminal {
		col = &m.terminals
	}
	at := col.insert(p, msg.exec, m.column() == col)
	if primary {
		// The workspace lands on the primary: it is the session the screen is
		// a view onto, and the one whose ending ends it. A tab that arrived
		// while it was still launching — a service, a terminal opened
		// elsewhere — must not be left holding the keys. It sets the index
		// only, so a shell explicitly asked for still keeps them.
		col.active = at
	}
	if msg.focus {
		m.onShells = col == &m.shells
		col.active = at
	}
	// Focus moves to the screen only once there is a screen: a tab that lands
	// before the primary keeps emulating off-screen until it does.
	if m.inPanes() {
		m.focus = focusPane
		m.prompt.Blur()
	}
	m.layout()
	return tea.Batch(
		fromPane(p.id, p.term.Attach(msg.term)),
		fromPane(p.id, m.paneEvents(msg.term)),
	)
}

// execBefore orders tabs: by when their sessions were created, oldest first,
// with the id as the tie-break so the order is stable whatever the listing's.
//
// Services are the exception, and sort ahead of everything else in their
// column. The left side is [services, terminals]: the services are the
// discobox's own standing furniture — the same ones in the same order every
// time the workspace opens — while the terminals are what you add to it, so
// putting them first is what lets a terminal keep the number it had. Grouping
// beats strict age here because the two kinds are used differently and are
// numbered differently: the digits count along the terminals and shells, and
// the leader's S chord counts along the services. See column.tabKey.
func execBefore(a, b Exec) bool {
	if serviceExec(a) != serviceExec(b) {
		return serviceExec(a)
	}
	// Tools go after everything else in the shells column for the same
	// reason, the other way round: a tool is put there to be out of the way
	// of the shells, and a shell opened later must not land beyond it.
	if toolExec(a) != toolExec(b) {
		return toolExec(b)
	}
	// Two services are ordered as the repository declares them, not by when
	// their processes happened to start: that is what the numeric filename
	// prefix is for, it is the order `discobox admin service ls` shows, and
	// it holds still across a restart, which a start time does not. It is also
	// what S1 and S2 mean, so it had better not move under them.
	if serviceExec(a) && a.ServiceOrder != b.ServiceOrder {
		return a.ServiceOrder < b.ServiceOrder
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.ID < b.ID
}

// paneByExec finds the pane drawing the given session on either side of the
// workspace, held panes included.
func (m *Model) paneByExec(execID string) *pane {
	if p := m.terminals.byExec(execID); p != nil {
		return p
	}
	return m.shells.byExec(execID)
}

// closeTab takes one pane off the screen: its stream is closed and it leaves
// its column. It is how a held pane is dismissed and how an errored one is
// dropped, and it kills nothing by itself: a session whose tab is closed here
// is still running.
//
// endPane is the one caller that ends a running session, and it does so in two
// parts — this, and the kill it sends after it. Everywhere else, closing a tab
// is closing a view.
func (m *Model) closeTab(p *pane) {
	col, i := m.paneColumn(p)
	if col == nil {
		return
	}
	col.close(i)
	if m.dialog != nil && m.dialog.over == p {
		// The question was about this tab. See dialog.over.
		m.dialog = nil
	}
	if p == m.toolShown {
		// A tool that had the window gives it back to the workspace.
		m.toolShown = nil
	}
	if m.shells.len() == 0 {
		// Nothing left to share the window with, so there is nothing left to
		// maximize over either; the terminals take it back on their own.
		m.onShells = false
		m.maximized = false
	}
	m.layout()
}

// endablePane reports whether a pane's session is this window's to end, and
// when it is not, what to say instead.
//
// The primary is not: it is the session the workspace is a view onto, and
// ending it ends the screen — which is what detaching or quitting is for, and
// neither of those kills anything. A service is not either: it starts and
// stops on the discobox's schedule, and the keys that do that to it are the
// two the pane already offers. What is left is what you opened yourself — a
// shell, or a terminal beside the primary — which is exactly what nothing else
// on this screen can close.
func (m *Model) endablePane(p *pane) (why string, ok bool) {
	switch {
	case p != nil && p.issue != nil:
		// Not a session: ending it is closing the tab.
		return "", true
	case p == nil || p.execID == "":
		return "nothing to end here", false
	case p.primary && !m.detaches():
		return "the primary terminal is the workspace — it keeps running when you switch away or quit", false
	case p.primary:
		return "the primary terminal is the workspace — " + m.detachHint() + " leaves it, and the session keeps running", false
	case p.service != "":
		return "a service is stopped rather than ended — " + m.leader() + " t stops it", false
	}
	return "", true
}

// endPane ends one session and takes its tab off the screen: the pane the key
// was typed into or the button was drawn on, and no other. The tabs beside it
// are other sessions, still running, still attached.
//
// It is also what a tool window's [x] does, to the tool with the window. The
// tab goes first and the kill is sent after it: what the press asked for is
// that this session is gone, and a tab that lingered until the server answered
// would leave the one thing the press was about still on screen. A pane whose session is already over has nothing
// to kill and is only dismissed.
func (m *Model) endPane(p *pane) tea.Cmd {
	if why, ok := m.endablePane(p); !ok {
		return status("%s", why)
	}
	if p.exited {
		return m.dismissPane(p)
	}
	if p.issue != nil {
		m.closeTab(p)
		return nil
	}
	name, execID, gen := p.name(), p.execID, m.wsGen
	// The listing is a poll behind the act, so the session it still reports as
	// live is one this window has already closed the tab for. Remembering it
	// is what keeps the next answer from opening the tab straight back up.
	// Listings are read one at a time (execsPoll), but the one in flight may
	// have been taken before the kill.
	if m.ending == nil {
		m.ending = map[string]bool{}
	}
	m.ending[execID] = true
	m.closeTab(p)
	ctx, ds, box := m.ctx, m.ds.ForServer(m.paneBox.Server), m.paneBox.ID
	// The report of the end comes from the same command as the kill, so it is
	// said once the server has done it, and a refusal cannot land ahead of it
	// and be written over.
	return func() tea.Msg {
		if err := ds.EndExec(ctx, box, execID); err != nil {
			return endExecFailedMsg{gen: gen, execID: execID, name: name, err: err}
		}
		return statusMsg{text: name + " ended"}
	}
}

// endExecFailedMsg is a kill the server refused: the pane is already off the
// screen — a tab, or a tool window — and the session it was drawing is still
// running.
type endExecFailedMsg struct {
	gen    int
	execID string
	name   string
	err    error
}

// endExecFailed puts a session the server would not kill back where the poll
// can find it — a shell's tab, or a tool's place in the strip. The view was
// closed on the press, which is right while the kill is in flight and wrong the
// moment it fails: the session is still running, and a workspace that hid it
// would be one where the only way back to it is to detach and attach again.
func (m *Model) endExecFailed(msg endExecFailedMsg) tea.Cmd {
	if msg.gen != m.wsGen {
		return nil
	}
	delete(m.ending, msg.execID)
	return m.report(true, "could not end %s: %v — it is still running", msg.name, msg.err)
}

// closeWorkspace leaves the workspace: every stream is closed at once — the
// terminal and every tab — and every session keeps running. Bumping
// the generation is what ends the poll and orphans any open still in flight.
func (m *Model) closeWorkspace() {
	if m.paletteReveal != nil && (m.hasWorkspace() || m.wsOpening) && m.paletteReveal.target == m.boxRef(m.paneBox) {
		m.restorePaletteView()
	}
	m.wsOpening = false
	m.listFront, m.treeExpanded = false, false
	m.endLiveScreen()
	m.closeStreams()
	// The push loop ends with the workspace (pushLoop), and what it was
	// holding against it goes too.
	m.workspace = workspace{paneBox: m.paneBox}
	m.leavePanes()
}

// endLiveScreen ends what only the workspace on screen runs, whether it is
// being closed or parked: its generation, which ends its polls and orphans its
// opens, and the audit and wait drawn over it.
func (m *Model) endLiveScreen() {
	m.wsGen++
	// Whatever the old screen's poll still has out answers into a generation
	// that is gone, so the new screen's poll starts from none.
	m.execsPoll, m.servicesPoll = poll{}, poll{}
	m.connecting = nil
	m.toolOpening = nil
	m.closeAudit()
	// The files panel stays up for the next box, but the keys and a drag held
	// on it were this one's.
	m.filesFront, m.filesDrag = false, nil
	// The busy line is the screen's — an attach, a delivery, a provisioning
	// watch — unless a create has it: that is the window's, and goes on
	// reporting into whatever workspace is shown next (watchCreate).
	if !m.createNarrating {
		m.endNarration()
		m.busy = ""
	}
	if m.dialog != nil && m.dialog.over != nil {
		// Every pane goes with the workspace, and a question about one of
		// them with it. See dialog.over.
		m.dialog = nil
	}
}

// panes is the whole screen as one strip, left to right: the services, the
// terminals with the primary at their head, then the shells. It is what the
// leader's movement walks along, so ← and → cross the screen in the order the
// tabs are drawn in.
//
// The digits count along a shorter strip — see numbered.
func (m *Model) panes() []*pane {
	return append(append([]*pane{}, m.terminals.panes...), m.shells.panes...)
}

// numbered is the strip the leader's digits count along: every pane on the
// screen except the services, left to right, so a pane wears the same number
// wherever the focus happens to be.
//
// The services are counted separately because they are not yours to arrange:
// they start and stop as the discobox runs them, and a numbering they shared
// would move a shell out from under the digit you were reaching for. See
// services and column.tabKey.
func (m *Model) numbered() []*pane {
	out := make([]*pane, 0, m.terminals.len()+m.shells.len())
	for _, p := range m.panes() {
		if p.service == "" {
			out = append(out, p)
		}
	}
	return out
}

// services is the strip the leader's S chord counts along, from one: every
// service pane on the screen, in the order its repository declares them.
func (m *Model) services() []*pane {
	out := make([]*pane, 0, m.terminals.len())
	for _, p := range m.panes() {
		if p.service != "" {
			out = append(out, p)
		}
	}
	return out
}

// paneOrdinal is where the focused pane sits in that strip, or -1 when nothing
// on the workspace has the keys.
func (m *Model) paneOrdinal() int {
	if m.column().visible() == nil {
		return -1
	}
	if m.onShells {
		return m.terminals.len() + m.shells.active
	}
	return m.terminals.active
}

// focusOrdinal puts the keys on the pane wearing that number, clamped to the
// strip's ends.
func (m *Model) focusOrdinal(n int) {
	n = min(max(n, 0), max(m.terminals.len()+m.shells.len()-1, 0))
	if n < m.terminals.len() {
		m.onShells, m.terminals.active = false, n
		return
	}
	m.onShells, m.shells.active = true, n-m.terminals.len()
}

// movePane shifts focus along that strip. It stops at the ends rather than
// wrapping — the screen has a left and a right, and a focus that jumps the
// long way round is one you have to look for.
func (m *Model) movePane(delta int) tea.Cmd {
	at := m.paneOrdinal()
	if at < 0 {
		return nil
	}
	// Off the left edge is the tree.
	if at+delta < 0 && m.treeAvailable() {
		m.treeHidden = false
		m.focusTree()
		return nil
	}
	m.focusOrdinal(at + delta)
	return nil
}

// jumpPane focuses a pane by the number its label wears: 0 is the primary
// terminal, the first tab that is not a service, and the rest are counted
// across the screen from it. A number with no pane under it is answered rather
// than swallowed — a jump that lands nowhere should say so.
func (m *Model) jumpPane(n int) tea.Cmd {
	numbered := m.numbered()
	if n < 0 || n >= len(numbered) {
		return status("no pane %d", n)
	}
	m.focusPane(numbered[n])
	return nil
}

// jumpService focuses a service by the number its label wears, from one: the
// leader's S chord, so S1 is the first service the repository declares.
//
// It is a chord rather than more digits because the digits are spoken for and
// because a service is a different kind of thing to jump to — read-only, and
// running whether you look at it or not. A number with no service under it is
// answered the same way a pane number with nothing under it is.
func (m *Model) jumpService(n int) tea.Cmd {
	services := m.services()
	if n < 1 || n > len(services) {
		return status("no service %s%d", paneServicesKey, n)
	}
	m.focusPane(services[n-1])
	return nil
}

// execTitle is what to call a tab before its application names itself: the
// program its session is running, the harness it is, or as a last resort the
// tail of its id.
func execTitle(exec Exec) string {
	// A service's name is the one thing about it a person chose, and its argv
	// is the login shell every service shares. The data source names one that
	// declared none by its ID, escaped; Service is the raw ID, never shown.
	if exec.Service != "" {
		return strings.TrimSpace(exec.ServiceName)
	}
	if len(exec.Command) > 0 {
		if base := path.Base(exec.Command[0]); base != "" && base != "." && base != "/" {
			return base
		}
	}
	if exec.Harness != "" {
		return exec.Harness
	}
	if len(exec.ID) > 6 {
		return exec.ID[len(exec.ID)-6:]
	}
	return exec.ID
}

// tabBase is where a column's digits start: the terminals from 0, the primary
// among them, and the shells straight after them. One press of the leader and
// a digit therefore means one pane on the whole screen.
//
// The services sit in the left column but not in its digits, so they do not
// count toward where the shells begin — that is what keeps a shell's number
// still while the discobox starts and stops services around it.
func (m *Model) tabBase(shells bool) int {
	if !shells {
		return 0
	}
	base := 0
	for _, p := range m.terminals.panes {
		if p.service == "" {
			base++
		}
	}
	return base
}

// tabbedEdge is a column's top border with its tab strip laid into it — a
// titledEdge with several titles: `╭─[ 1 zsh ]─[ 2 claude ]───╮`. The border is
// a line the eye already follows, so the strip costs no row, and both grids
// come out the same height.
//
// The visible tab is lit. When the strip outgrows the line, a window of tabs
// around it is shown with an ellipsis at the clipped end. The visible tab's own
// label is cut only when it does not fit the line by itself, and a line too
// short for even a cut label carries no strip.
//
// left is the screen column the box starts at, so a click on a label can be
// routed back to the tab that drew it whichever side it is on, and control is
// the box's already-drawn buttons, which share the line.
func (m *Model) tabbedEdge(col *column, shells bool, left int, control string, edge lipgloss.Style, inner int) string {
	rule := func(n int) string { return strings.Repeat("─", max(n, 0)) }
	// The box's own buttons share the line, at the far end, and there may be
	// more than one of them — which is why what they cost is measured rather
	// than assumed. The strip gets what they leave. See columnControls.
	reserve := 0
	if control != "" {
		reserve = lipgloss.Width(control) + 1
	}
	tail := func(cells int) string {
		out := edge.Render(rule(inner - cells - reserve))
		if control != "" {
			out += control + edge.Render("─")
		}
		return out + edge.Render("╮")
	}
	// The strip is a click target as well as a label row, so where each tab
	// lands is recorded as it is drawn — the drawing loop is the one place
	// that knows. Columns are box-relative: the corner is cell zero.
	base := m.tabBase(shells)
	labels := make([]string, col.len())
	widths := make([]int, col.len())
	for i := range col.panes {
		labels[i] = col.label(i, base, m.paneName(col.panes[i]))
		widths[i] = len([]rune(labels[i])) + 4 // brackets and their padding
	}

	active := min(max(col.active, 0), len(labels)-1)
	avail := inner - 2 - reserve // a cell of rule survives at each end
	if widths[active] > avail {
		// Even alone the visible tab does not fit: shorten its label as a last
		// resort, and below any readable size give the row back to the rule.
		keep := avail - 4
		if keep < 1 {
			return edge.Render("╭") + tail(0)
		}
		labels[active] = string([]rune(labels[active])[:keep])
		widths[active] = keep + 4
	}

	// The window grows outward from the visible tab while there is room, a
	// cell of rule between neighbors.
	lo, hi, used := active, active, widths[active]
	for {
		grew := false
		if lo > 0 && used+1+widths[lo-1] <= avail {
			lo--
			used += 1 + widths[lo]
			grew = true
		}
		if hi < len(labels)-1 && used+1+widths[hi+1] <= avail {
			hi++
			used += 1 + widths[hi]
			grew = true
		}
		if !grew {
			break
		}
	}

	var out strings.Builder
	cells := 0
	out.WriteString(edge.Render("╭"))
	if lo > 0 {
		out.WriteString(edge.Render("…"))
	} else {
		out.WriteString(edge.Render("─"))
	}
	cells++
	for i := lo; i <= hi; i++ {
		if i > lo {
			out.WriteString(edge.Render("─"))
			cells++
		}
		st := m.st.dimText
		if i == active {
			st = m.st.headerBar
		}
		out.WriteString(edge.Render("["))
		out.WriteString(st.Render(" " + labels[i] + " "))
		out.WriteString(edge.Render("]"))
		m.tabSpans = append(m.tabSpans, tabSpan{
			shells: shells,
			index:  i,
			start:  left + 1 + cells,
			end:    left + cells + widths[i],
		})
		cells += widths[i]
	}
	if hi < len(labels)-1 {
		out.WriteString(edge.Render("…"))
		cells++
	}
	out.WriteString(tail(cells))
	return out.String()
}
