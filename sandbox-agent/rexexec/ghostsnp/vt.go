package ghostsnp

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// VT draws the snapshot as the bytes that repaint a terminal of its size:
// the scrollback and screen, the alternate screen on top of it when the
// program is there, and the state the program's next output depends on
// (modes, margins, tab stops, cursor, pen, character sets, keyboard
// protocol), then whatever the program had left unfinished.
//
// The colors a program redefined (OSC 4, 10, 11) are not restored: the
// terminal drawn on keeps its own.
func (s *Snapshot) VT() []byte {
	p := painter{snapshot: s}
	p.paint()
	return []byte(p.out.String())
}

// maxString bounds a title, a directory or a link a repaint carries, as a
// terminal truncates them.
const maxString = 2048

type painter struct {
	snapshot *Snapshot
	out      strings.Builder
	// style and link are what the terminal was last told to draw with.
	style Style
	link  *Hyperlink
}

func (p *painter) esc(format string, args ...any) { fmt.Fprintf(&p.out, format, args...) }

func (p *painter) paint() {
	s := p.snapshot
	// Whatever a repaint before this one, or a sequence cut off part way,
	// left behind is undone first: the drawing below counts on a terminal
	// that wraps, has no margins and draws plain ASCII.
	p.out.WriteString("\x18\x1b[?1049l\x1b[m\x1b(B\x1b)B\x0f\x1b[?6l\x1b[?69l\x1b[r\x1b[?7h\x1b[4l")
	if title := clean(s.Title); title != "" {
		p.esc("\x1b]2;%s\a", title)
	}
	if pwd := clean(s.Pwd); pwd != "" {
		p.esc("\x1b]7;%s\a", pwd)
	}

	p.out.WriteString("\x1b[H\x1b[2J\x1b[3J")
	primary := &s.Primary
	p.rows(append(append([]Row(nil), primary.History...), primary.Active...))
	p.saved(primary.Saved)
	screen := primary
	if s.Alternate {
		screen = s.AltScreen
		// Entering with 1049 saves the primary screen's cursor, to be
		// restored when the program leaves: it is put where the program
		// left it first.
		x, y := primary.CursorX, primary.CursorY
		if primary.Saved != nil {
			x, y = primary.Saved.X, primary.Saved.Y
		}
		p.kitty(primary.KittyFlags)
		p.cursorTo(x, y)
		p.esc("\x1b[?%dh", p.altMode())
		p.out.WriteString("\x1b[H\x1b[2J")
		p.rows(screen.Active)
		p.saved(screen.Saved)
	}

	p.tabStops()
	p.margins()
	p.modes()
	p.cursorShape(screen)
	p.kitty(screen.KittyFlags)
	if s.ModifyOtherKeys {
		p.out.WriteString("\x1b[>4;2m")
	} else {
		p.out.WriteString("\x1b[>4;0m")
	}
	p.cursor(screen)
	p.pen(screen.Pen, screen.Charsets, screen.Hyperlink)
	if s.Mode(ModeInsert) {
		p.out.WriteString("\x1b[4h")
	}
	if s.Mode(ModeCursorVisible) {
		p.out.WriteString("\x1b[?25h")
	} else {
		p.out.WriteString("\x1b[?25l")
	}
	p.out.Write(s.Continuation)
}

// altMode is the mode the program entered the alternate screen with.
func (p *painter) altMode() int {
	switch {
	case p.snapshot.Mode(ModeAltScreenSaveCursor):
		return 1049
	case p.snapshot.Mode(ModeAltScreen):
		return 1047
	case p.snapshot.Mode(ModeAltScreenLegacy):
		return 47
	}
	return 1049
}

