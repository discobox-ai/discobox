package tui

// The window is composed out of strings: every renderer joins what it drew to
// whatever is drawn beside it, and nothing on screen ends up knowing where it
// landed. zones is where a frame writes that down as it draws — a rectangle of
// cells, and what those cells mean — so answering a press is a lookup rather
// than the layout computed a second time. See ADR 0088 §3: the one place this
// package computed a position twice, the column header over its rows, drifted
// out of line the moment a column dropped, which is why tailColumns budgets
// both from one arithmetic.
//
// A renderer marks in the coordinates it is drawing in — its own top left is
// (0, 0) — and whatever places that block pushes the origin it is placing it
// at. So no renderer has to know where in the window it ended up, and a block
// that moves takes its controls with it.
//
// The map read by a press is the one the last frame left behind, which is
// exactly the frame the press was aimed at. parseChrome reads Model.lastFrame
// on the same reasoning.

// hitKind is what a cell means.
type hitKind int

const (
	// The zero value is "nothing here", which is what a lookup that hit no
	// mark comes back with. It is not named: a control is what it does, and a
	// hit map that could be asked to record nothing is one with a bug in it.
	_ hitKind = iota

	// hitKey is a key hint made pressable: the press is handled as that key,
	// by the same handler the keyboard reaches, so the two cannot drift. A
	// hint is drawn by the screen whose keys it names, which is what makes
	// the key land where the hint promised. See ADR 0088 §5.
	hitKey

	// hitListKey is the same key press, aimed at the discobox list wherever
	// the keyboard happens to be. The list's title band offers keys that
	// belong to the list — A for the archived, c for the marks — and it is
	// drawn whether or not the list has focus; typing them into the composer
	// is not what pressing them there meant.
	hitListKey

	// hitRow and its siblings are one row of a list, idx counting from the
	// top of what that list holds rather than from what is on screen.
	hitRow
	hitPaletteCard
	hitPaletteRow
	hitPaletteChip
	hitPaletteCommands
	hitPaletteInput
	hitHarnessRow
	hitSecretRow
	hitPoolRow
	hitRequestRow
	hitAuditRow

	// hitOptionRow is a row of the run options panel; hitOptionCycle is one of
	// the ‹ › arrows on it, with delta saying which.
	hitOptionRow
	hitOptionCycle

	// hitDialogItem is one action of the menu a dialog is showing, or with
	// idx -1 the row of a windowed menu that says there are more;
	// hitFormRow is one row of a card being filled in.
	hitDialogItem
	hitFormRow
	// hitFormChoice is one option of a picker opened as a list.
	hitFormChoice
	hitFormAction

	// hitInput is a text field on a card: the dialog's own when idx is
	// negative, and otherwise the form row's. A press in one puts the caret
	// where the pointer is.
	hitInput

	// hitFilter is the header's filter, closed; hitFilterRow is one choice on
	// its card, opened, by index.
	hitFilter
	hitFilterRow

	// hitCreateSource is one row of the create card's list, by index;
	// hitCreateRow is one of the settings under it, by the option it is, and
	// hitCreateCycle one of the ‹ › arrows on that, with delta saying which.
	hitCreateSource
	hitCreateRow
	hitCreateCycle
	// hitCreateExpand is the create card's settings folded away, which a
	// press unfolds.
	hitCreateExpand

	// hitGit is the workspace header's git position and status. Pressing it
	// opens the diff tool, the same as the leader's tools, diff chord.
	hitGit

	// hitURL is a link the window draws — the header's desktop, a forwarded
	// web port, the issue and pull request, and those tags on a list row.
	// The text already carries the URL as an OSC 8 link, which is what a
	// Ctrl-click follows; pressing it opens the same URL through this
	// machine's own URL handler, so the ordinary click does what the
	// underline promises. See links.go.
	hitURL

	// hitIssue is the workspace header's `issue #N`: a link like hitURL, whose
	// plain click opens the issue as a tab of the workspace rather than its
	// page (idx is the number), while Ctrl-click still follows the link. See
	// issue.go.
	hitIssue

	// hitPull is the header's `PR #N`, which is the same link onto the same
	// tab for the pull request.
	hitPull

	// hitPrompt is the composer's text area, where a press places the caret
	// and a drag selects rather than meaning anything about the window.
	hitPrompt

	// hitChips is the strip under the composer that says what Enter will run:
	// the run options, named.
	hitChips

	// hitTree is one of the workspace tree's own controls: its [+]/[-] and
	// [x], and the keys on its last row. idx is the treeAction. See tree.go.
	hitTree

	// hitBoxLink is a discobox:// URI in a pane (url): a link only the window
	// can open, drawn with no OSC 8, so a press on it, plain or with Ctrl
	// held, focuses the box it names. See boxlinks.go.
	hitBoxLink

	// hitFiles is one of the files panel's own controls — its [x] and the
	// keys on its last row; idx is the filesAction. hitFileRow is one of its
	// rows, idx counting from the top of the tree, or -1 for the list itself.
	// See files.go.
	hitFiles
	hitFileRow
)

