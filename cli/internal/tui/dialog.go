package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type dialogKind int

const (
	dlgMessage dialogKind = iota
	dlgConfirm
	dlgActions
	dlgInput
	dlgText
	// dlgForm is the whole of a decision on one card: rows that are typed into
	// or chosen between, with the ones a given answer makes irrelevant taken
	// away. See form.
	dlgForm
	// dlgStatus is a dialog nobody answers: it reports what is happening and
	// takes itself down when that finishes. See statusDialog.
	dlgStatus
	// dlgFilter is the header's filter opened: every server, folder and tag
	// on one card, marked and then applied together. See filterPicker.
	dlgFilter
	// dlgCreate is what Enter in the prompt opens: where the discobox is cut
	// from, with the settings worth a second look under it. See createCard.
	dlgCreate
)

// dialog is the single modal layer. Everything that is not the list or the
// prompt — the action menu, a confirmation, the help — is one of these.
type dialog struct {
	choiceDescriptions []string
	descriptionCursor  int
	kind               dialogKind
	title              string
	body               string
	// copy is what c does on a scrolling card: the whole body on the
	// clipboard, for a card longer than the window it is drawn in. Nil where
	// no Model has wired one, and the key is then neither offered nor answered.
	copy func(body string) tea.Cmd
	// copied is whether c has been pressed, and so whether the card says the
	// copy happened. It is the card's own receipt: a dialog is drawn in place
	// of the window rather than over it, so there is no status line under this
	// for a report to land on. See Model.copiedNote, which is the same word in
	// the same place for the same reason.
	copied bool

	// subject is the row above the body naming what the question is about —
	// a source path. It is kept to one row and cut from the middle at the card
	// edge, so a long path cannot push the answers down by wrapping; the body
	// under it is prose and wraps, because a question cut off mid-sentence
	// cannot be answered.
	subject string
	items   []action
	// footer is the line under a menu, which says what choosing one of its
	// rows does. Empty takes the action menu's wording.
	footer string

	// titleRight is what rides on the right of the title row: the ID or the
	// age of the thing being read. It is on the title rather than in the
	// fields because it identifies the card rather than saying something about
	// its subject — and because a column of fields is for what has to be
	// compared, which an opaque ID never is.
	titleRight string

	// sections are the body with its structure kept: named blocks of aligned
	// label/value fields, drawn as a column rather than dissolved into
	// sentences. A dialog whose subject is a set of facts — what a credential
	// is, what a binding covers, what an agent is asking for — carries these
	// instead of body, and the two are drawn one after the other where a
	// dialog has both.
	sections []section

	// form is the rows of a dlgForm, and submit what to do with them once they
	// are answered. The form is handed over whole rather than as a map of
	// values: what it holds is typed by the rows themselves.
	form   *form
	submit func(f *form) tea.Cmd
	// formActions renders explicit modal buttons below an editable form.
	// A negative index leaves focus on the fields.
	formActions  []action
	formActionAt int
	// Approval decisions remain disabled until the current summary has been shown through its end.
	requireEnd       bool
	readEnd          bool
	readContent      string
	reviewState      string
	decisionsBlocked bool
	refreshSections  func()

	// filter is the choices of a dlgFilter, which answers with what they
	// have marked.
	filter *filterPicker

	// create is the card of a dlgCreate.
	create *createCard

	// answerLabel is the question, drawn as a rule immediately above whatever
	// answers it: the menu rows, the input line, or the y/n pair. It is the one
	// sentence a dialog must be read for, so it sits against the thing that
	// answers it rather than at the end of a paragraph above.
	answerLabel string
	cursor      int
	offset      int
	// itemOffset is the first menu row drawn, on a card whose menu is longer
	// than the window gives it. It follows the cursor; see viewItems.
	itemOffset int
	// wrapDetails draws each menu item's detail whole, wrapped across the
	// card under its label, rather than cut to what is left of the label's
	// row: for a menu that chooses between sentences somebody has to read,
	// where a row ending in "…" hides the very thing being chosen. It holds
	// while the whole menu fits the window; a menu that does not is drawn one
	// row an item, as every other is, so the cursor can still be walked into
	// view.
	wrapDetails bool
	// page is how many rows of body the last draw had room for, which is what
	// PgUp and PgDn move by.
	page  int
	input textinput.Model
	err   bool

	// emphasis is the one line a question turns on — the size of a directory
	// being measured behind it — drawn under the body in the window's accent
	// rather than buried in the sentence explaining it. It is rewritten while
	// the dialog is up, so it is its own field rather than part of body.
	emphasis string

	// defaultNo makes Enter mean no rather than yes, for a question whose
	// costly answer is yes. Only dlgConfirm reads it.
	defaultNo bool

	// altKey is a second thing a menu row can be asked for, on a key of its
	// own beside the one that runs it: the tools picker's "edit this tool's
	// files". Empty means the menu has only the one action per row. alt is
	// handed the highlighted row's key, since that is what identifies a row to
	// whoever built the menu.
	altKey string
	alt    func(key string) tea.Cmd

	// shortcuts are keys the whole card answers, whatever has focus. On a
	// card with typed rows make it a control key, so the rows never take it
	// as text. A shortcut never closes the card: one that opens something in
	// its place sets the dialog itself, and is expected to bring the card back.
	shortcuts map[string]func() tea.Cmd

	// The "/" search over a body too long to read down. query is what has been
	// typed, match is which of the lines holding it the body is on, and typing
	// says the line at the foot is still being typed into.
	//
	// matches and seek belong to the draw: only it knows how the body wrapped
	// at this width, so it is the draw that counts the matches and scrolls to
	// one, and a key press only says which one it wants.
	query   string
	match   int
	matches int
	typing  bool
	seek    bool
	// resume is where the body sat when the search line opened, to go back to
	// if the search is abandoned.
	resume int
	// overflow is whether the last draw had more body than window. A dialog
	// that fits does not offer a search: there is nothing in it to look for
	// that is not already on screen.
	overflow bool

	// action receives the result: the chosen action's key, the entered text,
	// or "yes" for a confirmed question. It is not called on cancel.
	action func(result string) tea.Cmd

	// keys is the line under the card saying what the keys here do, made
	// pressable the way every other key line in the window is. footer, above
	// it, is prose — the caveat the question carries — and stays text.
	keys []hint

	// windowWait marks a status card as the window's own wait — for a create,
	// an attach, an archive the window closes on — which the busy line's
	// narration writes into (waiting) and the end of that wait takes down.
	// Any other status card is some operation's own, which a create's progress
	// must neither overwrite nor close: a statusDialog alone is not this.
	windowWait bool

	// heldUntil is when the card starts taking keys, for one that comes up
	// unasked over something the person may be typing into (holdUntilQuiet).
	// Zero takes keys at once.
	heldUntil time.Time

	// arrowsOnly is an actions card whose cursor moves on the arrow keys
	// alone, not on j and k: one reached from a card that came up unasked
	// over typing, where a word with a k in it would otherwise walk the
	// cursor onto a commit for the Enter after it.
	arrowsOnly bool

	// onCancel runs when the dialog is dismissed without answering. Most
	// dialogs have nothing to do there, but a question whose two answers are
	// both answers — carry the uncommitted changes, or do not — has to hear
	// "no" as well as "yes".
	onCancel func() tea.Cmd

	// over is the pane a question stands over and is about, such as the
	// issue a close is asked about. The question goes when that pane does — its
	// tab closing, the workspace closing — because every answer
	// it offers is about something no longer on screen.
	over *pane

	// offers are what a card to be read can do besides being read: an audit
	// record's "open its response body". Each is a key on the card and an
	// offer on its key line, answered only while no search is being typed.
	offers []cardKey
	// back is the card this one was opened from, which closing it — however
	// it is closed — puts up again: a body read from a record goes back to
	// the record, not past it.
	back *dialog

	// wrapped is the body as last laid out, and the room and body it was laid
	// out for. A body can be a megabyte of response, and the card is drawn on
	// every key, every poll and every move of the pointer.
	wrapped wrappedBody
}

