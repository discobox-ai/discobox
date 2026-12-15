package cli

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

// statusLine is one line of "what is happening right now" on a stream that is
// about to be used for something else.
//
// On a terminal it rewrites in place, so a wait that passes through six phases
// costs one line rather than six, and clearing it leaves the stream exactly as
// it was found — which matters because the next thing written to it is usually
// a full-screen terminal session.
//
// Off a terminal it appends each distinct line instead. A run in CI has no
// cursor to move and every reason to keep the record of what the wait was
// spent on.
//
// On a terminal it also carries a spinner and the window's colors. Every wait
// long enough to narrate is long enough to be mistaken for a hang, and the
// phase text alone does not answer that: a server migrating a large database
// reports "migrating the database" once and then says nothing for a minute. The
// spinner is the part that keeps moving. The colors are the window's rather than
// this file's because a single command draws both — `discobox attach` launches a
// server, narrates that on this line, then narrates the discobox it is waiting
// for on another — and two accents for the same idea reads as two different
// things happening.
type statusLine struct {
	out io.Writer
	tty bool
	// color is whether the stream will show any, decided once. A terminal
	// without it still gets the spinner: the glyph is the liveness signal, and
	// the paint is decoration on top of it.
	color bool

	mu sync.Mutex
	// shown is whether a line is currently drawn and needs erasing.
	shown bool
	// done makes a late set a no-op. The narration runs in its own goroutine
	// and is canceled rather than joined, so a report can arrive after the
	// caller has taken the stream back; writing it then would leave text on a
	// line the caller believes it cleared.
	done bool
	// text is what the line currently says, kept so the spinner can redraw it
	// between reports rather than only on the change of one.
	text string
	// frame is where the spinner has got to.
	frame int
	// ticking is whether the spinner goroutine is running. It starts on the
	// first line drawn rather than at construction, so a wait that turns out to
	// be short enough never to draw costs no goroutine at all.
	ticking bool
	// suspended is the line held down while something else has the stream: a
	// question that draws its own screen on it. The wait carries on and the
	// reports keep landing — they are what the line says when it comes back —
	// but nothing is drawn until it does. See suspend.
	suspended bool
	stop      chan struct{}
	// detail is the rows drawn under the line on a terminal: the items a
	// wait on provisioning waits for, and the last lines of their log (ADR
	// 26-11-25-752 §7), each cut to the terminal's width as it is drawn, so
	// a resize is drawn at the new width. rows is how many rows are drawn
	// now, the line's own included, so erasing takes every one of them back
	// down: a row is never wider than the terminal, or it would wrap onto
	// one erase does not count.
	detail []string
	rows   int
}

// maxStatusDetail bounds the rows drawn under a status line, and a terminal
// too short for them gets fewer: the block is redrawn in place, and a row
// scrolled off the top could not be erased.
const maxStatusDetail = 10

// The spinner is the braille cycle, in the window's own gold, and the text is
// the amber the window paints its busy line in (`tui.colWarn`). Held as
// 256-color indices for the same reason the window holds them that way.
const (
	statusSpinnerColor = "220"
	statusTextColor    = "214"
	// spinnerInterval is fast enough to read as motion and slow enough that the
	// line is not the most eye-catching thing on a screen it shares with a
	// command's own output.
	statusSpinnerInterval = 90 * time.Millisecond
)

var statusSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// newStatusLine draws on out, in color as --color says (ADR 26-11-04-204 §1).
func newStatusLine(out io.Writer, color colorWhen) *statusLine {
	tty := isTerminalStream(out)
	return &statusLine{
		out:   out,
		tty:   tty,
		color: tty && color.colors(out),
		stop:  make(chan struct{}),
	}
}

// streamHasColor reports whether this stream will show color. NO_COLOR is
// honored here rather than checked for directly: colorprofile reads it, per
// no-color.org, along with everything else that decides a profile.
//
// Detected against the stream the line is drawn on rather than against stdout,
// because a status line goes to stderr and the two can be redirected apart.
func streamHasColor(out io.Writer) bool {
	return colorprofile.Detect(out, os.Environ()) > colorprofile.ASCII
}

// set replaces what the line says.
func (l *statusLine) set(text string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return
	}
	// Folded to one line here and cut to the terminal's width as it is
	// drawn, at the width it has then.
	text = oneLine(text, 0)
	if !l.tty {
		// A phase still under way is reported again on the server's heartbeat
		// (pkg/requestprogress); a log gets each phase once, and again only
		// after it ended or another took its place.
		if text != "" && text != l.text {
			fmt.Fprintln(l.out, text)
		}
		l.text = text
		return
	}
	if text == "" {
		return
	}
	l.text = text
	// A report that arrives while something else has the stream is remembered
	// rather than drawn: it is what the line will say when it comes back.
	if l.suspended {
		return
	}
	l.draw()
	l.startSpinner()
}