// hit is what one rectangle of cells means.
type hit struct {
	kind hitKind
	// idx is which row, option or item, for the kinds that have more than one.
	idx int
	// delta is the direction a cycling control moves in.
	delta int
	// keys are the keystrokes a hint names, spelled the way keyName spells
	// them, and pressed in order: an offer on the leader's line stands for two
	// presses, and a click on it is those two presses.
	keys []string
	// url is what a link opens.
	url string
}

// boxLinkHit is a discobox:// URI in a pane, made pressable.
func boxLinkHit(uri string) hit { return hit{kind: hitBoxLink, url: uri} }

// urlHit is a link made pressable, opening the URL its text already carries.
func urlHit(url string) hit { return hit{kind: hitURL, url: url} }

// keyHit is a hint made pressable where the keyboard already is.
func keyHit(keys ...string) hit { return hit{kind: hitKey, keys: keys} }

// listKeyHit is a hint the discobox list owns wherever focus happens to be.
func listKeyHit(keys ...string) hit { return hit{kind: hitListKey, keys: keys} }

// zone is one marked rectangle, in absolute cells of the composed frame.
type zone struct {
	what          hit
	x, y          int
	width, height int
}

// drawn is what a list's last render put on screen: the row its first entry
// was drawn on, counted from the top of its own block, how many followed it,
// and which entry the first was. It is recorded by the loop that draws the
// rows, because that loop is the only place that knows — a second count of
// "how many rows fit" is a second arithmetic to drift.
type drawn struct {
	top, count, first int
	// rows is which entry each line of the block is, -1 for a line that is not
	// one: a list whose lines are not one per entry — the discobox list, which
	// puts a header in front of each server's rows — records it as it draws.
	// Nil is the ordinary list, whose lines are its entries in order.
	rows []int
}

// zones is one frame's hit map.
type zones struct {
	marks  []zone
	ox, oy int
	stack  [][2]int
	// hoverX and hoverY are where the pointer is resting, in absolute cells,
	// so a renderer can ask whether what it is about to draw is under it —
	// with the same numbers and the same origin as the mark it makes for it.
	hoverX, hoverY int
}

// reset empties the map for a new frame and puts the origin back in the
// window's top left corner.
func (z *zones) reset() {
	z.marks = z.marks[:0]
	z.ox, z.oy = 0, 0
	z.stack = z.stack[:0]
}

// setHover takes the pointer's resting place for this frame.
func (z *zones) setHover(x, y int) { z.hoverX, z.hoverY = x, y }

// hovering reports whether the pointer is resting on a rectangle, in the
// coordinates its caller is drawing in.
func (z *zones) hovering(x, y, width, height int) bool {
	if z.hoverX < 0 || z.hoverY < 0 {
		return false
	}
	x, y = z.ox+x, z.oy+y
	return z.hoverX >= x && z.hoverX < x+width && z.hoverY >= y && z.hoverY < y+height
}