type wrappedBody struct {
	body  string
	room  int
	lines []string
}

// cardKey is one of a card's offers: the key, what it does, and doing it.
type cardKey struct {
	key   string
	label string
	act   func() tea.Cmd
}

// action is one row of the action menu.
//
// key identifies the row and is what the menu's callback receives; press is the
// key that runs it without moving to it, and is the only one of the two ever
// drawn. They are separate because most of what this window offers to choose
// between is identified by something nobody can type — a secret's ID, a binding's
// ID, a scope's wire name — and a menu that printed those in the column where
// keystrokes go was offering keys that do not exist while wrecking the
// alignment of every row beside them.
type action struct {
	key     string
	press   string
	label   string
	detail  string
	enabled bool
	why     string // why it is not available, when it is not

	// emphasis is a part of detail drawn bold rather than muted: the thing
	// in the sentence a reader must not skim past.
	emphasis string

	// note is what the row says about itself after it has been chosen, drawn
	// at the end of it in the window's OK color: the tools picker's "copied".
	// It is on the row rather than on the card because it belongs to the one
	// row it happened to, and a card that reported it anywhere else would
	// leave a reader working out which press it was about.
	note string

	// stays is a row that answers in place rather than closing the card. It is
	// for a row whose whole result is a word — a copy — where closing would
	// take the confirmation away with the card that was to carry it, and where
	// the next thing a reader wants is often the row beside it.
	stays bool
}

// tone is how a value is painted. A caller says what a line means and the
// theme decides what that looks like, so the dialogs do not each reach into
// the palette for themselves.
type tone int

const (
	tonePlain tone = iota
	toneDim
	toneAccent
	toneAlert
	toneOK
	// toneWarn is what needs attention but refuses nothing: a route a person
	// may keep, told what it will do.
	toneWarn
)

func (t tone) style(st *styles) lipgloss.Style {
	switch t {
	case toneDim:
		return st.dimText
	case toneAccent:
		return st.dialogTitle
	case toneAlert:
		return st.statusER
	case toneOK:
		return st.statusOK
	case toneWarn:
		return st.statusWA
	default:
		return st.name
	}
}

// field is one label/value row. An empty label continues the row above it,
// which is how a field with several values — the uses on a request — stays one
// column rather than becoming a list beside a heading.
type field struct {
	label string
	value string
	tone  tone
}

// line is a row of a section that is not a label/value pair: a bullet under a
// heading, or a sentence that has to be read rather than scanned.
type line struct {
	text   string
	tone   tone
	bullet bool
	// spans, when set, are drawn in place of text, each in its own tone.
	spans []span
}

// span is a run of a line in a style of its own, written with a space
// before it.
type span struct {
	text  string
	style func(*styles) lipgloss.Style
}

// section is one named block of a dialog body: a rule carrying its name, the
// fields under it, and the lines under those.
type section struct {
	label  string
	fields []field
	lines  []line
	// labelTone paints the label on its rule, for a section that is the
	// point of its card (what a credential does not cover). The plain tone
	// leaves it dim, as every other rule.
	labelTone tone
}

func errorDialog(title, body string) *dialog {
	return &dialog{kind: dlgMessage, title: title, body: body, err: true}
}

func confirmDialog(title, body string, act func(string) tea.Cmd) *dialog {
	return &dialog{kind: dlgConfirm, title: title, body: body, action: act}
}

func actionsDialog(title, body string, items []action, act func(string) tea.Cmd) *dialog {
	d := &dialog{kind: dlgActions, title: title, body: body, items: items, action: act}
	d.cursor = d.nextEnabled(0, 1)
	return d
}

func inputDialog(title, body, placeholder, value string, act func(string) tea.Cmd) *dialog {
	ti := textinput.New()
	ti.Placeholder = placeholder
	ti.SetValue(value)
	ti.CursorEnd()
	ti.Focus()
	// No character limit. The longest thing typed into one of these is a
	// credential, and a credential is as long as whoever issued it made it —
	// a limit here would take a pasted token and silently store the front of
	// it, which fails later as a wrong password rather than here as a refusal.
	ti.SetWidth(44)
	ti.Prompt = "› "
	return &dialog{kind: dlgInput, title: title, body: body, input: ti, action: act}
}

// statusDialog reports an operation the user started and now waits on.
//
// It has no answer to give, so it has no buttons and Enter does not dismiss it:
// the thing it describes is what ends it. Escape still cancels, because a wait
// nobody can leave is a trap — and canceling a wait for a discobox that is
// coming up anyway costs the view of it, not the discobox.
// formDialog asks everything at once. Enter answers the whole card, so a form
// is for a decision with one outcome — a binding made, a secret stored — rather
// than for a menu of things that each do something different.
func formDialog(title string, f *form, submit func(f *form) tea.Cmd) *dialog {
	return &dialog{kind: dlgForm, title: title, form: f, submit: submit}
}

func statusDialog(title, body string) *dialog {
	return &dialog{kind: dlgStatus, title: title, body: body}
}

func textDialog(title, body string) *dialog {
	return &dialog{kind: dlgText, title: title, body: body}
}

func (d *dialog) cancel() tea.Cmd {
	if d.onCancel == nil {
		return nil
	}
	return d.onCancel()
}

func (d *dialog) nextEnabled(from, delta int) int {
	if len(d.items) == 0 {
		return 0
	}
	i := from
	for range d.items {
		if i >= 0 && i < len(d.items) && d.items[i].enabled {
			return i
		}
		i += delta
		if i < 0 {
			i = len(d.items) - 1
		}
		if i >= len(d.items) {
			i = 0
		}
	}
	return from
}

// keyQuiet is how long the keyboard has to be still before a card that came
// up unasked takes a key. Typing runs a key every tenth of a second or so;
// this outlasts the gaps in it, and is short enough not to be noticed by
// somebody who stopped to read.
const keyQuiet = 750 * time.Millisecond

// holdUntilQuiet makes a card that comes up unasked — over a terminal being
// signed in at, or a prompt being written — ignore keys until the keyboard
// has been quiet for keyQuiet, rather than wait for a screen with nothing
// being typed into before coming up at all. Its answers are single letters,
// and the one the person was typing as it came up is not one.
func (d *dialog) holdUntilQuiet(now time.Time) *dialog {
	d.heldUntil = now.Add(keyQuiet)
	return d
}

// holdKeys reports whether a key pressed at now is swallowed by the hold, and
// if it is, starts the quiet over: a key still coming is typing still going.
func (d *dialog) holdKeys(now time.Time) bool {
	if !now.Before(d.heldUntil) {
		return false
	}
	d.heldUntil = now.Add(keyQuiet)
	return true
}

