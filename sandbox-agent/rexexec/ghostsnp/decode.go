package ghostsnp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Snapshot is a decoded terminal.
type Snapshot struct {
	Cols, Rows int
	// The scrolling margins, zero-based and inclusive.
	ScrollTop, ScrollBottom int
	ScrollLeft, ScrollRight int
	// Alternate is set while the program is on the alternate screen.
	Alternate bool
	// CursorDefault is set while the program has not chosen a cursor shape.
	CursorDefault   bool
	ModifyOtherKeys bool
	// Modes is the terminal's current modes, a bit each (Mode).
	Modes uint64
	// TabStops marks each column that has one.
	TabStops []bool
	Pwd      string
	Title    string
	// Primary is the screen every terminal has; Alternate is nil for one
	// whose program never used the alternate screen.
	Primary   Screen
	AltScreen *Screen
	// Continuation is what the program wrote that the terminal had read and
	// not yet acted on: the start of an escape sequence or of a UTF-8
	// character, which the output after the snapshot finishes.
	Continuation []byte
}

// Mode is a bit of Snapshot.Modes, in the order the format registers them.
type Mode uint

// The modes a repaint restores.
const (
	ModeInsert              Mode = 1
	ModeLinefeed            Mode = 3
	ModeCursorKeys          Mode = 4
	ModeReverseColors       Mode = 7
	ModeOrigin              Mode = 8
	ModeWraparound          Mode = 9
	ModeMouseX10            Mode = 11
	ModeCursorBlinking      Mode = 12
	ModeCursorVisible       Mode = 13
	ModeReverseWrap         Mode = 15
	ModeAltScreenLegacy     Mode = 16
	ModeKeypadKeys          Mode = 17
	ModeLeftRightMargin     Mode = 19
	ModeMouseNormal         Mode = 20
	ModeMouseButton         Mode = 21
	ModeMouseAny            Mode = 22
	ModeFocusEvent          Mode = 23
	ModeMouseUTF8           Mode = 24
	ModeMouseSGR            Mode = 25
	ModeMouseURxvt          Mode = 27
	ModeMouseSGRPixels      Mode = 28
	ModeAltScreen           Mode = 33
	ModeAltScreenSaveCursor Mode = 35
	ModeBracketedPaste      Mode = 36
)

// Mode reports whether a mode is on.
func (s *Snapshot) Mode(m Mode) bool { return s.Modes&(1<<m) != 0 }

// Screen is one of a terminal's two screens.
type Screen struct {
	// History is the scrollback, oldest first, and Active the screen itself,
	// Snapshot.Rows rows of it.
	History, Active  []Row
	CursorX, CursorY int
	CursorStyle      CursorStyle
	// PendingWrap is set when the next character wraps before it is printed:
	// the cursor is on the last column, which was just written.
	PendingWrap bool
	Pen         Style
	Charsets    Charsets
	// KittyFlags is the kitty keyboard protocol's current flags.
	KittyFlags uint8
	// Saved is the cursor DECSC saved, if it has.
	Saved *SavedCursor
	// Hyperlink is the one open at the cursor, if any.
	Hyperlink *Hyperlink
}

// CursorStyle is a cursor's shape.
type CursorStyle uint8

// The cursor shapes.
const (
	CursorBar CursorStyle = iota
	CursorBlock
	CursorUnderline
	CursorBlockHollow
)

// SavedCursor is what DECSC saved.
type SavedCursor struct {
	X, Y        int
	Pen         Style
	Charsets    Charsets
	PendingWrap bool
	Origin      bool
}

// Charsets are the four character sets selected and which are in use.
type Charsets struct {
	G      [4]Charset
	GL, GR int
}

// Charset is a designated character set.
type Charset uint8

// The character sets.
const (
	CharsetUTF8 Charset = iota
	CharsetASCII
	CharsetBritish
	CharsetDECSpecial
)

// Row is one row of cells.
type Row struct {
	// Wrap is set when the row's text continues on the next row.
	Wrap  bool
	Cells []Cell
}

// Cell is one cell of a row.
type Cell struct {
	// Rune is zero for a cell with no text; Extra holds the rest of a
	// grapheme cluster.
	Rune  rune
	Extra []rune
	Width Width
	Style Style
	Link  *Hyperlink
}

// Width is how many columns a cell's text takes.
type Width uint8

// A wide character takes its cell and a SpacerTail after it. A SpacerHead
// fills the last column of a row that wraps before a wide character.
const (
	Narrow Width = iota
	Wide
	SpacerTail
	SpacerHead
)