// rows draws rows from the cursor down. A row whose text continues on the
// next is left for the terminal to wrap, so it reflows and copies as one
// line.
func (p *painter) rows(rows []Row) {
	cols := p.snapshot.Cols
	for i, row := range rows {
		wraps := row.Wrap && i+1 < len(rows) && printable(rows[i+1])
		col := 0
		cells := row.Cells[:min(len(row.Cells), cols)]
		for x := 0; x < len(cells); x++ {
			cell := cells[x]
			if cell.Width == SpacerTail || cell.Width == SpacerHead {
				continue
			}
			if cell.erased() {
				n := 1
				for x+1 < len(cells) && cells[x+1].erased() && cells[x+1].Style == cell.Style {
					x++
					n++
				}
				// The last of a row that wraps is written below.
				if wraps && col+n >= cols {
					break
				}
				p.erase(cell.Style, n)
				col += n
				continue
			}
			p.cell(cell)
			width := 1
			if cell.Width == Wide {
				width = 2
			}
			col += width
			// A terminal that measures this text otherwise is put back in
			// step. Not at the last column, where moving would lose the
			// wrap.
			if (cell.Rune > 0x7f || len(cell.Extra) > 0) && col < cols {
				p.esc("\x1b[%dG", col+1)
			}
		}
		spacer := len(cells) > 0 && cells[len(cells)-1].Width == SpacerHead
		if wraps {
			// The row is filled to its end, which is what makes the next
			// character wrap; before a wide one that did not fit, that
			// character does it.
			end := cols
			if spacer {
				end = cols - 1
			}
			if col < end {
				p.plain()
				p.out.WriteString(strings.Repeat(" ", end-col))
			}
			continue
		}
		p.plain()
		if col < cols {
			// A line the terminal scrolled in under a color is cleared to
			// the default past the row's text.
			p.out.WriteString("\x1b[K")
		}
		if i+1 < len(rows) {
			p.out.WriteString("\r\n")
		}
	}
}

// printable reports whether drawing a row starts with a character, which is
// what wraps the row above it.
func printable(row Row) bool { return len(row.Cells) > 0 && !row.Cells[0].erased() }

// erased reports a cell no text was written to: blank, or filled with a
// background by an erase.
func (c Cell) erased() bool {
	return c.Rune == 0 && c.Link == nil && c.Width == Narrow && c.Style == Style{Background: c.Style.Background}
}

// erase passes over n cells no text was written to, filling them with their
// background if they have one, so they still read as unwritten.
func (p *painter) erase(style Style, n int) {
	if style != (Style{}) {
		p.setLink(nil)
		p.setStyle(style)
		p.esc("\x1b[%dX", n)
	}
	p.esc("\x1b[%dC", n)
}

// plain returns to the default style and no link.
func (p *painter) plain() {
	p.setLink(nil)
	p.setStyle(Style{})
}

func (p *painter) cell(cell Cell) {
	p.setStyle(cell.Style)
	p.setLink(cell.Link)
	p.out.WriteRune(printRune(cell.Rune))
	for _, r := range cell.Extra {
		if r >= 0x20 && utf8.ValidRune(r) {
			p.out.WriteRune(r)
		}
	}
}

// printRune is what a cell's rune draws as: a space for none, and for one a
// terminal would act on rather than show.
func printRune(r rune) rune {
	switch {
	case r < 0x20 || (r >= 0x7f && r < 0xa0):
		return ' '
	case !utf8.ValidRune(r):
		return utf8.RuneError
	}
	return r
}

func (p *painter) setStyle(style Style) {
	if style == p.style {
		return
	}
	p.style = style
	p.out.WriteString(sgr(style))
}

func (p *painter) setLink(link *Hyperlink) {
	if link == p.link || (link != nil && p.link != nil && *link == *p.link) {
		return
	}
	p.link = link
	if link == nil {
		p.out.WriteString("\x1b]8;;\x1b\\")
		return
	}
	params := ""
	if id := clean(link.ID); id != "" && !strings.ContainsAny(id, ";:") {
		params = "id=" + id
	}
	p.esc("\x1b]8;%s;%s\x1b\\", params, clean(link.URI))
}

