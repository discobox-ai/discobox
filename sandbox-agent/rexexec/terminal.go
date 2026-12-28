package rexexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

// The terminal block calls behind execs.Manager's terminal methods (ADR
// 26-12-08-817 §5). Each is a call on the agent's control connection, which
// is attached to the box's session.

// terminalOptions is a terminal block's options as an exec's block takes
// them: the launcher as the block's program, run directly, and the block left
// open once it exits, so its screen can still be read (ADR 26-12-08-817 §4).
func terminalOptions(command []string, env map[string]string, rows, cols uint16) map[string]any {
	options := map[string]any{
		"shell":   "none",
		"command": command,
		"exit":    map[string]any{"on_completion": false},
	}
	// rex keeps this across a restore, and writes it to disk: it names the
	// exec and nothing else (ADR 26-12-12-338 §2).
	if len(env) > 0 {
		options["env"] = env
	}
	if rows > 0 && cols > 0 {
		options["size"] = map[string]any{"columns": cols, "rows": rows}
	}
	return options
}

// openTerminal opens a window holding one terminal block running command,
// and returns the block.
func (c *control) openTerminal(ctx context.Context, session, label string, command []string, env map[string]string, rows, cols uint16) (string, error) {
	var created struct {
		Blocks []string `json:"block_ids"`
	}
	block := map[string]any{"flavor": shellFlavor, "options": terminalOptions(command, env, rows, cols)}
	if label != "" {
		block["label"] = truncate(label, 128)
	}
	payload := map[string]any{
		"session_id": session,
		"layout":     map[string]any{"block": block},
		"focus":      false,
	}
	if label != "" {
		payload["window_label"] = truncate(label, 128)
	}
	if err := c.call(ctx, "session.new_window", payload, &created); err != nil {
		return "", err
	}
	if len(created.Blocks) != 1 {
		return "", fmt.Errorf("rex opened blocks %v for one terminal", created.Blocks)
	}
	return created.Blocks[0], nil
}

func truncate(s string, limit int) string {
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit])
	}
	return s
}

// blockInfo is a block of the session, as session.list_blocks lists it.
type blockInfo struct {
	ID    string `json:"block_id"`
	Label string `json:"label"`
}

func (c *control) listBlocks(ctx context.Context, session string) ([]blockInfo, error) {
	var view struct {
		Blocks []blockInfo `json:"blocks"`
	}
	err := c.call(ctx, "session.list_blocks", map[string]any{"session_id": session}, &view)
	return view.Blocks, err
}

// closeLabelled closes every block of the session with a label.
func (c *control) closeLabelled(ctx context.Context, session, label string) error {
	blocks, err := c.listBlocks(ctx, session)
	if err != nil {
		return err
	}
	for _, block := range blocks {
		if block.Label != label {
			continue
		}
		if err := c.closeBlock(ctx, session, block.ID); err != nil {
			return err
		}
	}
	return nil
}