// Style is how a cell is drawn.
type Style struct {
	Foreground, Background, UnderlineColor Color
	Bold, Italic, Faint, Blink             bool
	Inverse, Invisible, Strikethrough      bool
	Overline                               bool
	Underline                              Underline
}

// Underline is an underline's kind.
type Underline uint8

// The underlines, numbered as SGR 4's sub-parameter numbers them.
const (
	UnderlineNone Underline = iota
	UnderlineSingle
	UnderlineDouble
	UnderlineCurly
	UnderlineDotted
	UnderlineDashed
)

// Color is a cell's color: the terminal's default, a palette entry, or RGB.
type Color struct {
	Kind    ColorKind
	Index   uint8
	R, G, B uint8
}

// ColorKind says which of a Color's fields hold it.
type ColorKind uint8

// The kinds of color.
const (
	ColorDefault ColorKind = iota
	ColorPalette
	ColorRGB
)

// Hyperlink is an OSC 8 hyperlink.
type Hyperlink struct {
	// ID is the program's id for it; empty when it gave none.
	ID  string
	URI string
}

// Options bounds what Decode keeps.
type Options struct {
	// MaxHistory is the most scrollback rows kept for each screen, the
	// newest of them.
	MaxHistory int
}

// Decode reads one snapshot, through its FINISH record, from src.
func Decode(src io.Reader, opts Options) (*Snapshot, error) {
	r := reader{src: src}
	v, err := r.envelope()
	if err != nil {
		return nil, err
	}
	d := decoder{opts: opts, snapshot: &Snapshot{}}
	for {
		tag, payload, err := r.next()
		if err != nil {
			return nil, err
		}
		if tag == tagFinish {
			break
		}
		// A version this does not decode is still read to its end, so the
		// caller's stream is left at the live output that follows.
		if v != version || d.err != nil {
			continue
		}
		d.record(tag, payload)
	}
	if v != version {
		return nil, fmt.Errorf("%w %d", ErrVersion, v)
	}
	if d.err != nil {
		return nil, fmt.Errorf("decode the snapshot: %w", d.err)
	}
	if err := d.finish(); err != nil {
		return nil, fmt.Errorf("decode the snapshot: %w", err)
	}
	return d.snapshot, nil
}

// screenState is a screen as its records arrive.
type screenState struct {
	present bool
	screen  Screen
	// pages counts the SCREEN's pages still to come, rows holds theirs.
	pages int
	rows  []Row
	// history holds the HISTORY pages, newest first as they arrive, up to
	// the rows asked for.
	history     [][]Row
	historyRows int
}

type decoder struct {
	opts     Options
	snapshot *Snapshot
	terminal bool
	screens  [2]screenState
	// current is the screen whose pages are arriving, and inHistory whether
	// they are its history.
	current   *screenState
	inHistory bool
	err       error
}

func (d *decoder) record(tag uint16, payload []byte) {
	p := &parser{data: payload}
	switch tag {
	case tagTerminal:
		d.decodeTerminal(p)
	case tagScreen:
		d.decodeScreen(p)
	case tagHistory:
		key := p.u16()
		p.u32()
		if key > 1 {
			p.fail("history of screen %d", key)
			break
		}
		d.current, d.inHistory = &d.screens[key], true
	case tagPage:
		d.decodePage(p)
	case tagContinuation:
		d.snapshot.Continuation = append([]byte(nil), payload...)
	case tagReady:
		d.current = nil
	default:
		// Kitty graphics, and whatever a newer format adds: not repainted.
		return
	}
	if d.err == nil {
		d.err = p.err
	}
}

func (d *decoder) decodeTerminal(p *parser) {
	s := d.snapshot
	s.Cols, s.Rows = int(p.u16()), int(p.u16())
	p.skip(8) // size in pixels
	s.ScrollTop, s.ScrollBottom = int(p.u16()), int(p.u16())
	s.ScrollLeft, s.ScrollRight = int(p.u16()), int(p.u16())
	p.skip(1) // status display
	s.Alternate = p.u16() == 1
	p.skip(2) // screen count
	p.skip(4) // the last character printed, for REP
	s.CursorDefault = p.u8() == 1
	p.skip(3) // the default cursor's shape and blink, shell redraw
	s.ModifyOtherKeys = p.u8() == 1
	p.skip(5)         // mouse event and format, shift capture, shape, password input
	s.Modes = p.u64() // current
	p.skip(16)        // saved and default
	p.skip(3 * 8)     // background, foreground and cursor colors
	p.skip(16)        // scrollback limits
	if s.Cols == 0 || s.Rows == 0 {
		p.fail("a terminal of %dx%d", s.Cols, s.Rows)
		return
	}
	stops := p.bytes((s.Cols + 7) / 8)
	s.TabStops = make([]bool, s.Cols)
	for i := range s.TabStops {
		s.TabStops[i] = i/8 < len(stops) && stops[i/8]&(1<<(i%8)) != 0
	}
	p.skip(256 * 3) // the original palette
	mask := p.bytes(32)
	for i := 0; i < 8*len(mask); i++ {
		if mask[i/8]&(1<<(i%8)) != 0 {
			p.skip(3) // a palette override
		}
	}
	s.Pwd = p.str()
	s.Title = p.str()
	d.terminal = true
}