// sgr sets a style from whatever was set before.
func sgr(s Style) string {
	params := []string{"0"}
	for _, attr := range []struct {
		on   bool
		code string
	}{
		{s.Bold, "1"}, {s.Faint, "2"}, {s.Italic, "3"}, {s.Blink, "5"}, {s.Inverse, "7"},
		{s.Invisible, "8"}, {s.Strikethrough, "9"}, {s.Overline, "53"},
	} {
		if attr.on {
			params = append(params, attr.code)
		}
	}
	switch s.Underline {
	case UnderlineNone:
	case UnderlineSingle:
		params = append(params, "4")
	default:
		params = append(params, "4:"+strconv.Itoa(int(s.Underline)))
	}
	params = appendColor(params, s.Foreground, 30)
	params = appendColor(params, s.Background, 40)
	switch s.UnderlineColor.Kind {
	case ColorDefault:
	case ColorPalette:
		params = append(params, fmt.Sprintf("58;5;%d", s.UnderlineColor.Index))
	case ColorRGB:
		c := s.UnderlineColor
		params = append(params, fmt.Sprintf("58;2;%d;%d;%d", c.R, c.G, c.B))
	}
	return "\x1b[" + strings.Join(params, ";") + "m"
}

// appendColor adds the parameters that set a foreground (base 30) or
// background (base 40) color.
func appendColor(params []string, c Color, base int) []string {
	switch {
	case c.Kind == ColorPalette && c.Index < 8:
		return append(params, strconv.Itoa(base+int(c.Index)))
	case c.Kind == ColorPalette && c.Index < 16:
		return append(params, strconv.Itoa(base+60+int(c.Index)-8))
	case c.Kind == ColorPalette:
		return append(params, fmt.Sprintf("%d;5;%d", base+8, c.Index))
	case c.Kind == ColorRGB:
		return append(params, fmt.Sprintf("%d;2;%d;%d;%d", base+8, c.R, c.G, c.B))
	}
	return params
}

// clean is a string safe inside a control string: up to its first control
// character, and no longer than maxString.
func clean(s string) string {
	if i := strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r < 0xa0) }); i >= 0 {
		s = s[:i]
	}
	if len(s) > maxString {
		s = strings.ToValidUTF8(s[:maxString], "")
	}
	return s
}

// cursorTo moves to a zero-based position on the whole screen.
func (p *painter) cursorTo(x, y int) { p.esc("\x1b[%d;%dH", y+1, x+1) }

// saved restores what DECSC saved, by saving it again.
func (p *painter) saved(saved *SavedCursor) {
	if saved == nil {
		return
	}
	p.cursorTo(saved.X, saved.Y)
	p.pen(saved.Pen, saved.Charsets, nil)
	p.out.WriteString("\x1b7")
	p.pen(Style{}, Charsets{}, nil)
}

// pen sets what the next characters are drawn with.
func (p *painter) pen(style Style, charsets Charsets, link *Hyperlink) {
	p.setStyle(style)
	p.setLink(link)
	finals := map[Charset]byte{CharsetUTF8: 'B', CharsetASCII: 'B', CharsetBritish: 'A', CharsetDECSpecial: '0'}
	for i, intermediate := range []byte{'(', ')', '*', '+'} {
		// All four are said, so a repaint undoes what one before it
		// selected.
		p.out.Write([]byte{0x1b, intermediate, finals[charsets.G[i]]})
	}
	switch charsets.GL {
	case 0:
		p.out.WriteByte(0x0f)
	case 1:
		p.out.WriteByte(0x0e)
	case 2:
		p.out.WriteString("\x1bn")
	case 3:
		p.out.WriteString("\x1bo")
	}
}

// tabInterval is how far apart a terminal's tab stops start out.
const tabInterval = 8