// update handles a key press, returning a command and whether to close.
func (d *dialog) update(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if keyName(msg) == "esc" {
		// While the search line is open Esc belongs to it: the way out of a
		// search you did not mean to start is not the way out of the help.
		if d.typing {
			d.endSearch()
			return nil, false
		}
		// An open list closes before the card does.
		if d.kind == dlgForm && d.form.listing {
			d.form.closeList()
			return nil, false
		}
		return d.cancel(), true
	}
	if run, ok := d.shortcuts[keyName(msg)]; ok && !d.typing {
		return run(), false
	}
	// While reading is required, navigation belongs to the content. Once the
	// end has been seen, the next navigation key moves the decisions instead.
	if d.requireEnd && d.decisionsBlocked {
		switch keyName(msg) {
		case "down", "tab", "j":
			d.scroll(1)
			return nil, false
		case "up", "shift+tab", "k":
			d.scroll(-1)
			return nil, false
		case "enter", "ctrl+s", "left", "right":
			return nil, false
		}
	}
	// The page keys move a body longer than its window on every kind of card.
	// They are the only keys that do on a card with answers, whose arrows walk
	// the answers instead, so they are taken before the card's own.
	if d.overflow {
		switch keyName(msg) {
		case "pgup":
			d.scroll(-max(d.page-1, 1))
			return nil, false
		case "pgdown":
			d.scroll(max(d.page-1, 1))
			return nil, false
		}
	}

	switch d.kind {
	case dlgStatus:
		// Nothing to answer. Keys fall through to the window underneath rather
		// than being swallowed by a dialog that has no use for them.
		return nil, false
	case dlgMessage, dlgText:
		return d.updateText(msg)

	case dlgConfirm:
		switch strings.ToLower(keyName(msg)) {
		case "enter":
			if d.defaultNo {
				return d.cancel(), true
			}
			if d.action != nil {
				return d.action("yes"), true
			}
			return nil, true
		case "y":
			if d.action != nil {
				return d.action("yes"), true
			}
			return nil, true
		case "n", "q":
			return d.cancel(), true
		}
		return nil, false

	case dlgActions:
		// The second action comes before the row keys, because a menu that
		// offers one has reserved that key from every row of itself.
		if d.altKey != "" && keyName(msg) == d.altKey && d.alt != nil {
			if d.cursor < 0 || d.cursor >= len(d.items) {
				return nil, false
			}
			return d.alt(d.items[d.cursor].key), true
		}
		key := keyName(msg)
		if d.arrowsOnly && (key == "k" || key == "j") {
			return nil, false
		}
		switch key {
		case "up", "k", "shift+tab":
			d.cursor = d.nextEnabled(max(d.cursor-1, 0), -1)
		case "down", "j", "tab":
			d.cursor = d.nextEnabled(min(d.cursor+1, len(d.items)-1), 1)
		case "enter":
			if d.decisionsBlocked {
				return nil, false
			}
			if d.cursor < len(d.items) && d.items[d.cursor].enabled && d.action != nil {
				it := d.items[d.cursor]
				return d.action(it.key), !it.stays
			}
			return nil, false
		case "q":
			return nil, true
		default:
			for _, it := range d.items {
				if it.press != "" && it.press == keyName(msg) && it.enabled && d.action != nil && !d.decisionsBlocked {
					return d.action(it.key), !it.stays
				}
			}
		}
		return nil, false

	case dlgForm:
		// A row answered on a screen of its own opens it on Enter.
		onRows := len(d.formActions) == 0 || d.formActionAt < 0
		if keyName(msg) == "enter" && !d.form.listing && onRows {
			if row := d.form.rows[d.form.cursor]; row.open != nil && d.form.answerable(d.form.cursor) {
				return row.open(), false
			}
		}
		if len(d.formActions) > 0 && !d.form.listing {
			key := keyName(msg)
			if len(d.form.rows) == 0 && d.formActionAt >= 0 {
				switch key {
				case "up", "shift+tab":
					d.formActionAt = (d.formActionAt + len(d.formActions) - 1) % len(d.formActions)
					return nil, false
				case "down", "tab":
					d.formActionAt = (d.formActionAt + 1) % len(d.formActions)
					return nil, false
				}
			}
			if d.formActionAt >= 0 {
				switch key {
				case "left":
					d.formActionAt = max(0, d.formActionAt-1)
					return nil, false
				case "right":
					d.formActionAt = min(len(d.formActions)-1, d.formActionAt+1)
					return nil, false
				case "up", "shift+tab":
					if key == "shift+tab" && d.formActionAt > 0 {
						d.formActionAt--
						return nil, false
					}
					d.formActionAt = -1
					d.form.moveTo(len(d.form.rows) - 1)
					return nil, false
				case "tab", "down":
					if key == "tab" && d.formActionAt < len(d.formActions)-1 {
						d.formActionAt++
						return nil, false
					}
					d.formActionAt = -1
					d.form.moveTo(0)
					return nil, false
				case "enter":
					if d.decisionsBlocked || (d.requireEnd && d.reviewState != d.formState()) || !d.formActions[d.formActionAt].enabled {
						return nil, false
					}
					if d.submit != nil {
						d.form.err = ""
						cmd := d.submit(d.form)
						return cmd, d.form.err == ""
					}
					return nil, true
				}
				return nil, false
			}
			if (key == "down" || key == "tab") && d.form.next(d.form.cursor+1, 1) == d.form.cursor {
				d.formActionAt = 0
				return nil, false
			}
			if key == "enter" && !d.form.onPicker() {
				d.formActionAt = 0
				return nil, false
			}
			if key == "ctrl+s" {
				return nil, false
			}
		}
		// Enter on a picker lists its options; ctrl+s accepts the card from
		// any row, so a card whose cursor rests on a picker can still be
		// answered without walking to a field.
		accept := len(d.formActions) == 0 && (keyName(msg) == "ctrl+s" || (keyName(msg) == "enter" && !d.form.listing && !d.form.onPicker()))
		if accept {
			d.form.closeList()
			// A form that is not answered stays up with the reason on it: the
			// alternative is a dialog that closes and reports a refusal onto
			// the screen behind it, having thrown away everything typed.
			if why := d.form.submit(); why != "" {
				return nil, false
			}
			if d.submit == nil {
				return nil, true
			}
			cmd := d.submit(d.form)
			// A submit that refused — a lifetime that cannot be read — says so
			// on the form, and the form stays up holding everything typed.
			if d.form.err != "" {
				return nil, false
			}
			return cmd, true
		}
		return d.form.update(msg), false

	case dlgFilter:
		return d.filter.update(msg)

	case dlgCreate:
		// q closes it as it closes the other cards, and closing is turning it
		// down: `discobox run`'s card ends the command on it (createDialog).
		if keyName(msg) == "q" {
			return d.cancel(), true
		}
		return d.create.update(msg)

	case dlgInput:
		if keyName(msg) == "enter" {
			if d.action != nil {
				return d.action(strings.TrimSpace(d.input.Value())), true
			}
			return nil, true
		}
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(msg)
		return cmd, false
	}
	return nil, false
}

// paste takes bracketed pasted text.
//
// A terminal reports a paste as one message of its own rather than as the keys
// it would have taken to type, so a dialog that only heard key presses heard
// nothing at all from a paste — and the dialogs that ask for a credential are
// exactly the ones nobody types into.
func (d *dialog) paste(msg tea.PasteMsg) tea.Cmd {
	switch d.kind {
	case dlgForm:
		return d.form.paste(msg)
	case dlgInput:
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(msg)
		return cmd
	case dlgMessage, dlgText:
		// Only the search line takes text; the body itself is not editable.
		if d.typing {
			d.setQuery(d.query + msg.Content)
		}
	}
	return nil
}

// updateText handles a key on a scrolling body: the search line while one is
// open, and otherwise the keys that walk the body and the matches in it.
func (d *dialog) updateText(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if d.typing {
		switch keyName(msg) {
		case "enter":
			// The search survives the line: the matches are what was being
			// looked for, and n and N walk them with the foot given back to
			// what the keys are.
			d.typing = false
		case "backspace":
			query := []rune(d.query)
			if len(query) == 0 {
				// Deleting past the start of a search is not having asked.
				d.endSearch()
				return nil, false
			}
			d.setQuery(string(query[:len(query)-1]))
		case "up":
			d.scroll(-1)
		case "down":
			d.scroll(1)
		default:
			// Everything a terminal reports as text goes into the query,
			// space included; a modified key is a command, not a letter.
			if msg.Text != "" && msg.Mod&^tea.ModShift == 0 {
				d.setQuery(d.query + msg.Text)
			}
		}
		return nil, false
	}

	for _, offer := range d.offers {
		if keyName(msg) == offer.key {
			return offer.act(), false
		}
	}
	switch keyName(msg) {
	case "/":
		d.resume, d.typing = d.offset, true
		d.setQuery("")
	case "c":
		if d.copy != nil {
			d.copied = true
			return d.copy(d.body), false
		}
	case "n":
		if d.query != "" {
			d.match, d.seek = d.match+1, true
		}
	case "N":
		if d.query != "" {
			d.match, d.seek = d.match-1, true
		}
	case "enter", " ", "q":
		return nil, true
	case "up", "k":
		d.scroll(-1)
	case "down", "j":
		d.scroll(1)
	}
	return nil, false
}

