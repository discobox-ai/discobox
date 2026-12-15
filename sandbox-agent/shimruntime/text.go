package shimruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

// ScreenText is a terminal's screen as a person looking at it would read it
// (ADR 0137 §1): rendered from the emulator's cells, so a region a program
// redrew a hundred times is there once, and carrying no escape sequences.
type ScreenText struct {
	Rows          int      `json:"rows"`
	Cols          int      `json:"cols"`
	CursorRow     int      `json:"cursorRow"`
	CursorCol     int      `json:"cursorCol"`
	CursorVisible bool     `json:"cursorVisible"`
	Title         string   `json:"title,omitempty"`
	AltScreen     bool     `json:"altScreen"`
	Lines         []string `json:"lines"`
	// Scrollback are the lines above the screen, oldest first. The alternate
	// screen has none.
	Scrollback []string   `json:"scrollback,omitempty"`
	OutputAt   *time.Time `json:"outputAt,omitempty"`
	// SentAt is when the input route last wrote to the terminal — send,
	// send-key, admin terminal input — and not an attach, whose frames carry
	// what the person's own terminal sends unasked (focus reports, query
	// answers): where a wait counting from the last input begins
	// (ADR 26-11-04-204 §4).
	SentAt *time.Time `json:"sentAt,omitempty"`
	// Exited is the shim's to fill: the runtime does not know the process.
	Exited bool `json:"exited"`
}

// ErrNoScreen is a terminal operation asked of an exec that has no TTY, and so
// no screen to read or keys to send.
var ErrNoScreen = errors.New("exec has no terminal")

// ErrInvalidInput is input no terminal could take, whatever its state: a part
// naming both text and a key, a key not known, or an empty part. It is the
// caller's to fix, so the agent answers it as a bad request.
var ErrInvalidInput = errors.New("invalid input")

// ScreenText renders the current screen, and up to scrollback lines above it.
func (r *Runtime) ScreenText(scrollback int) (ScreenText, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return ScreenText{}, ErrNoScreen
	}
	var text ScreenText
	r.runScreenLocked(func(screen *screenBuffer) { text = screen.text(scrollback) })
	if !r.outputAt.IsZero() {
		at := r.outputAt
		text.OutputAt = &at
	}
	if !r.sentAt.IsZero() {
		at := r.sentAt
		text.SentAt = &at
	}
	return text, nil
}

func (s *screenBuffer) text(scrollback int) ScreenText {
	width, height := s.emu.Width(), s.emu.Height()
	pos := s.emu.CursorPosition()
	text := ScreenText{
		Rows:          height,
		Cols:          width,
		CursorRow:     pos.Y,
		CursorCol:     pos.X,
		CursorVisible: !s.modes.seen[25] || s.modes.set[25],
		Title:         s.title,
		AltScreen:     s.emu.IsAltScreen(),
		Lines:         make([]string, height),
	}
	for y := 0; y < height; y++ {
		line := make(uv.Line, width)
		for x := 0; x < width; x++ {
			if cell := s.emu.CellAt(x, y); cell != nil {
				line[x] = *cell
			}
		}
		text.Lines[y] = strings.TrimRight(line.String(), " ")
	}
	if !text.AltScreen && scrollback > 0 {
		sb := s.emu.Scrollback()
		start := max(sb.Len()-scrollback, 0)
		for i := start; i < sb.Len(); i++ {
			// A scrollback line is kept rendered; its text is that without the
			// escape sequences, the same as the line's cells would give.
			text.Scrollback = append(text.Scrollback, strings.TrimRight(ansi.Strip(sb.RenderedLine(i)), " "))
		}
	}
	return text
}

// InputPart is one piece of input written to a terminal: text, or one named
// key (ADR 0137 §2).
type InputPart struct {
	Text string `json:"text,omitempty"`
	Key  string `json:"key,omitempty"`
}

// EncodeInput turns input parts into the bytes to write to the terminal, as
// the program running in it asked to receive them: text as a bracketed paste
// when it enabled one, and cursor keys in application mode when it set that.
func (r *Runtime) EncodeInput(parts []InputPart) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.screen == nil {
		return nil, ErrNoScreen
	}
	bracketedPaste := r.screen.modes.set[2004]
	appCursor := r.screen.modes.set[1]
	var out []byte
	for i, part := range parts {
		switch {
		case part.Text != "" && part.Key != "":
			return nil, fmt.Errorf("%w: part %d names both text and a key", ErrInvalidInput, i)
		case part.Key != "":
			sequence, ok := KeySequence(part.Key, appCursor)
			if !ok {
				return nil, fmt.Errorf("%w: part %d names unknown key %q", ErrInvalidInput, i, part.Key)
			}
			out = append(out, sequence...)
		case part.Text != "":
			if bracketedPaste {
				out = append(out, BracketPaste(part.Text)...)
			} else {
				out = append(out, part.Text...)
			}
		default:
			return nil, fmt.Errorf("%w: part %d is empty", ErrInvalidInput, i)
		}
	}
	return out, nil
}