func (d *decoder) decodeScreen(p *parser) {
	key := p.u16()
	if key > 1 {
		p.fail("screen %d", key)
		return
	}
	state := &d.screens[key]
	state.present = true
	state.pages = int(p.u16())
	p.skip(8) // history rows in all
	screen := &state.screen
	screen.CursorX, screen.CursorY = int(p.u16()), int(p.u16())
	screen.CursorStyle = CursorStyle(p.u8())
	flags := p.u8()
	screen.PendingWrap = flags&1 != 0
	screen.Pen = p.style()
	p.skip(4) // the next implicit hyperlink's id
	screen.Charsets = p.charsets()
	p.skip(1) // protected mode
	index := int(p.u8())
	kitty := p.bytes(8)
	if index < len(kitty) {
		screen.KittyFlags = kitty[index]
	}
	p.skip(2) // semantic click
	if p.u8() == 1 {
		saved := &SavedCursor{X: int(p.u16()), Y: int(p.u16()), Pen: p.style()}
		flags := p.u8()
		saved.PendingWrap, saved.Origin = flags&2 != 0, flags&4 != 0
		saved.Charsets = p.charsets()
		screen.Saved = saved
	}
	screen.Hyperlink = p.hyperlink()
	d.current, d.inHistory = state, false
}

func (d *decoder) decodePage(p *parser) {
	state := d.current
	if state == nil {
		p.fail("a page outside a screen")
		return
	}
	if d.inHistory && state.historyRows >= d.opts.MaxHistory {
		return
	}
	columns, rows := int(p.u16()), int(p.u16())
	styleCount, linkCount := int(p.u16()), int(p.u16())
	p.skip(12) // capacities

	styles := map[uint16]Style{}
	for range styleCount {
		if p.err != nil {
			return
		}
		id := p.u16()
		styles[id] = p.style()
	}
	links := map[uint16]*Hyperlink{}
	for range linkCount {
		if p.err != nil {
			return
		}
		id := p.u16()
		links[id] = p.hyperlink()
	}

	out := make([]Row, 0, min(rows, 4096))
	for range rows {
		if p.err != nil {
			return
		}
		flags := p.u8()
		count := int(p.u16())
		if count > columns {
			p.fail("a row of %d cells in %d columns", count, columns)
			return
		}
		size := 1 << ((flags >> 4) & 3)
		cells := p.bytes(count * size)
		if p.err != nil {
			return
		}
		row := Row{Wrap: flags&1 != 0, Cells: make([]Cell, count)}
		for i := range row.Cells {
			cell := &row.Cells[i]
			raw := cells[i*size:]
			switch size {
			case 1:
				cell.Rune = rune(raw[0])
			case 2:
				cell.Rune = rune(binary.LittleEndian.Uint16(raw))
			case 4:
				word := binary.LittleEndian.Uint32(raw)
				setContent(cell, word, styles[uint16(word>>26)])
			default:
				word := binary.LittleEndian.Uint64(raw)
				style := uint16((word >> 26) & 0xffff)
				setContent(cell, uint32(word), styles[style])
				high := uint32(word >> 32)
				cell.Width = Width((high >> 10) & 3)
				cell.Link = links[uint16(high>>16)]
			}
		}
		out = append(out, row)
	}
	graphemes := int(p.u32())
	for range graphemes {
		if p.err != nil {
			return
		}
		y, x := int(p.u16()), int(p.u16())
		extra := make([]rune, int(p.u16()))
		for i := range extra {
			extra[i] = rune(p.u32())
		}
		if y < len(out) && x < len(out[y].Cells) {
			out[y].Cells[x].Extra = extra
		}
	}
	if p.err != nil {
		return
	}
	switch {
	case d.inHistory:
		state.history = append(state.history, out)
		state.historyRows += len(out)
	case state.pages > 0:
		state.pages--
		state.rows = append(state.rows, out...)
	default:
		p.fail("more pages than the screen declares")
	}
}