// setQuery is a change to what is being looked for. The body goes to the first
// match rather than the next one after where it is scrolled to: a search of the
// help is "where is this written", which is answered from the top.
func (d *dialog) setQuery(query string) {
	d.query, d.match, d.seek = query, 0, true
}

// endSearch abandons a search: the line goes, the matches go with it, and the
// body returns to where it was when the line opened — a search that found
// nothing you wanted should not also have lost your place.
func (d *dialog) endSearch() {
	d.typing, d.query, d.match, d.matches, d.seek = false, "", 0, 0, false
	d.offset = d.resume
}

// scroll moves the body. Only the draw knows how many rows the body wrapped to
// at this width, so it is the draw that stops it at the end.
func (d *dialog) scroll(delta int) {
	d.offset = max(d.offset+delta, 0)
}

// scrollKeys is what moves the body: the arrows on a card that is only read,
// and the page keys on one whose arrows already move between its answers.
func (d *dialog) scrollKeys() string {
	if d.requireEnd && d.decisionsBlocked {
		return "↓/Tab/j"
	}
	if d.kind == dlgText || d.kind == dlgMessage {
		return "↑/↓"
	}
	return "PgUp/PgDn"
}

// find is which of the wrapped body lines hold the search text, matched against
// the text alone: the harness card carries color, and a query should not have
// to be typed around the escapes in it.
func (d *dialog) find(lines []string) []int {
	if d.query == "" {
		return nil
	}
	needle := strings.ToLower(d.query)
	var found []int
	for i, line := range lines {
		if strings.Contains(strings.ToLower(ansi.Strip(line)), needle) {
			found = append(found, i)
		}
	}
	return found
}

// How much of the window a dialog takes.
//
// A dialog is the only thing on screen while it is up, so the old fixed 90
// columns left most of a wide terminal empty around a card that was scrolling.
// It takes most of the window instead, and all of a window small enough that a
// margin costs more than the frame gives.
//
// Height is an allowance rather than a size: a dialog grows into it and stops
// at its content, so the config card fills the screen and "Reset Codex?"
// stays the size of the question.
const (
	dialogFillPercent = 90
	// Below these the dialog takes the whole window rather than most of it.
	dialogFullWidthBelow  = 80
	dialogFullHeightBelow = 24
	// dialogMinWidth is the narrowest worth drawing: the action rows put a key,
	// a label column and a reason on one line. A window narrower than this gets
	// all of it, which is the most there is to give.
	dialogMinWidth = 48
)

// dialogWidth and dialogHeight are the box's outside extent, border included.
func dialogWidth(window int) int  { return dialogExtent(window, dialogFullWidthBelow, dialogMinWidth) }
func dialogHeight(window int) int { return dialogExtent(window, dialogFullHeightBelow, 0) }

func dialogExtent(window, fullBelow, minimum int) int {
	if window <= 0 {
		return minimum
	}
	extent := window
	if window >= fullBelow {
		extent = window * dialogFillPercent / 100
	}
	// Never wider than the window: on a terminal narrower than the minimum, the
	// whole of it is all there is.
	return min(max(extent, minimum), window)
}

// dialogChrome is what the box costs around its content: the border and the
// padding either side. See styles.dialog.
const (
	dialogChromeWidth  = 2 + 2*2
	dialogChromeHeight = 2 + 2*1
	// dialogPadLeft and dialogPadTop are where the content starts inside that
	// box, which is what turns a line of the card into a cell of the frame for
	// the hit map. See zones.go.
	dialogPadLeft = 1 + 2
	dialogPadTop  = 1 + 1
)

func (d *dialog) view(st *styles, z *zones, width, height int) string {
	if d.refreshSections != nil {
		d.refreshSections()
	}
	boxWidth := dialogWidth(width)
	inner := max(boxWidth-dialogChromeWidth, 16)

	var b strings.Builder
	titleStyle := st.dialogTitle
	if d.err {
		titleStyle = st.statusER.Bold(true)
	}
	title := titleStyle.Render(truncate(d.title, inner))
	if d.titleRight != "" {
		title = spread(title, st.dimText.Render(d.titleRight), inner)
	}
	b.WriteString(title)
	b.WriteString("\n\n")

	// What the card's contents may take: the box's allowance, less its chrome
	// and the title and the blank under it.
	avail := dialogHeight(height) - dialogChromeHeight - 2
	searching := d.kind == dlgText || d.kind == dlgMessage
	// A body that is searched keeps a column for the chevron, the way every
	// list in this window points at the row you are on. It is there whether or
	// not a search is open, so opening one shifts nothing: a body that
	// re-wrapped under the search line would move the very text the search
	// had just found.
	//
	// Not on a box too narrow to have an inside — below the floor on inner,
	// lipgloss is already re-wrapping the body to the width it really has,
	// and an indent survives that wrap and takes the row past the window.
	chevron := searching && boxWidth-dialogChromeWidth >= inner
	room := inner
	if chevron {
		room -= lipgloss.Width(dialogMarkOff)
	}
	if d.choiceDescriptions != nil && d.cursor != d.descriptionCursor {
		d.offset = 0
		d.descriptionCursor = d.cursor
	}
	lines := d.bodyLines(st, room)
	if d.choiceDescriptions != nil {
		lines = wrap(d.choiceDescriptions[d.cursor], room)
	}

	// Everything under the body is what answers the card, so it is measured
	// first and the body takes what the window has left: a body drawn whole
	// pushes the answers off the bottom of a window shorter than the card,
	// and a question that cannot be seen is answered blind. The measuring
	// draw marks nothing and moves nothing — the hit map is made by the draw
	// that is kept.
	// A menu that wraps its details is measured at the rows it wraps to, and
	// keeps them only if the card still has room for the least of a body:
	// it is never windowed, so the body is what gives way to it.
	itemRoom := len(d.items)
	wrapped := d.itemRows(inner)
	measure := func() int {
		return rowsOf(d.viewFoot(st, &zones{hoverX: -1, hoverY: -1}, 0, inner, avail, itemRoom, len(lines) > 0), inner)
	}
	if d.kind == dlgForm {
		d.form.rowRoom = 1
		d.form.listRoom = 1
		base := measure() - 1
		summary := min(len(lines), dialogMinRows)
		if len(lines) > summary {
			summary++
		}
		d.form.rowRoom = max(1, avail-base-summary)
		d.form.listRoom = max(1, d.form.rowRoom/2)
	}
	if len(d.formActions) > 0 && d.form.listing {
		d.form.listRoom = 1
		base := measure() - 1
		summary := min(len(lines), dialogMinRows)
		if len(lines) > summary {
			summary++
		}
		d.form.listRoom = max(1, avail-base-summary)
	}
	foot := measure()
	if wrapped > len(d.items) {
		itemRoom = wrapped
		least := 0
		if len(lines) > 0 {
			least = min(len(lines), dialogMinRows) + 1
		}
		if tall := measure(); tall+least <= avail {
			foot = tall
		} else {
			itemRoom = len(d.items)
		}
	}
	if itemRoom == len(d.items) && len(lines)+foot > avail {
		// A menu as long as its window shares it with the body. It takes what
		// the body does not need, and half of what is not spoken for when the
		// body is long too, so neither a card of twenty secrets nor one of ten
		// uses takes the whole of it from the other.
		flex := avail - (foot - len(d.items))
		itemRoom = min(len(d.items), max(flex-len(lines), flex/2, dialogMinRows))
	}
	// Where the menu's window starts is settled before the menu is measured
	// at its room: a window left where a shorter card had it would be measured
	// with fewer rows than the draw then puts on screen.
	d.itemOffset = d.itemWindow(itemRoom)
	if itemRoom < len(d.items) {
		foot = measure()
	}
	// The row the scroll hint takes comes out of the body's, and only when
	// there is one.
	maxBody := len(lines)
	if len(lines)+foot > avail {
		maxBody = max(avail-foot-1, dialogMinRows)
	}
	d.page = maxBody
	if d.requireEnd {
		content := strings.Join(lines, "\n")
		if content != d.readContent {
			d.readContent = content
			d.readEnd = false
			d.offset = 0
		}
		if len(lines) <= maxBody || d.offset+maxBody >= len(lines) {
			d.readEnd = true
		}
		d.decisionsBlocked = !d.readEnd
		d.reviewState = d.formState()
	}

	if d.choiceDescriptions != nil {
		subject := wrap(d.body, inner)
		b.WriteString(strings.Join(subject, "\n"))
		b.WriteByte('\n')
		maxBody = max(maxBody-len(subject)-2, 1)
		d.page = maxBody
		b.WriteString(d.viewFoot(st, z, strings.Count(b.String(), "\n"), inner, avail, itemRoom, false))
		b.WriteString("\n\n")
		b.WriteString(d.viewBody(st, lines, inner, maxBody, chevron))
		return st.dialog.Width(boxWidth).Render(b.String())
	}
	if len(lines) > 0 {
		b.WriteString(d.viewBody(st, lines, inner, maxBody, chevron))
		b.WriteString("\n")
	} else {
		d.overflow = false
	}
	b.WriteString(d.viewFoot(st, z, strings.Count(b.String(), "\n"), inner, avail, itemRoom, len(lines) > 0))
	return st.dialog.Width(boxWidth).Render(b.String())
}