// KeySequence is the byte sequence a terminal sends for a named key, in
// application cursor mode when appCursor is set. A rex run sends the key as a
// key press and records these bytes as what was sent.
func KeySequence(name string, appCursor bool) (string, bool) {
	cursor := func(final string) string {
		if appCursor {
			return "\x1bO" + final
		}
		return "\x1b[" + final
	}
	switch name {
	case "Enter":
		return "\r", true
	case "Space":
		// A key, never a paste: a program in bracketed paste reads a pasted
		// space as text, not as the press that toggles or pages.
		return " ", true
	case "Tab":
		return "\t", true
	case "Escape":
		return "\x1b", true
	case "Backspace":
		return "\x7f", true
	case "Delete":
		return "\x1b[3~", true
	case "Up":
		return cursor("A"), true
	case "Down":
		return cursor("B"), true
	case "Right":
		return cursor("C"), true
	case "Left":
		return cursor("D"), true
	case "Home":
		return cursor("H"), true
	case "End":
		return cursor("F"), true
	case "PageUp":
		return "\x1b[5~", true
	case "PageDown":
		return "\x1b[6~", true
	}
	if letter, ok := strings.CutPrefix(name, "C-"); ok && len(letter) == 1 && letter[0] >= 'a' && letter[0] <= 'z' {
		return string(rune(letter[0] - 'a' + 1)), true
	}
	return "", false
}

// Wait reasons a terminal reports (ADR 0137 §3), and the program's report
// (ADR 26-11-04-204 §5).
const (
	WaitQuiet   = "quiet"
	WaitExit    = "exit"
	WaitTimeout = "timeout"
	WaitProgram = "program"
)

// noteOutputLocked records that the program just wrote output, and wakes
// anything waiting on the terminal. Called with r.mu held.
func (r *Runtime) noteOutputLocked() {
	r.outputAt = time.Now().UTC()
	r.signalActivityLocked()
}

// NoteInput records that the terminal was just written to. Input restarts a
// quiet period like output does: a program that was typed to has not yet had
// its chance to answer.
func (r *Runtime) NoteInput() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inputAt = time.Now().UTC()
	r.signalActivityLocked()
}

// NoteSent records that the input route is about to write to the terminal,
// for a wait to count from (ADR 26-11-04-204 §4). It is stamped before the
// write, so whatever the input causes is reported after it.
func (r *Runtime) NoteSent() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sentAt = time.Now().UTC()
}

func (r *Runtime) signalActivityLocked() {
	if r.activitySignal != nil {
		close(r.activitySignal)
	}
	r.activitySignal = make(chan struct{})
}

// ProgramMatch is a program status a wait ends on: a state, and for blocked
// optionally the kind. An empty Kind matches any kind.
type ProgramMatch struct {
	State programstatus.State `json:"state"`
	Kind  programstatus.Kind  `json:"kind,omitempty"`
}

// Holds reports whether status is one m matches.
func (m ProgramMatch) Holds(status programstatus.Status) bool {
	return status.State == m.State && (m.Kind == "" || status.Kind == m.Kind)
}

// Await is what a terminal wait asks of the runtime: what to wait for, and
// the point it counts from.
type Await struct {
	// Since is the point the wait counts from: quiet is measured from no
	// earlier than it, and only a report after it counts. Zero is the call.
	Since time.Time
	// Quiet is how long the terminal must go without output or input; zero
	// waits on no quiet.
	Quiet time.Duration
	// Program is the program statuses to end on, matched against the
	// effective status (ADR 26-10-16-424 §3) after a report past Since.
	Program []ProgramMatch
	// Done ends the wait as an exit when it closes, whatever else it waits
	// for: a terminal whose program has exited neither goes quiet nor reports
	// again in any way that answers a wait. Nil waits on no exit.
	Done <-chan struct{}
}

// AwaitResult is what a wait ended on: its reason, and for a program status
// the status that held.
type AwaitResult struct {
	Reason  string
	Program *programstatus.Status
}