func (p *painter) tabStops() {
	stops := p.snapshot.TabStops
	standard := true
	for x, set := range stops {
		if set != (x > 0 && x%tabInterval == 0) {
			standard = false
			break
		}
	}
	if standard {
		return
	}
	p.out.WriteString("\x1b[3g")
	for x, set := range stops {
		if set {
			p.esc("\x1b[1;%dH\x1bH", x+1)
		}
	}
}

func (p *painter) margins() {
	s := p.snapshot
	if s.ScrollTop != 0 || s.ScrollBottom != s.Rows-1 {
		p.esc("\x1b[%d;%dr", s.ScrollTop+1, s.ScrollBottom+1)
	}
	if s.Mode(ModeLeftRightMargin) {
		p.esc("\x1b[?69h\x1b[%d;%ds", s.ScrollLeft+1, s.ScrollRight+1)
	}
}

// modes restores the modes that change what the terminal sends or how it
// draws what comes next.
func (p *painter) modes() {
	s := p.snapshot
	// Said either way: a client reconnecting may hold what the program has
	// since turned off. Everything off is written before anything on, because
	// the mouse modes share one setting in a terminal: turning any tracking
	// mode or encoding off turns off whichever one is on.
	private := []struct {
		mode Mode
		code int
	}{
		{ModeCursorKeys, 1}, {ModeReverseColors, 5}, {ModeMouseX10, 9}, {ModeReverseWrap, 45},
		{ModeMouseNormal, 1000}, {ModeMouseButton, 1002}, {ModeMouseAny, 1003}, {ModeFocusEvent, 1004},
		{ModeMouseUTF8, 1005}, {ModeMouseSGR, 1006}, {ModeMouseURxvt, 1015}, {ModeMouseSGRPixels, 1016},
		{ModeBracketedPaste, 2004},
	}
	for _, m := range private {
		if !s.Mode(m.mode) {
			p.esc("\x1b[?%dl", m.code)
		}
	}
	for _, m := range private {
		if s.Mode(m.mode) {
			p.esc("\x1b[?%dh", m.code)
		}
	}
	if s.Mode(ModeLinefeed) {
		p.out.WriteString("\x1b[20h")
	} else {
		p.out.WriteString("\x1b[20l")
	}
	if !s.Mode(ModeWraparound) {
		p.out.WriteString("\x1b[?7l")
	}
	if s.Mode(ModeKeypadKeys) {
		p.out.WriteString("\x1b=")
	} else {
		p.out.WriteString("\x1b>")
	}
}

// cursorShape sets the shape the program chose (DECSCUSR).
func (p *painter) cursorShape(screen *Screen) {
	if p.snapshot.CursorDefault {
		return
	}
	n := 2
	switch screen.CursorStyle {
	case CursorUnderline:
		n = 4
	case CursorBar:
		n = 6
	}
	if p.snapshot.Mode(ModeCursorBlinking) {
		n--
	}
	p.esc("\x1b[%d q", n)
}

// kitty sets the kitty keyboard protocol's flags, none of them included. It
// sets rather than pushes, so a repaint does not deepen the terminal's stack.
func (p *painter) kitty(flags uint8) {
	p.esc("\x1b[=%d;1u", flags)
}

// cursor puts the cursor where the program left it.
func (p *painter) cursor(screen *Screen) {
	s := p.snapshot
	x, y := screen.CursorX, screen.CursorY
	top, left := 0, 0
	if s.Mode(ModeOrigin) {
		p.out.WriteString("\x1b[?6h")
		top = s.ScrollTop
		if s.Mode(ModeLeftRightMargin) {
			left = s.ScrollLeft
		}
	}
	// A wrap still to come cannot be set, only reached: the last column's
	// character is written again.
	if screen.PendingWrap && y >= 0 && y < len(screen.Active) {
		cells := screen.Active[y].Cells
		at := x
		if at < len(cells) && cells[at].Width == SpacerTail {
			at--
		}
		if at >= 0 && at < len(cells) {
			p.cursorTo(at-left, y-top)
			p.cell(cells[at])
			return
		}
	}
	p.cursorTo(x-left, y-top)
}