// dialogMinRows is the least a scrolling part of a card is cut to. A window
// too short for that and the answers is one the card runs off after all,
// rather than one whose question shows a single line of itself.
const dialogMinRows = 3

// rowsOf is how many rows of the card a block that follows a finished line
// occupies. It is measured the way the box draws it rather than by counting
// lines: a key line wider than a narrow card wraps, and a row the budget did
// not count is the row that falls off the bottom.
func rowsOf(block string, inner int) int {
	block = strings.TrimSuffix(block, "\n")
	if block == "" {
		return 0
	}
	return lipgloss.Height(lipgloss.NewStyle().Width(inner).Render(block))
}

// itemWindow is the first menu row to draw when the menu has room rows: where
// it was, moved only as far as keeps the cursor inside it. A menu that fits
// starts at its first row.
func (d *dialog) itemWindow(room int) int {
	if room >= len(d.items) {
		return 0
	}
	rows := max(room-1, 1)
	return min(max(d.itemOffset, d.cursor-rows+1, 0), max(d.cursor, 0), len(d.items)-rows)
}

// viewFoot draws what is under the body: the line a question turns on, the
// question, whatever answers it, the caveat and the key line. top is the row
// of the card's content it starts on, which is what places its marks; itemRoom
// is how many rows a menu may take, and avail the card's whole allowance, which
// is what a picker that windows itself is sized from; and body says whether a body was drawn
// above, which is what the blank row over the question is measured against.
func (d *dialog) viewFoot(st *styles, z *zones, top, inner, avail, itemRoom int, body bool) string {
	var b strings.Builder
	// row is where the next thing written lands, as a cell of the frame. It
	// counts the rows above it as the box wraps them, the way rowsOf does: an
	// answer line or a field wider than a narrow card takes two rows, and a
	// mark placed by counting lines would sit a row above the key it is for.
	row := func() int {
		drawn := b.String()
		if drawn == "" {
			return top + dialogPadTop
		}
		rows := lipgloss.Height(lipgloss.NewStyle().Width(inner).Render(strings.TrimSuffix(drawn, "\n")))
		if !strings.HasSuffix(drawn, "\n") {
			rows--
		}
		return top + rows + dialogPadTop
	}

	if d.emphasis != "" {
		b.WriteString("\n")
		b.WriteString(st.dialogTitle.Render(truncate(d.emphasis, inner)))
		b.WriteString("\n")
	}

	// The question, on a rule against the thing that answers it. The blank row
	// above it is the one the title already left when there is no body between
	// them, rather than a second one under it.
	answer := func() {
		blank := !body
		if b.Len() > 0 {
			blank = strings.HasSuffix(b.String(), "\n\n")
		}
		if !blank {
			b.WriteString("\n")
		}
		if d.answerLabel != "" {
			b.WriteString(answerRule(st, d.answerLabel, inner))
			b.WriteString("\n")
		}
	}
	// The footer is the caveat the question carries. It wraps rather than being
	// cut: a sentence that says what a credential may be used for is not one to
	// lose the end of.
	footer := func() {
		if d.footer == "" {
			return
		}
		b.WriteString("\n")
		for i, wrapped := range wrap(d.footer, inner) {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(st.dimText.Render(truncate(wrapped, inner)))
		}
	}
	// The key line under it, drawn and marked exactly as the status line's is:
	// a hint that names a key is a button for that key here too, and a card
	// whose keys were only readable would be the one surface in the window
	// where they are not. It gives up offers from the tail to fit.
	drawHints := func(line []hint) {
		line = fitHints(line, hintSep, inner)
		if len(line) == 0 {
			return
		}
		b.WriteString("\n")
		z.push(dialogPadLeft, row())
		b.WriteString(viewHints(st, z, line, 0, hintSep))
		z.pop()
	}
	keys := func(fallback ...hint) {
		line := d.keys
		if len(line) == 0 {
			line = fallback
		}
		drawHints(line)
	}

	switch d.kind {
	case dlgConfirm:
		answer()
		yes, no := "yes", "no"
		if d.defaultNo {
			no += " (Enter)"
		} else {
			yes += " (Enter)"
		}
		// The two answers, each a button for its own letter.
		answerRow := row()
		z.mark(keyHit("y"), dialogPadLeft, answerRow, lipgloss.Width("y "+yes), 1)
		z.mark(keyHit("n"), dialogPadLeft+lipgloss.Width("y "+yes)+3, answerRow, lipgloss.Width("n "+no), 1)
		b.WriteString(st.key.Render("y"))
		b.WriteString(" ")
		b.WriteString(yes)
		b.WriteString("   ")
		b.WriteString(st.key.Render("n"))
		b.WriteString(" ")
		b.WriteString(no)
		if d.footer != "" {
			b.WriteString("\n")
			footer()
		}
		keys()
	case dlgStatus:
		// No answer to give, so the key line is the whole of what can be done
		// here: stop watching, or — in a window that is the command it is
		// waiting for — leave. See Model.waitDialog.
		footer()
		keys(pressing("Esc stops watching", "esc"))
	case dlgMessage, dlgText:
		b.WriteString("\n")
		z.push(dialogPadLeft, row())
		b.WriteString(truncate(d.viewSearch(st, z, inner), inner))
		z.pop()
	case dlgActions:
		answer()
		// Every row of a menu is a press, marked where the card put it: a menu
		// whose rows only answer their letters is a menu the pointer cannot
		// work.
		b.WriteString(d.viewItems(st, z, row(), inner, itemRoom))
		// A menu held until its summary is read says so, on a row it keeps
		// whether or not it is held, so the card's height does not move as
		// the hold lifts.
		if d.requireEnd {
			hint := ""
			if d.decisionsBlocked {
				hint = "Scroll to the end to choose"
			}
			b.WriteString(st.dimText.Render(truncate(hint, inner)))
			b.WriteString("\n")
		}
		footer()
		keys(pressing("Enter runs the highlighted action", "enter"), pressing("Esc cancels", "esc"))
	case dlgForm:
		answer()
		drawForm := *d.form
		drawForm.windowCursor = d.form.cursor
		if (d.requireEnd && d.decisionsBlocked) || (len(d.formActions) > 0 && d.formActionAt >= 0) {
			drawForm.cursor = -1
		}
		b.WriteString(drawForm.view(st, z, row(), inner))
		b.WriteString("\n")
		if len(d.formActions) > 0 {
			hint := "Scroll to the end to enable both decisions"
			if !d.decisionsBlocked {
				if d.formActionAt >= 0 {
					hint = "Enter selects " + d.formActions[d.formActionAt].label
				} else {
					hint = strings.Split(d.form.hint(st, inner), "\n")[0]
					if d.form.listing {
						hint = fmt.Sprintf("%d of %d · ↑↓ or wheel moves · Enter chooses", d.form.listAt+1, len(d.form.rows[d.form.cursor].choices))
					}
				}
			}
			if d.form.err != "" {
				hint = d.form.err
			}
			b.WriteString(st.dimText.Render(truncate(hint, inner)))
			b.WriteByte('\n')
		} else {
			b.WriteString(d.form.hint(st, inner))
			b.WriteByte('\n')
		}

		if len(d.formActions) > 0 {
			column := 0
			for i, a := range d.formActions {
				text := "[ " + truncate(a.label, max(inner-4, 1)) + " ]"
				width := lipgloss.Width(text)
				if column > 0 {
					if column+2+width > inner {
						b.WriteByte('\n')
						column = 0
					} else {
						b.WriteString("  ")
						column += 2
					}
				}
				x, y := dialogPadLeft+column, row()
				style := st.name
				if d.decisionsBlocked || !a.enabled {
					style = st.dimText
				} else if z.hovering(x, y, width, 1) {
					style = st.hover
				} else if i == d.formActionAt {
					style = st.cursorName.Background(lipgloss.Color(colHighlightBG))
				}
				z.mark(hit{kind: hitFormAction, idx: i}, x, y, width, 1)
				b.WriteString(style.Render(text))
				column += width
			}
			b.WriteString("\n")
		}
		footer()
		line := d.keys
		if len(line) == 0 {
			line = []hint{says("↑↓ moves"), says("←→ chooses"), pressing("enter accepts", "enter"), pressing("esc cancels", "esc")}
		}
		if len(d.formActions) > 0 {
			drawHints(line)
		} else {
			drawHints(formHints(d.form, line))
		}

	case dlgFilter:
		// The picker is the card, and windows its own rows: what it may take
		// is the allowance less the rows its key line needs under it.
		listRoom := max(avail-3, dialogMinRows)
		b.WriteString(d.filter.view(st, z, row(), inner, listRoom))
		keys(says("↑↓ moves"), pressing("Space marks", " "), pressing("Enter picks it and shows", "enter"), pressing("Esc cancels", "esc"))

	case dlgCreate:
		// Like the filter picker, the card windows its own list in what is
		// left above its key line.
		b.WriteString(d.create.view(st, z, row(), inner, max(avail-3, dialogMinRows)))
		drawHints(d.create.hints())

	case dlgInput:
		answer()
		// The field is a field: a press in it puts the caret where the
		// pointer is, rather than only bringing the card into focus it
		// already has.
		field := d.input.View()
		z.mark(hit{kind: hitInput, idx: -1}, dialogPadLeft, row(), lipgloss.Width(field), 1)
		b.WriteString(field)
		b.WriteString("\n")
		footer()
		keys(pressing("Enter accepts", "enter"), pressing("Esc cancels", "esc"))
	}
	return b.String()
}