// AwaitView is what a terminal wait reads of a run each time it looks.
type AwaitView struct {
	// Activity is when the terminal last had output or input; zero for
	// neither.
	Activity time.Time
	// Status is the program's effective status, when it reports one.
	Status    programstatus.Status
	HasStatus bool
	// Changed closes on the next output, input or report.
	Changed <-chan struct{}
}

// Await blocks until one of what w names holds, done closes, or ctx ends,
// and says which (ADR 0137 §3, ADR 26-11-04-204 §§4-5): Wait over the
// shim's emulator.
//
// Every report arrives as output, which wakes this: Observe signals under the
// lock it feeds the emulator under, so the status read after the wake has the
// report in it.
func (r *Runtime) Await(ctx context.Context, w Await) AwaitResult {
	return Wait(ctx, w, func(withStatus bool) AwaitView {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.activitySignal == nil {
			r.activitySignal = make(chan struct{})
		}
		view := AwaitView{Changed: r.activitySignal}
		for _, at := range []time.Time{r.outputAt, r.inputAt} {
			if at.After(view.Activity) {
				view.Activity = at
			}
		}
		if withStatus && r.screen != nil {
			r.runScreenLocked(func(screen *screenBuffer) {
				view.Status, view.HasStatus = screen.programStatusNow()
			})
		}
		return view
	})
}

// Wait is a terminal wait's rules, over whichever runtime holds the run: the
// shim's emulator, or the agent's view of a rex run. look reads the run
// each time the wait looks, with its program status when withStatus.
//
// Done closed is answered ahead of quiet, so a terminal that has exited never
// reads as one gone quiet.
//
// Quiet starts no earlier than w.Since, or the call when it is zero: output
// from before it says nothing about whether the program has answered what it
// was just sent. A program status counts only from a report after the same
// point, so a state that held before the input does not end the wait, and a
// working or blocked one holds quiet off. A foreground job can leave without
// writing anything, so a suppressed quiet wait also looks again each second
// for that job to leave.
func Wait(ctx context.Context, w Await, look func(withStatus bool) AwaitView) AwaitResult {
	since := w.Since
	if since.IsZero() {
		since = time.Now().UTC()
	}
	for {
		view := look(w.Quiet > 0 || len(w.Program) > 0)
		last := since
		if view.Activity.After(last) {
			last = view.Activity
		}
		var held *programstatus.Status
		quiet := w.Quiet
		if view.HasStatus {
			status := view.Status
			if status.State == programstatus.Working || status.State == programstatus.Blocked {
				quiet = 0
			}
			if status.ReportedAt.After(since) {
				for _, match := range w.Program {
					if match.Holds(status) {
						held = &status
						break
					}
				}
			}
		}
		remaining := time.Until(last.Add(quiet))
		if held != nil {
			return AwaitResult{Reason: WaitProgram, Program: held}
		}
		select {
		case <-w.Done:
			return AwaitResult{Reason: WaitExit}
		default:
		}

		var timer *time.Timer
		var quietTimer <-chan time.Time
		if w.Quiet > 0 {
			if quiet == 0 {
				remaining = time.Second
			} else if remaining <= 0 {
				return AwaitResult{Reason: WaitQuiet}
			}
			timer = time.NewTimer(remaining)
			quietTimer = timer.C
		}
		reason := ""
		select {
		case <-w.Done:
			reason = WaitExit
		case <-ctx.Done():
			reason = WaitTimeout
		case <-quietTimer:
			// Recheck the latest output and report.
		case <-view.Changed:
		}
		if timer != nil {
			timer.Stop()
		}
		if reason != "" {
			return AwaitResult{Reason: reason}
		}
	}
}

// pasteEnd is the marker that closes a bracketed paste.
const pasteEnd = "\x1b[201~"

// BracketPaste wraps text in bracketed-paste markers, with every end marker
// inside it taken out first: one left in would end the paste early and run
// the rest as typed.
//
// Taking a marker out can join its two sides into another ("\x1b[20" +
// "\x1b[201~" + "1~" leaves "\x1b[201~"), so the text is stripped until none
// is left, in one linear scan rather than a pass per layer, which would be
// quadratic in a long paste. The output is built a byte at a time and holds no
// marker before each byte goes on, so a marker can only form at its tail, and
// is cut there as it does (termpane's stripPasteMarkers does the same).
func BracketPaste(text string) string {
	out := make([]byte, 0, len(text)+2*len(pasteEnd))
	out = append(out, "\x1b[200~"...)
	start := len(out)
	for i := 0; i < len(text); i++ {
		out = append(out, text[i])
		if n := len(out) - len(pasteEnd); n >= start && string(out[n:]) == pasteEnd {
			out = out[:n]
		}
	}
	return string(append(out, pasteEnd...))
}