// closeBlock closes a block and ends what still runs in it. A block that is
// already gone is closed.
func (c *control) closeBlock(ctx context.Context, session, block string) error {
	err := c.call(ctx, "block.close", map[string]any{"session_id": session, "block_id": block}, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// terminalMethod calls one of a terminal block's own methods.
func (c *control) terminalMethod(ctx context.Context, session, block, name string, args, result any) error {
	if args == nil {
		args = map[string]any{}
	}
	return c.call(ctx, rexrelay.TerminalCreator+"."+name, map[string]any{"session_id": session, "block_id": block, "args": args}, result)
}

// childPID is the pid of the block's program, while it runs.
func (c *control) childPID(ctx context.Context, session, block string) (int, error) {
	var process struct {
		Child *struct {
			PID int `json:"pid"`
		} `json:"child"`
	}
	if err := c.terminalMethod(ctx, session, block, "process", nil, &process); err != nil {
		return 0, err
	}
	if process.Child == nil {
		return 0, nil
	}
	return process.Child.PID, nil
}

// dataTicket is a single-use ticket for a data connection to the block's
// terminal stream.
func (c *control) dataTicket(ctx context.Context, session, block string) (string, error) {
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	err := c.call(ctx, "data.connect", map[string]any{
		"session_id": session, "block_id": block, "data_ref_id": "terminal", "subprotocol": dataProtocol,
	}, &ticket)
	return ticket.Ticket, err
}

// write types text into the terminal, as it is: no paste brackets.
func (c *control) write(ctx context.Context, session, block, text string) error {
	return c.terminalMethod(ctx, session, block, "write", map[string]any{"data": text}, nil)
}

// keyEvent is a key press as block.event takes it.
type keyEvent struct {
	key       string
	mods      string
	codepoint rune
	text      string
}

// keyEvents are the named keys the input route takes (ADR 0137 §2), as key
// presses. Ctrl+I and Ctrl+M are sent as Tab and Enter, which is what a
// terminal sends for them: as key events they deliver nothing (ADR
// 26-12-08-817 §5).
func keyEventFor(name string) (keyEvent, bool) {
	switch name {
	case "Enter":
		return keyEvent{key: "enter"}, true
	case "Space":
		return keyEvent{key: "space", codepoint: ' ', text: " "}, true
	case "Tab":
		return keyEvent{key: "tab"}, true
	case "Escape":
		return keyEvent{key: "escape"}, true
	case "Backspace":
		return keyEvent{key: "backspace"}, true
	case "Delete":
		return keyEvent{key: "delete"}, true
	case "Up":
		return keyEvent{key: "arrow_up"}, true
	case "Down":
		return keyEvent{key: "arrow_down"}, true
	case "Right":
		return keyEvent{key: "arrow_right"}, true
	case "Left":
		return keyEvent{key: "arrow_left"}, true
	case "Home":
		return keyEvent{key: "home"}, true
	case "End":
		return keyEvent{key: "end"}, true
	case "PageUp":
		return keyEvent{key: "page_up"}, true
	case "PageDown":
		return keyEvent{key: "page_down"}, true
	}
	letter, ok := strings.CutPrefix(name, "C-")
	if !ok || len(letter) != 1 || letter[0] < 'a' || letter[0] > 'z' {
		return keyEvent{}, false
	}
	switch letter[0] {
	case 'i':
		return keyEvent{key: "tab"}, true
	case 'm':
		return keyEvent{key: "enter"}, true
	}
	return keyEvent{key: "key_" + letter, mods: "ctrl", codepoint: rune(letter[0])}, true
}

func (c *control) sendKey(ctx context.Context, session, block string, key keyEvent) error {
	payload := map[string]any{
		"key": key.key, "mods": key.mods, "consumed_mods": "", "text": key.text,
		"unshifted_codepoint": key.codepoint, "composing": false, "action": "press",
	}
	return c.call(ctx, "block.event", map[string]any{
		"session_id": session, "block_id": block,
		"event": map[string]any{"type": "key", "payload": payload},
	}, nil)
}

// terminalModes are the modes input and the screen read depend on.
type terminalModes struct {
	altScreen      bool
	cursorVisible  bool
	appCursor      bool
	bracketedPaste bool
}

func (c *control) modes(ctx context.Context, session, block string) (terminalModes, error) {
	var answer struct {
		Screen string `json:"screen"`
		Modes  []struct {
			Number int  `json:"number"`
			ANSI   bool `json:"ansi"`
			Set    bool `json:"set"`
		} `json:"modes"`
	}
	if err := c.terminalMethod(ctx, session, block, "modes", nil, &answer); err != nil {
		return terminalModes{}, err
	}
	modes := terminalModes{altScreen: answer.Screen == "alternate", cursorVisible: true}
	for _, mode := range answer.Modes {
		if mode.ANSI {
			continue
		}
		switch mode.Number {
		case 1:
			modes.appCursor = mode.Set
		case 25:
			modes.cursorVisible = mode.Set
		case 2004:
			modes.bracketedPaste = mode.Set
		}
	}
	return modes, nil
}

func (c *control) title(ctx context.Context, session, block string) (string, error) {
	var answer struct {
		Title string `json:"title"`
	}
	err := c.terminalMethod(ctx, session, block, "title", nil, &answer)
	return answer.Title, err
}

func (c *control) size(ctx context.Context, session, block string) (rows, cols int, err error) {
	var answer struct {
		Columns int `json:"columns"`
		Rows    int `json:"rows"`
	}
	err = c.terminalMethod(ctx, session, block, "size", nil, &answer)
	return answer.Rows, answer.Columns, err
}

// programStatusRecord is one record of a terminal's program status, as rex
// reports it (OSC 7501, already parsed).
type programStatusRecord struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Kind     string `json:"kind"`
	Progress *int   `json:"progress"`
	App      string `json:"app"`
	Title    string `json:"title"`
	Msg      string `json:"msg"`
	// UpdatedAt is RFC 3339, as rex writes it.
	UpdatedAt string `json:"updated_at"`
	Owner     *struct {
		PID int `json:"pid"`
	} `json:"owner"`
}

func (c *control) programStatus(ctx context.Context, session, block string) ([]programStatusRecord, error) {
	var answer struct {
		Records []programStatusRecord `json:"records"`
	}
	err := c.terminalMethod(ctx, session, block, "program_status", nil, &answer)
	return answer.Records, err
}

// Screen is a terminal's screen as text, and what of its state a read
// reports beside it.
type Screen struct {
	Rows, Cols           int
	CursorRow, CursorCol int
	CursorVisible        bool
	AltScreen            bool
	Title                string
	Lines                []string
	Scrollback           []string
}

// formatChunk is the most of a format result the first call asks for. A
// screen and some scrollback fits; a long scrollback is read from its end.
const formatChunk = 256 << 10

// rowBytes is how much of a vt result one row is allowed, styling included,
// when sizing a read meant to hold a number of rows.
const rowBytes = 4096

// maxFormatChunk is the most rex returns in one call (960 KiB).
const maxFormatChunk = 983040

// screen reads the screen and up to scrollback lines above it.
//
// rex has no screen-only read: format returns the scrollback and the screen
// together. Its vt form ends every row, blank ones included, with CRLF and is
// followed by the cursor's position, so the screen is the last rows rows of
// it, and only the end of a long result is read.
func (c *control) screen(ctx context.Context, session, block string, scrollback int) (Screen, error) {
	rows, cols, err := c.size(ctx, session, block)
	if err != nil {
		return Screen{}, err
	}
	modes, err := c.modes(ctx, session, block)
	if err != nil {
		return Screen{}, err
	}
	if modes.altScreen {
		scrollback = 0
	}
	vt, err := c.formatTail(ctx, session, block, rows+max(scrollback, 0))
	if err != nil {
		return Screen{}, err
	}
	screen := parseVTScreen(vt, rows, max(scrollback, 0))
	screen.Rows, screen.Cols = rows, cols
	screen.AltScreen = modes.altScreen
	screen.CursorVisible = modes.cursorVisible
	return screen, nil
}

// formatTail reads the terminal's vt form, or enough of its end to hold the
// last rowCount rows whole.
func (c *control) formatTail(ctx context.Context, session, block string, rowCount int) (string, error) {
	var first struct {
		Content string `json:"content"`
		ID      int64  `json:"id"`
		Total   int64  `json:"total"`
		EOF     *bool  `json:"eof"`
	}
	// The first call asks for no more than the rows need, so a result too
	// long for it, whose start it then drops to read the end, drops little:
	// a long scrollback would otherwise cost a whole chunk on every read.
	want := int64(rowCount+1) * rowBytes
	if err := c.terminalMethod(ctx, session, block, "format", map[string]any{
		"format": "vt", "extra_cursor": true, "max_bytes": min(want, formatChunk),
	}, &first); err != nil {
		return "", err
	}
	if first.ID == 0 || (first.EOF != nil && *first.EOF) || int64(len(first.Content)) >= first.Total {
		return first.Content, nil
	}
	// The result is longer than one call: read back from its end until it
	// holds a row separator more than the rows asked for, or its start.
	for {
		offset := max(first.Total-want, 0)
		tail, err := c.blobRange(ctx, session, block, first.ID, offset, first.Total)
		if err != nil {
			return "", err
		}
		if offset == 0 || strings.Count(tail, "\r\n") > rowCount {
			if offset > 0 {
				// The first row may start before what was read.
				_, tail, _ = strings.Cut(tail, "\r\n")
			}
			return tail, nil
		}
		want *= 4
	}
}

// blobRange reads [offset, end) of a large result.
func (c *control) blobRange(ctx context.Context, session, block string, id, offset, end int64) (string, error) {
	var out strings.Builder
	for offset < end {
		var part struct {
			Data string `json:"data"`
			EOF  bool   `json:"eof"`
		}
		if err := c.terminalMethod(ctx, session, block, "blob_read", map[string]any{
			"id": id, "offset": offset, "max_bytes": maxFormatChunk,
		}, &part); err != nil {
			return "", err
		}
		out.WriteString(part.Data)
		offset += int64(len(part.Data))
		if part.EOF || len(part.Data) == 0 {
			break
		}
	}
	return out.String(), nil
}

// parseVTScreen splits a terminal's vt form into its screen, the scrollback
// lines above it, and the cursor's position after them.
func parseVTScreen(vt string, rows, scrollback int) Screen {
	var screen Screen
	if at := strings.LastIndex(vt, "\x1b["); at >= 0 && strings.HasSuffix(vt, "H") {
		if row, col, ok := parseCUP(vt[at+2 : len(vt)-1]); ok {
			screen.CursorRow, screen.CursorCol = row-1, col-1
			vt = vt[:at]
		}
	}
	all := strings.Split(vt, "\r\n")
	for i, line := range all {
		all[i] = strings.TrimRight(ansi.Strip(line), " ")
	}
	start := max(len(all)-rows, 0)
	screen.Lines = append(make([]string, 0, rows), all[start:]...)
	for len(screen.Lines) < rows {
		screen.Lines = append(screen.Lines, "")
	}
	if scrollback > 0 && start > 0 {
		screen.Scrollback = append([]string(nil), all[max(start-scrollback, 0):start]...)
	}
	return screen
}

func parseCUP(params string) (row, col int, ok bool) {
	first, second, found := strings.Cut(params, ";")
	if !found {
		return 0, 0, false
	}
	row, err := strconv.Atoi(first)
	if err != nil {
		return 0, 0, false
	}
	col, err = strconv.Atoi(second)
	if err != nil {
		return 0, 0, false
	}
	return row, col, true
}

// decodeEvent decodes an event's payload, ignoring one that does not parse:
// an event is a hint the next read corrects.
func decodeEvent(payload json.RawMessage, into any) bool {
	return json.Unmarshal(payload, into) == nil
}