// bodyLines is everything between the title and the answer, wrapped to the
// width it will be drawn at: the subject, the prose body, and under it the
// sections.
//
// It is one list of lines rather than two blocks because a text dialog scrolls
// and searches its body, and a card built out of sections has to scroll and be
// searched the same way a paragraph does.
func (d *dialog) bodyLines(st *styles, room int) []string {
	var lines []string
	if d.subject != "" {
		// Middle, not end: a path's start says where it is and its end says
		// which one it is, and the end is the half that tells two apart.
		lines = append(lines, truncateMiddle(d.subject, room))
	}
	if d.body != "" {
		lines = append(lines, d.bodyAt(room)...)
	}
	if len(d.sections) == 0 {
		return lines
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	return append(lines, d.sectionLines(st, room)...)
}

// bodyAt is the prose body wrapped to room, laid out again only when the room
// or the body changed.
func (d *dialog) bodyAt(room int) []string {
	if w := d.wrapped; w.lines != nil && w.room == room && w.body == d.body {
		return w.lines
	}
	lines := wrap(d.body, room)
	// A guard, not a cut: wrap breaks every line to the room. A row that came
	// back wider anyway would be wrapped again by lipgloss into a row the
	// height was not budgeted for, and one row over is a frame one row taller
	// than the terminal.
	for i := range lines {
		lines[i] = truncate(lines[i], room)
	}
	d.wrapped = wrappedBody{body: d.body, room: room, lines: lines}
	return lines
}

// sectionLines draws the structured body: a rule carrying each section's name,
// the fields under it in one column, and the lines under those.
//
// The label column is measured across every section rather than per section, so
// the values stand in one column down the whole card. Reading a card is
// comparing what it says against what you expected it to say, and a column that
// moves under each heading is a column that has to be found again each time.
func (d *dialog) sectionLines(st *styles, room int) []string {
	labelW := 0
	for _, sec := range d.sections {
		for _, f := range sec.fields {
			labelW = max(labelW, lipgloss.Width(f.label))
		}
	}
	// A label column past a third of the card leaves nothing to hold the
	// values, so it is cut and the labels are truncated into it instead.
	labelW = min(labelW, max(room/3, 8))
	valueW := max(room-labelW-2, 8)
	blank := strings.Repeat(" ", labelW+2)

	var out []string
	for _, sec := range d.sections {
		if len(out) > 0 {
			out = append(out, "")
		}
		if sec.label != "" {
			rule := sectionRule(st, sec.label, room)
			if sec.labelTone != tonePlain {
				rule = toneRule(st, sec.label, room, sec.labelTone)
			}
			out = append(out, rule)
		}
		for _, f := range sec.fields {
			label := padANSI(st.dimText.Render(truncate(f.label, labelW)), labelW) + "  "
			for i, text := range wrap(f.value, valueW) {
				if i > 0 {
					label = blank
				}
				out = append(out, label+f.tone.style(st).Render(truncate(text, valueW)))
			}
		}
		if len(sec.fields) > 0 && len(sec.lines) > 0 {
			// A sentence under a table is not another row of it.
			out = append(out, "")
		}
		for _, l := range sec.lines {
			// A bullet hangs its wrapped rows under the text rather than under
			// the mark, so a list reads as a list however long each item runs.
			lead, hang := "", ""
			if l.bullet {
				lead, hang = "· ", "  "
			}
			if len(l.spans) > 0 {
				var styled strings.Builder
				for i, sp := range l.spans {
					if i > 0 {
						styled.WriteString(" ")
					}
					styled.WriteString(sp.style(st).Render(sp.text))
				}
				for i, row := range strings.Split(ansi.Wrap(styled.String(), max(room-max(len(hang), 2), 8), ""), "\n") {
					if i > 0 {
						lead = hang
					}
					out = append(out, truncate(lead+row, room))
				}
				continue
			}
			for i, text := range wrap(l.text, max(room-max(len(hang), 2), 8)) {
				if i > 0 {
					lead = hang
				}
				out = append(out, l.tone.style(st).Render(truncate(lead+text, room)))
			}
		}
	}
	return out
}

// sectionRule is a section's name on a rule that runs to the edge of the card.
func sectionRule(st *styles, label string, room int) string {
	head := "── " + label + " "
	if w := lipgloss.Width(head); w < room {
		return st.dimText.Render(head + strings.Repeat("─", room-w))
	}
	return st.dimText.Render(truncate(head, room))
}

// answerRule is the section rule for the question itself: the same rule, with
// the label in the window's accent, because it is the line the dialog is up to
// be read for.
func answerRule(st *styles, label string, room int) string {
	head := "── "
	tail := " "
	if w := lipgloss.Width(head + label + tail); w < room {
		tail += strings.Repeat("─", room-w)
	}
	return st.dimText.Render(head) + st.dialogTitle.Render(truncate(label, max(room-4, 4))) + st.dimText.Render(tail)
}

// toneRule is a section rule whose label is painted in t: answerRule's shape
// in another tone.
func toneRule(st *styles, label string, room int, t tone) string {
	head, tail := "── ", " "
	if w := lipgloss.Width(head + label + tail); w < room {
		tail += strings.Repeat("─", room-w)
	}
	return st.dimText.Render(head) + t.style(st).Render(truncate(label, max(room-4, 4))) + st.dimText.Render(tail)
}

// viewItems draws the menu rows: the key that runs each one, the label, and
// what choosing it means. On a card that asks for it (wrapDetails) each detail
// is drawn whole under its label instead, while the whole menu fits.
func (d *dialog) viewItems(st *styles, z *zones, top, inner, room int) string {
	pressW, keyCol, labelW := d.itemColumns(inner)
	// The details wrap when the menu was given the rows that takes (view).
	// A menu whose rows wrap to no more than one row each is drawn wrapping
	// too, which costs it nothing and draws a long label whole.
	wrapping := d.wrapDetails && room >= d.itemRows(inner)
	if wrapping {
		// The label has its row to itself, so nothing is held back for a
		// detail beside it.
		labelW = max(inner-2-keyCol, 14)
	}

	// A menu longer than its room shows the rows around the cursor, and gives
	// its last row to saying there are more: the cursor is what Enter runs, so
	// it is the one row that has to be on screen. Where the window starts is
	// the draw's to say (view, itemWindow), not this pass's: the card is drawn
	// once to be measured, and a window moved there would be moved twice.
	first, last := 0, len(d.items)
	if room < len(d.items) {
		first = min(d.itemOffset, len(d.items)-1)
		last = min(first+max(room-1, 1), len(d.items))
	}

	var b strings.Builder
	y := top
	for i, it := range d.items {
		if i < first || i >= last {
			continue
		}
		key, detail := "", it.detail
		if pressW > 0 {
			key = padANSI(st.key.Render(it.press), pressW) + "  "
			if !it.enabled {
				key = padANSI(st.dimText.Render(it.press), pressW) + "  "
			}
		}
		if !it.enabled && it.why != "" {
			detail = it.why
		}
		// The note is budgeted out of the detail rather than added to the row:
		// a row that grew by what it had to say about itself would be a row
		// wider than the card the moment it was pressed.
		note := ""
		if it.note != "" {
			note = "  " + st.statusOK.Render(it.note)
		}
		detailRoom := max(inner-keyCol-labelW-4-lipgloss.Width(note), 8)
		// An item that wraps is its label on a row of its own and its detail
		// under it, across the card: a sentence wrapped into what the label
		// column leaves would be a column a few words wide.
		var under, labelMore []string
		labelText := it.label
		if wrapping {
			under = wrappedDetail(detail, d.wrapRoom(inner, keyCol))
			// A label longer than its row is drawn whole too, its rest
			// wrapped under it at the label's column: a menu that wraps is
			// one whose rows are read in full.
			if lines := wrap(it.label, max(labelW-lipgloss.Width(note), 14)); len(lines) > 1 {
				labelText, labelMore = lines[0], lines[1:]
			}
		} else {
			// One row an item, whatever the detail holds: a line break drawn
			// here would be a second row nothing marked, and every mark under
			// it would sit a row above the item it is for.
			// Only the breaks go: the spacing inside a line is the detail's.
			detail = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(detail)
		}
		rows := 1 + len(labelMore) + len(under)
		// The row is a press, and it says so under the pointer: a menu that
		// only answered its letters is a menu the pointer cannot work, and one
		// that answered the pointer silently is one nobody tries twice. The
		// chevron stays the cursor's — what Enter runs — so the two never say
		// the same thing. An item that wraps is one press over all its rows.
		for line := range rows {
			z.markRow(hit{kind: hitDialogItem, idx: i}, y+line, inner+2*dialogPadLeft)
		}
		bar, label := " ", st.dimText
		if i == d.cursor && it.enabled && !d.decisionsBlocked {
			bar, label = st.key.Render("❯"), st.cursorName
		} else if it.enabled && z.hovering(0, y, inner+2*dialogPadLeft, rows) {
			label = st.hover
		}
		labelRoom := labelW
		if wrapping {
			// The note shares the label's row, where the detail no longer is.
			labelRoom = max(labelW-lipgloss.Width(note), 14)
		}
		row := bar + " " + key + label.Render(pad(labelText, labelRoom))
		if !wrapping {
			row += "  " + emphasized(st, truncate(detail, detailRoom), it.emphasis)
		}
		b.WriteString(padANSI(row+note, inner))
		b.WriteString("\n")
		labelHang := strings.Repeat(" ", 2+keyCol)
		for _, more := range labelMore {
			b.WriteString(padANSI(labelHang+label.Render(more), inner))
			b.WriteString("\n")
		}
		hang := strings.Repeat(" ", 2+keyCol+wrapIndent)
		for _, more := range under {
			b.WriteString(padANSI(hang+emphasized(st, more, it.emphasis), inner))
			b.WriteString("\n")
		}
		y += rows
	}
	if room < len(d.items) {
		// The row that says there are more is the menu's too: the wheel over
		// it walks the menu, as it does over a row, rather than falling
		// through to the body above. It is no row, so a press on it runs none.
		z.markRow(hit{kind: hitDialogItem, idx: -1}, top+last-first, inner+2*dialogPadLeft)
		b.WriteString(st.dimText.Render(pad(truncate(fmt.Sprintf("  … %d–%d of %d · ↑/↓ for more", first+1, last, len(d.items)), inner), inner)))
		b.WriteString("\n")
	}
	return b.String()
}

// itemColumns is how a menu's rows are laid out in a card inner cells wide:
// the width of the widest key, the key column that makes, and the label's.
//
// The key column is as wide as the widest key and no wider, and a menu whose
// rows have no keys has no column at all. The label column fits the longest
// label rather than a fixed width: action names are a word, but the Source
// row's list is paths, and a path cut off at fourteen cells is not a path you
// can choose between.
func (d *dialog) itemColumns(inner int) (pressW, keyCol, labelW int) {
	for _, it := range d.items {
		pressW = max(pressW, lipgloss.Width(it.press))
	}
	if pressW > 0 {
		keyCol = pressW + 2
	}
	labelW = 14
	for _, it := range d.items {
		labelW = max(labelW, lipgloss.Width(it.label))
	}
	return pressW, keyCol, min(labelW, max(inner-keyCol-24, 14))
}

// wrapIndent is how far under its label a wrapped detail is set in.
const wrapIndent = 2

// wrapRoom is the width a wrapped detail has: the card, less the cursor and
// key columns its label sits after and the indent under that label.
func (d *dialog) wrapRoom(inner, keyCol int) int {
	return max(inner-2-keyCol-wrapIndent, 8)
}

// itemRows is how many rows the menu takes with every detail drawn whole: one
// an item, and on a card that asks for it (wrapDetails) the rows each detail
// wraps to under its label as well.
func (d *dialog) itemRows(inner int) int {
	if !d.wrapDetails {
		return len(d.items)
	}
	_, keyCol, _ := d.itemColumns(inner)
	labelW := max(inner-2-keyCol, 14)
	rows := 0
	for _, it := range d.items {
		detail := it.detail
		if !it.enabled && it.why != "" {
			detail = it.why
		}
		note := 0
		if it.note != "" {
			note = 2 + lipgloss.Width(it.note)
		}
		rows += max(len(wrap(it.label, max(labelW-note, 14))), 1) + len(wrappedDetail(detail, d.wrapRoom(inner, keyCol)))
	}
	return rows
}

// wrappedDetail is the rows a detail takes under its label: none for an item
// that has nothing to say, rather than a blank row.
func wrappedDetail(detail string, room int) []string {
	if strings.TrimSpace(detail) == "" {
		return nil
	}
	return wrap(detail, room)
}

// dialogMark is the chevron column down the left of a scrolling body: the match
// the search is on, and nothing on every other row.
const (
	dialogMarkOn  = "❯ "
	dialogMarkOff = "  "
)

// viewBody draws the scrolling half of a text dialog: the rows in view, the
// matches under the search painted, and the hint that says there is more.
//
// The matches are counted here rather than at the key that asked for them
// because the body is wrapped to the window: which line a word falls on, and so
// how many lines hold it, is only known once there is a width to wrap to.
func (d *dialog) viewBody(st *styles, lines []string, inner, maxBody int, chevron bool) string {
	found := d.find(lines)
	d.matches = len(found)
	if len(found) > 0 {
		// n and N walk the index off either end, and a resize changes what it
		// counts against, so it is wrapped back into range here.
		d.match = ((d.match % len(found)) + len(found)) % len(found)
		if d.seek {
			// A third of the way down rather than at the top, so a match
			// arrives with the lines above it that say which section it is in.
			d.offset = max(found[d.match]-maxBody/3, 0)
		}
	}
	d.seek = false
	d.offset = min(max(d.offset, 0), max(len(lines)-maxBody, 0))
	end := min(d.offset+maxBody, len(lines))

	current := -1
	if len(found) > 0 {
		current = found[d.match]
	}
	marked := make(map[int]bool, len(found))
	for _, i := range found {
		marked[i] = true
	}

	on, off := "", ""
	if chevron {
		on, off = st.key.Render(dialogMarkOn), dialogMarkOff
	}

	var b strings.Builder
	for i := d.offset; i < end; i++ {
		if i > d.offset {
			b.WriteString("\n")
		}
		// The two bands are the list's own: a row the search is pointing at,
		// and a row it merely found, told apart the way the row under the
		// cursor is told apart from the rows a command would act on.
		switch {
		case i == current:
			b.WriteString(highlight(st, padANSI(on+lines[i], inner), colBothBG))
		case marked[i]:
			b.WriteString(highlight(st, padANSI(off+lines[i], inner), colSelectedBG))
		default:
			b.WriteString(off)
			b.WriteString(lines[i])
		}
	}
	d.overflow = len(lines) > maxBody
	if d.overflow {
		b.WriteString("\n")
		marker := "  … " + d.scrollKeys() + " to scroll"
		if d.requireEnd {
			position := "end"
			if end < len(lines) {
				position = "more below"
			}
			marker = fmt.Sprintf("%s · %d/%d · %s to scroll", position, end, len(lines), d.scrollKeys())
		}
		b.WriteString(st.dimText.Render(truncate(marker, inner)))
	}
	return b.String()
}

// viewSearch is the row under a scrolling body: the search line while one is
// being typed, and otherwise what the keys there are.
func (d *dialog) viewSearch(st *styles, z *zones, inner int) string {
	if d.typing {
		// The tally rides on the right of the line rather than waiting for
		// Enter, so a query that matches nothing says so while there are still
		// letters to take back.
		return spread(st.key.Render("/")+d.query+st.key.Render("▏"), st.dimText.Render(d.tally()), inner)
	}
	// The query stays on the line with the search put away, because the rows
	// below it are painted and n and N are live: a footer that forgot what was
	// searched for would leave both unexplained.
	out := pressing("Esc closes", "esc")
	found := ""
	var line []hint
	if d.query != "" {
		// The query is a reminder here rather than the line being typed — that
		// is the branch above, which gives it the whole row — so it is what
		// gives way to the keys. A long one, or a tally as wide as "no
		// matches", would otherwise take the row before a single offer was
		// drawn, the way out included.
		found = st.key.Render("/") + d.query + st.dimText.Render("  "+d.tally()+"  ")
		found = truncate(found, max(inner-lipgloss.Width(out.text)-lipgloss.Width(hintSep), 1))
		line = append(line, pressing("n / N next, previous", "n"))
	}
	if d.query != "" || d.overflow {
		line = append(line, pressing("/ search", "/"))
	}
	// Offered in every state the key works in, which is every state but a
	// search being typed: an offer that came and went as a query was set would
	// be one nobody trusts.
	// A card's own offers go ahead of copying: they are what it is for, and
	// the tail is what a narrow card gives up first.
	for _, offer := range d.offers {
		line = append(line, keyed(offer.key, offer.key, offer.label))
	}
	if d.copy != nil {
		line = append(line, pressing("c copies", "c"))
	}

	// The row is truncated rather than wrapped (see view), and viewHints marks
	// its zones where it drew them, so a row cut at the edge would leave the
	// offers past the cut live to the pointer. It is fitted to its room here
	// instead, the way the card's other key line is.
	//
	// Esc is held out of that fit rather than joining the tail fitHints trims
	// from. It is the way out of the card, and a row that gave it up to keep
	// an offer about searching would have been cut the wrong way round —
	// which is what a query wide enough to squeeze the line does first.
	note := ""
	if d.copied {
		note = "copied"
	}
	// What gives way, in order: the offers ahead of Esc, then the receipt, and
	// never Esc itself. A query takes its cells off the left before any of them
	// is drawn, so on a narrow card there is a width where all that is left is
	// the search and the way out of it — which is the pair worth keeping.
	x := lipgloss.Width(found)
	kept, noteWidth := x+lipgloss.Width(out.text), 0
	if note != "" {
		noteWidth = lipgloss.Width(hintSep) + lipgloss.Width(note)
		if kept+noteWidth > inner {
			note, noteWidth = "", 0
		}
	}
	// Not fitHints: it never returns fewer than one offer, which is right for a
	// row where something must be said and wrong here, where the something is
	// Esc and it is already held out.
	room := inner - kept - noteWidth
	for len(line) > 0 && hintsWidth(line, hintSep)+lipgloss.Width(hintSep) > room {
		line = line[:len(line)-1]
	}
	row := found + viewHints(st, z, append(line, out), x, hintSep)
	if note != "" {
		row += st.dimText.Render(hintSep) + st.statusOK.Render(note)
	}
	return row
}

// tally is which match the body is on, of how many.
func (d *dialog) tally() string {
	if d.matches == 0 {
		return "no matches"
	}
	return itoa(d.match+1) + "/" + itoa(d.matches)
}

// formHints is a card's key line as the row under the cursor has it. On a
// picker Enter lists the options, so the card's own "enter …" is offered on
// ctrl+s, which accepts from anywhere; with the list open the line is the
// list's.
func formHints(f *form, line []hint) []hint {
	if f.listing {
		return []hint{says("↑↓ picks"), pressing("enter chooses", "enter"), pressing("esc closes the list", "esc")}
	}
	if !f.onPicker() {
		return line
	}
	out := make([]hint, 0, len(line)+1)
	for _, h := range line {
		if len(h.keys) == 1 && h.keys[0] == "enter" {
			out = append(out, pressing("enter lists them", "enter"),
				pressing("ctrl+s "+strings.TrimPrefix(h.text, "enter "), "ctrl+s"))
			continue
		}
		out = append(out, h)
	}
	return out
}

// emphasized draws a muted detail with the part named in it bold, so what
// matters most in the line — the command a row would run — is not read as
// part of the explanation around it.
func emphasized(st *styles, detail, part string) string {
	i := strings.Index(detail, part)
	if part == "" || i < 0 {
		return st.dimText.Render(detail)
	}
	return st.dimText.Render(detail[:i]) + st.emphasis.Render(part) + st.dimText.Render(detail[i+len(part):])
}

// formState catches input queued after the last frame. A decision can only
// use the choices that the person has had a chance to see in its summary.
func (d *dialog) formState() string {
	if d.form == nil {
		return ""
	}
	var b strings.Builder
	for _, r := range d.form.rows {
		fmt.Fprintf(&b, "%s:%d:%q;", r.key, r.at, r.input.Value())
	}
	return b.String()
}