// push moves the origin to where the block about to be drawn is being placed,
// relative to wherever the origin is now. pop puts it back.
func (z *zones) push(dx, dy int) {
	z.stack = append(z.stack, [2]int{z.ox, z.oy})
	z.ox, z.oy = z.ox+dx, z.oy+dy
}

func (z *zones) pop() {
	if len(z.stack) == 0 {
		return
	}
	z.ox, z.oy = z.stack[len(z.stack)-1][0], z.stack[len(z.stack)-1][1]
	z.stack = z.stack[:len(z.stack)-1]
}

// count is how many marks have been made, which is the handle a caller takes
// before drawing a block it cannot place until it has drawn it.
func (z *zones) count() int { return len(z.marks) }

// drop forgets everything marked since count returned from: a block drawn once
// to be measured leaves marks at the wrong origin. See Model.place.
func (z *zones) drop(from int) {
	if from >= 0 && from <= len(z.marks) {
		z.marks = z.marks[:from]
	}
}

// mark records what a rectangle of cells means, in the coordinates its caller
// is drawing in.
func (z *zones) mark(what hit, x, y, width, height int) {
	if width <= 0 || height <= 0 {
		return
	}
	z.marks = append(z.marks, zone{what: what, x: z.ox + x, y: z.oy + y, width: width, height: height})
}

// markRow is one full-width row of a list: the common case, and the one worth
// not spelling out at every call.
func (z *zones) markRow(what hit, y, width int) { z.mark(what, 0, y, width, 1) }

// find is where a control was drawn, for the code that has to point at one
// between presses: a drag inside the composer needs the field's own origin,
// and the press that started it is over.
func (z *zones) find(kind hitKind) (zone, bool) {
	for i := len(z.marks) - 1; i >= 0; i-- {
		if z.marks[i].what.kind == kind {
			return z.marks[i], true
		}
	}
	return zone{}, false
}

// markList marks a list's block: the whole of it as the list itself — which is
// what the wheel scrolls and what a press anywhere in it focuses — and then
// one row per row the draw actually put on screen, over the top of it.
//
// A row is idx from the top of what the list holds; the block is idx -1, which
// is "this list, no row in particular".
func (z *zones) markList(kind hitKind, d drawn, width, height int) {
	z.mark(hit{kind: kind, idx: -1}, 0, 0, width, height)
	if d.rows != nil {
		// Marked from the walk that drew them, line by line: a line that is no
		// entry keeps the block's own mark, which says which list it is and
		// nothing more.
		for i, idx := range d.rows {
			if idx >= 0 {
				z.markRow(hit{kind: kind, idx: idx}, d.top+i, width)
			}
		}
		return
	}
	for i := range d.count {
		z.markRow(hit{kind: kind, idx: d.first + i}, d.top+i, width)
	}
}

// at is the control under a press, and whether the cell means anything. The
// last mark wins: a control drawn over another is the one actually on screen.
// The whole zone comes back rather than only its meaning, because a control
// that takes a coordinate — the composer, which turns a press into a caret —
// needs the origin it was drawn at to subtract.
func (z *zones) at(x, y int) (zone, bool) {
	for i := len(z.marks) - 1; i >= 0; i-- {
		m := z.marks[i]
		if x >= m.x && x < m.x+m.width && y >= m.y && y < m.y+m.height {
			return m, true
		}
	}
	return zone{}, false
}

// beneathLinks is the control under the pointer for a gesture a link has no
// answer to — the wheel, the right button: a link drawn on a list's row is
// still that row to them, so it is looked through to what it was drawn over.
func (z *zones) beneathLinks(x, y int) (zone, bool) {
	for i := len(z.marks) - 1; i >= 0; i-- {
		m := z.marks[i]
		if m.what.kind != hitURL && m.what.kind != hitIssue && m.what.kind != hitPull && x >= m.x && x < m.x+m.width && y >= m.y && y < m.y+m.height {
			return m, true
		}
	}
	return zone{}, false
}