// textWidth is how much room the message has, which on a terminal is the row
// less what the spinner and its separating space occupy. Passing the whole
// width would let a line that exactly fits the row spill onto the next one once
// the spinner was prepended, and \r\x1b[K cannot erase a row the cursor has
// already left.
func (l *statusLine) textWidth(width int) int {
	if width <= 0 || !l.tty {
		return width
	}
	return max(width-lipgloss.Width(statusSpinnerFrames[0])-1, 1)
}

// draw writes the current line, and the rows of detail under it. The caller
// holds the mutex.
//
// Erase before writing rather than after: a shorter line must not leave the
// tail of a longer one behind it.
//
// A terminal whose width is unknown gets the line alone: a row of detail
// that cannot be cut to the width may wrap, and erase would leave what
// wrapped behind.
func (l *statusLine) draw() {
	if l.rows > 1 {
		l.erase()
	}
	width := terminalWidth(l.out)
	var block strings.Builder
	block.WriteString("\r\x1b[K")
	block.WriteString(l.render(oneLine(l.text, l.textWidth(width))))
	rows := 1
	if width > 0 {
		for _, row := range l.detail {
			block.WriteString("\n\r\x1b[K")
			block.WriteString(oneLineKeepingIndent(row, width))
			rows++
		}
	}
	fmt.Fprint(l.out, block.String())
	l.shown, l.rows = true, rows
}

// erase takes the rows back down, leaving the cursor at the start of the
// first. The caller holds the mutex.
func (l *statusLine) erase() {
	if !l.shown {
		return
	}
	if l.rows > 1 {
		fmt.Fprintf(l.out, "\x1b[%dA\r\x1b[J", l.rows-1)
	} else {
		fmt.Fprint(l.out, "\r\x1b[K")
	}
	l.shown, l.rows = false, 0
}

// setDetail replaces the rows drawn under the line, on a terminal; off one
// there are none, so a script's stream gets the line's reports alone. Each
// row is one row of the terminal, and what is drawn is bounded by
// maxStatusDetail and the terminal's height. The rows are text a discobox
// may have written: the caller escapes them.
func (l *statusLine) setDetail(rows []string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done || !l.tty {
		return
	}
	limit := maxStatusDetail
	if height := terminalHeight(l.out); height > 0 {
		limit = min(limit, height-2)
	}
	if len(rows) > limit {
		rows = rows[len(rows)-max(limit, 0):]
	}
	l.detail = slices.Clone(rows)
	if l.shown && !l.suspended {
		l.draw()
	}
}

// oneLineKeepingIndent is oneLine for a row whose leading spaces are part of
// how it is drawn, as long as the width leaves room for them.
func oneLineKeepingIndent(text string, width int) string {
	indent := len(text) - len(strings.TrimLeft(text, " "))
	if width > 0 && indent >= width-1 {
		return oneLine(text, width)
	}
	return strings.Repeat(" ", indent) + oneLine(text, width-indent)
}

// print writes a line that stays, above the one being rewritten in place: the
// row this owns is erased, the text is written where the scrollback keeps it,
// and the status line is drawn again underneath.
//
// It is how anything else says something on this stream while a wait is being
// narrated. Writing to the stream directly instead writes into the row this
// line owns, and the result is the report with the spinner glued to the front
// of it — "⠧ preparing sourcesource x: /home/ada/src/x".
//
// Once the line is cleared it prints nothing: the caller has taken the
// stream back, and a late report from a narration still winding down would
// land in whatever it draws next.
func (l *statusLine) print(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return
	}
	text := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	l.erase()
	fmt.Fprint(l.out, text)
	if l.suspended || !l.tty || l.text == "" {
		return
	}
	l.draw()
	l.startSpinner()
}

// suspend hands the stream to something that draws on it itself — a question
// with its own screen — and returns what takes it back. The wait is not over,
// so this is not clear: reports keep arriving while the line is down, and what
// the last one said is what comes back.
//
// The returned func is safe to call more than once, and a line already
// suspended or already cleared returns one that does nothing.
func (l *statusLine) suspend() func() {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done || l.suspended {
		return func() {}
	}
	l.suspended = true
	l.erase()
	return sync.OnceFunc(l.resume)
}

// resume draws the line again after a suspend, saying whatever the last report
// left. A line cleared while it was down stays down: clearing is final.
func (l *statusLine) resume() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.suspended = false
	if l.done || !l.tty || l.text == "" {
		return
	}
	l.draw()
	l.startSpinner()
}

