package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"
)

// Saying what a slow operation is actually doing (ADR 0060).
//
// The busy line answers "is this window alive"; it does not answer "what is it
// waiting for", and creating a discobox is the case where the difference shows.
// Behind a cold image pull the wait is minutes, and "creating the discobox…"
// for the whole of it is indistinguishable from a hang.
//
// Two kinds of work report here, and they are the same to the window. Creating
// and pushing a source are this client's own steps, reported by the shared
// creation path as it takes them. Provisioning is the pool agent's, read off
// the discobox record by whoever is waiting on it. Both arrive as lines, and
// the window's only job is to put the newest one where the busy line goes.

// narration is one operation's progress feed.
//
// The channel is buffered and its sends never block: a report is a status line,
// and a window that stopped reading must not be able to stall the work it was
// reporting on.
type narration struct {
	gen int
	ch  chan narrationLine
}

// narrationQuestion pauses one operation for a choice in the active console.
type narrationQuestion struct {
	title, body  string
	choices      []action
	descriptions []string
	yes          string
	cancel       error
	answer       chan narrationAnswer
}

type narrationAnswer struct {
	yes bool
	err error
}

func (n narration) confirm(ctx context.Context, question narrationQuestion) (bool, error) {
	question.answer = make(chan narrationAnswer, 1)
	select {
	case n.ch <- narrationLine{question: &question}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	select {
	case result := <-question.answer:
		return result.yes, result.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (m *Model) askNarrationQuestion(msg narrationMsg) tea.Cmd {
	question := msg.question
	if msg.source.gen != m.busyGen {
		question.answer <- narrationAnswer{err: context.Canceled}
		return m.nextNarration(msg.source)
	}
	previous := m.dialog
	m.dialog = actionsDialog(question.title, question.body, question.choices, func(choice string) tea.Cmd {
		question.answer <- narrationAnswer{yes: choice == question.yes}
		return nil
	})
	m.dialog.onCancel = func() tea.Cmd {
		question.answer <- narrationAnswer{err: question.cancel}
		return nil
	}
	m.dialog.choiceDescriptions = question.descriptions
	m.dialog.wrapDetails = len(question.descriptions) > 0
	m.dialog.back = previous
	return m.nextNarration(msg.source)
}

// narrationLine is one line of a feed: a step of the work, or a warning about
// it, which is not a step and is not drawn as one (narrated).
type narrationLine struct {
	question *narrationQuestion
	process  *credentialProcess
	text     string
	warning  bool
	// rows, with drawRows, are what a provisioning wait draws under its
	// line (watchProvisioning); nil takes them down.
	rows     []string
	drawRows bool
}

// report delivers one step, dropping it when the window is not keeping up. The
// send never blocks: a status line must not be able to stall the work it
// describes.
func (n narration) report(text string) { n.send(narrationLine{text: text}) }

// warn delivers a warning about the work, on the same terms.
func (n narration) warn(text string) { n.send(narrationLine{text: text, warning: true}) }

func (n narration) send(line narrationLine) {
	select {
	case n.ch <- line:
	default:
	}
}

// close ends the feed, which is what releases the command waiting on it. The
// operation that opened the feed closes it when it returns, so the goroutine
// reading it lasts exactly as long as the work does.
func (n narration) close() { close(n.ch) }

// narrationMsg is one line from a narrated operation.
type narrationMsg struct {
	question *narrationQuestion
	process  *credentialProcess
	source   narration
	text     string
	warning  bool
	rows     []string
	drawRows bool
}

// narrationCapacity is how many reports may be in flight. Two would do — the
// producers report one step at a time — but a pull reports twice a second and
// the window may be mid-render, so there is room for a short burst before any
// is dropped.
const narrationCapacity = 8

// narrate opens a feed for an operation about to start, returning the sink it
// reports on and the command that delivers the first line.
//
// Opening one ends whatever was reporting before it. Only one operation owns
// the busy line, so a report from an earlier one is stale by definition.
func (m *Model) narrate() (narration, tea.Cmd) {
	m.endNarration()
	feed := narration{gen: m.busyGen, ch: make(chan narrationLine, narrationCapacity)}
	return feed, m.nextNarration(feed)
}

// nextNarration waits for the feed's next line. It re-arms itself, so one call
// follows an operation from its first step to its last.
func (m *Model) nextNarration(feed narration) tea.Cmd {
	return listen(func() tea.Msg {
		line, ok := <-feed.ch
		if !ok {
			// The operation finished and closed its feed. Nothing to report and
			// nothing to re-arm, which is also what stops this goroutine.
			return nil
		}
		return narrationMsg{source: feed, text: line.text, warning: line.warning, question: line.question, process: line.process, rows: line.rows, drawRows: line.drawRows}
	})
}

// narrated reports one line, and asks for the next.
func (m *Model) narrated(msg narrationMsg) tea.Cmd {
	if msg.question != nil {
		return m.askNarrationQuestion(msg)
	}
	if msg.process != nil {
		process := msg.process
		if msg.source.gen != m.busyGen {
			process.answer <- context.Canceled
			return m.nextNarration(msg.source)
		}
		return tea.Batch(tea.ExecProcess(process.command, func(err error) tea.Msg { process.answer <- err; return nil }), m.nextNarration(msg.source))
	}

	// A warning is not a step of the wait, and the next step would replace it
	// on the busy line before anyone read it: uncommitted changes left out of
	// the discobox, a repository settings file the create could not read all
	// of. It is kept as a status of its own instead, which stays until the next
	// key or click rather than going with time.
	//
	// And it is kept whichever operation now owns the busy line. The
	// generation says whose step the line shows; a warning is about the
	// discobox, not the line, and a create's is usually read after the attach
	// that follows it has taken the line over.
	if msg.drawRows {
		if msg.source.gen == m.busyGen {
			m.provisionWait.rows = msg.rows
			m.showWait()
		}
		return m.nextNarration(msg.source)
	}
	if msg.warning {
		m.status, m.statusE, m.statusW = msg.text, false, true
		m.statusGen++
		return m.nextNarration(msg.source)
	}
	if msg.source.gen != m.busyGen {
		// A step from an operation the window has moved on from. Dropping it
		// is the point of the generation: the line belongs to whatever is
		// running now. The feed is still read, for a warning behind it, until
		// the operation closes it.
		return m.nextNarration(msg.source)
	}
	m.waiting(msg.text)
	return m.nextNarration(msg.source)
}

// waiting says what the window is doing: the busy line, and the waiting dialog
// with it while one is up. The dialog is the same report, larger — it is the
// only thing on screen, so it says what the busy line would have — which is why
// the two are written together rather than in each of the places that report.
func (m *Model) waiting(text string) {
	m.busy = text + "…"
	m.provisionWait.text = text
	m.showWait()
}

// showWait writes the waiting dialog's body: the report, and under it what a
// provisioning wait draws (watchProvisioning). Its key for picking an item's
// log is offered only while there is more than one to pick from.
func (m *Model) showWait() {
	if !m.windowWaiting() {
		return
	}
	m.dialog.body = m.provisionWait.body()
	m.dialog.keys = []hint{pressing("Esc closes this window", "esc"), says("the discobox carries on")}
	if len(m.provisionWait.pick.choices()) > 1 {
		m.dialog.keys = append([]hint{pressing(provisionItemKey+" picks the log", provisionItemKey)}, m.dialog.keys...)
	}
}

// endNarration takes the busy line back.
//
// Bumping the generation is what makes it final: a report already on its way
// from the operation that just ended is dropped rather than landing on top of
// whatever the window says next.
func (m *Model) endNarration() {
	m.busyGen++
	m.createNarrating = false
	m.provisionWait = provisionWaitView{}
	if m.stopNarrating != nil {
		m.stopNarrating()
		m.stopNarrating = nil
	}
}

// watchProvisioning narrates what the discobox being attached to is being made
// to do, until it has nothing left to report or the window stops caring.
//
// It runs beside the attach rather than in front of it: the attach waits for
// readiness on its own (ADR 0039) and this only says what that wait is for, so
// a failure here costs a status line and never a terminal.
func (m *Model) watchProvisioning(box Sandbox) tea.Cmd {
	feed, next := m.narrate()
	ctx, stop := context.WithCancel(m.ctx)
	m.stopNarrating = stop
	pick := &provisionPick{}
	m.provisionWait.pick = pick
	ui := ProvisionWaitUI{
		Rows: func(rows []string) { feed.send(narrationLine{rows: rows, drawRows: true}) },
		Pick: pick.offer,
		// The attach reports the failure it ends on; this says which item
		// it was, on a line that stays.
		Failed: func(lines []string) { feed.warn(lines[0]) },
	}
	watch := func() tea.Msg {
		defer feed.close()
		m.ds.ForServer(box.Server).WatchProvisioning(ctx, box.ID, feed.report, ui)
		// The watch returns when the discobox has nothing left to report,
		// which is the same moment the attach it runs beside can finish. That
		// is the signal the waiting dialog takes itself down on.
		return provisioningDoneMsg{sandboxID: box.ID}
	}
	// The watch follows the discobox for as long as it has something to say.
	return tea.Batch(listen(watch), next)
}

// provisioningDoneMsg says a discobox has nothing left to report, so anything
// showing that report can stop.
type provisioningDoneMsg struct{ sandboxID string }