// setContent reads the low half of a cell's word: what the cell holds, and,
// in a four-byte cell, its style's id too.
func setContent(cell *Cell, word uint32, style Style) {
	content := (word >> 2) & 0xffffff
	cell.Style = style
	switch word & 3 {
	// A codepoint, alone (0) or with a grapheme suffix (1). Ghostty's
	// snapshot.ksy numbers the kinds without the second; its Zig, and rex,
	// count it.
	case 0, 1:
		cell.Rune = rune(content)
	case 2:
		cell.Style.Background = Color{Kind: ColorPalette, Index: uint8(content)}
	case 3:
		cell.Style.Background = Color{Kind: ColorRGB, R: uint8(content), G: uint8(content >> 8), B: uint8(content >> 16)}
	}
}

func (d *decoder) finish() error {
	s := d.snapshot
	if !d.terminal || !d.screens[0].present {
		return errors.New("no terminal or primary screen")
	}
	for key := range d.screens {
		state := &d.screens[key]
		if !state.present {
			continue
		}
		if state.pages != 0 {
			return errors.New("a screen is missing pages")
		}
		// A SCREEN's pages hold the whole active area, and whatever rows of
		// history share its first page.
		rows := state.rows
		split := max(len(rows)-s.Rows, 0)
		screen := state.screen
		screen.Active = rows[split:]
		var history []Row
		for i := len(state.history) - 1; i >= 0; i-- {
			history = append(history, state.history[i]...)
		}
		history = append(history, rows[:split]...)
		if n := len(history) - d.opts.MaxHistory; n > 0 {
			history = history[n:]
		}
		screen.History = history
		if key == 0 {
			s.Primary = screen
		} else {
			s.AltScreen = &screen
		}
	}
	if s.Alternate && s.AltScreen == nil {
		return errors.New("on an alternate screen it does not hold")
	}
	return nil
}

// parser reads a record's payload. A read past its end fails it, and every
// read after a failure reads zero.
type parser struct {
	data []byte
	err  error
}

func (p *parser) fail(format string, args ...any) {
	if p.err == nil {
		p.err = fmt.Errorf(format, args...)
	}
}

func (p *parser) bytes(n int) []byte {
	if p.err != nil || n < 0 || n > len(p.data) {
		p.fail("a record ends early")
		return nil
	}
	out := p.data[:n]
	p.data = p.data[n:]
	return out
}

func (p *parser) skip(n int) { p.bytes(n) }

func (p *parser) u8() uint8 {
	if b := p.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (p *parser) u16() uint16 {
	if b := p.bytes(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (p *parser) u32() uint32 {
	if b := p.bytes(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (p *parser) u64() uint64 {
	if b := p.bytes(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// str reads a string with its length before it.
func (p *parser) str() string {
	n := p.u32()
	if n > maxRecord {
		p.fail("a string of %d bytes", n)
		return ""
	}
	return string(p.bytes(int(n)))
}

func (p *parser) color() Color {
	b := p.bytes(4)
	if b == nil {
		return Color{}
	}
	switch ColorKind(b[0]) {
	case ColorPalette:
		return Color{Kind: ColorPalette, Index: b[1]}
	case ColorRGB:
		return Color{Kind: ColorRGB, R: b[1], G: b[2], B: b[3]}
	}
	return Color{}
}

func (p *parser) style() Style {
	s := Style{Foreground: p.color(), Background: p.color(), UnderlineColor: p.color()}
	flags := p.u16()
	p.skip(2) // reserved
	s.Bold, s.Italic, s.Faint, s.Blink = flags&1 != 0, flags&2 != 0, flags&4 != 0, flags&8 != 0
	s.Inverse, s.Invisible, s.Strikethrough, s.Overline = flags&16 != 0, flags&32 != 0, flags&64 != 0, flags&128 != 0
	s.Underline = Underline((flags >> 8) & 7)
	return s
}

func (p *parser) charsets() Charsets {
	raw := p.u16()
	var c Charsets
	for i := range c.G {
		c.G[i] = Charset((raw >> (2 * i)) & 3)
	}
	c.GL, c.GR = int((raw>>8)&3), int((raw>>10)&3)
	return c
}

// hyperlink reads a hyperlink, nil for none.
func (p *parser) hyperlink() *Hyperlink {
	switch kind := p.u8(); kind {
	case 0:
		return nil
	case 1:
		p.skip(4) // the terminal's own id for a link the program gave none
		return &Hyperlink{URI: p.str()}
	case 2:
		return &Hyperlink{ID: p.str(), URI: p.str()}
	default:
		p.fail("a hyperlink of kind %d", kind)
		return nil
	}
}