// render is the styled line saying text, or the plain text where there is
// nothing to style it with. The caller holds the mutex.
func (l *statusLine) render(text string) string {
	spinner := statusSpinnerFrames[l.frame%len(statusSpinnerFrames)]
	if !l.color {
		return spinner + " " + text
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(statusSpinnerColor)).Render(spinner) +
		" " + lipgloss.NewStyle().Foreground(lipgloss.Color(statusTextColor)).Render(text)
}

// startSpinner begins advancing the glyph, once. The caller holds the mutex.
func (l *statusLine) startSpinner() {
	if l.ticking {
		return
	}
	l.ticking = true
	go l.spin()
}

// spin redraws the line on a beat until it is cleared. It writes nothing of its
// own: everything it draws is the text the last report left, so a spinner that
// outlives its caller by a tick cannot invent a line.
func (l *statusLine) spin() {
	ticker := time.NewTicker(statusSpinnerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			l.mu.Lock()
			if l.done || l.suspended || !l.shown {
				// The line is down. This goroutine lets go of the spinner so
				// that whoever puts the line back can start one again; while
				// it is down there is nothing to animate.
				l.ticking = false
				l.mu.Unlock()
				return
			}
			l.frame++
			l.draw()
			l.mu.Unlock()
		}
	}
}

// oneLine makes text that occupies exactly one terminal row.
//
// What arrives here is not always one line. A failure reported by a pool host
// is quoted verbatim, and those carry embedded newlines; a pull that names an
// image, a size and a layer count is simply long. Either one breaks a line that
// is rewritten in place, and in the same way: \r\x1b[K erases the row the
// cursor is on, so every row the text spilled onto is left on the screen for
// good — under whatever the caller drew next, which is the point at which the
// caller believed it had a clean stream.
//
// Folding whitespace rather than cutting at the first newline, because the
// interesting half of "connect to guest port 3002:\n  <detail>" is the half
// after the break.
func oneLine(text string, width int) string {
	text = strings.Join(strings.Fields(text), " ")
	if width <= 0 {
		return text
	}
	// One column short of the width: writing the last cell of a row leaves the
	// cursor there or on the next row depending on the terminal, and a status
	// line cannot afford to be unsure which row it is on. Counted in cells,
	// not runes: a wide rune (CJK, most emoji) is two of them, and a row cut
	// by runes would wrap.
	limit := max(width-1, 1)
	if lipgloss.Width(text) <= limit {
		return text
	}
	return ansi.Truncate(text, limit, "…")
}

// clear takes the line back down and stops the status line from drawing again.
// It is safe to call more than once, and safe to call while a report is racing
// it.
func (l *statusLine) clear() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done {
		return
	}
	l.done = true
	// Closed under the mutex the spinner takes before it draws, so the goroutine
	// cannot be part way through a draw that lands after the erase below.
	close(l.stop)
	l.erase()
}

// noteFunc is where one line about something done on the caller's behalf goes:
// which SSH key was enrolled, which ssh_config was written, where a declared
// source came from.
//
// Work that produces those takes one of these rather than writing to a stream,
// because which screen is listening differs by caller and the work cannot tell
// from where it runs. A command the user typed prints them; a run on its way to
// a full-screen terminal narrates them on its status line; the launcher puts
// them on its busy line and lets nothing through to the terminal at all.
// Written to a stream directly they land on whichever of those owns the screen,
// which is how "wrote …/config" ends up drawn across a window's frame.
//
// The format carries no trailing newline: a sink that keeps lines adds one, and
// a sink that rewrites a row cannot have one.
type noteFunc func(format string, args ...any)

// printedNotes keeps each note, one line each, where the command's own
// reporting goes. It is what a command the user typed uses: they asked for the
// work, so what it did is theirs to read afterwards.
func printedNotes(out io.Writer) noteFunc {
	return func(format string, args ...any) {
		fmt.Fprintf(out, format+"\n", args...)
	}
}

// note says something done on the caller's behalf on the row this line owns,
// where the next report replaces it and clear takes it away.
//
// It is print's counterpart, and what the caller does with the stream next is
// what decides between them. A command that returns to a shell prints: the line
// is worth keeping and the scrollback is where it is kept. A command that hands
// the terminal to a full-screen program — every run that ends in an attach —
// cannot keep anything, because a line above that program is content it never
// drew and will not redraw, and it notes instead.
//
// Off a terminal there is no row to rewrite and set appends, so a run in CI
// keeps the record either way.
func (l *statusLine) note(format string, args ...any) {
	l.set(fmt.Sprintf(format, args...))
}
