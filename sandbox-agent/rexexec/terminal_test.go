package rexexec

import (
	"slices"
	"strings"
	"testing"
)

// rex's vt form separates rows with CRLF and ends with the cursor's
// position, as it gave it for a 24-row bash.
func TestParseVTScreen(t *testing.T) {
	vt := "live$ echo hi-$((40+2))\r\nhi-42\r\nlive$ " + strings.Repeat("\r\n", 21) + "\x1b[3;7H"
	screen := parseVTScreen(vt, 24, 10)
	if len(screen.Lines) != 24 || screen.Lines[0] != "live$ echo hi-$((40+2))" || screen.Lines[2] != "live$" || screen.Lines[23] != "" {
		t.Fatalf("lines = %q", screen.Lines)
	}
	if screen.CursorRow != 2 || screen.CursorCol != 6 {
		t.Fatalf("cursor = %d,%d", screen.CursorRow, screen.CursorCol)
	}
	if screen.Scrollback != nil {
		t.Fatalf("scrollback = %q", screen.Scrollback)
	}
}

func TestParseVTScreenScrollbackAndStyles(t *testing.T) {
	rows := []string{"old 1", "old 2", "old 3", "\x1b[1;31mred\x1b[0m   ", "two", "three"}
	screen := parseVTScreen(strings.Join(rows, "\r\n")+"\x1b[3;1H", 3, 2)
	if !slices.Equal(screen.Lines, []string{"red", "two", "three"}) {
		t.Fatalf("lines = %q", screen.Lines)
	}
	if !slices.Equal(screen.Scrollback, []string{"old 2", "old 3"}) {
		t.Fatalf("scrollback = %q", screen.Scrollback)
	}
	if got := parseVTScreen(strings.Join(rows, "\r\n"), 3, 0); got.Scrollback != nil || got.CursorRow != 0 {
		t.Fatalf("no scrollback asked, no cursor given: %+v", got)
	}
}

// A buffer with fewer rows than the screen is padded below.
func TestParseVTScreenShortBuffer(t *testing.T) {
	screen := parseVTScreen("only\x1b[1;5H", 4, 5)
	if !slices.Equal(screen.Lines, []string{"only", "", "", ""}) || screen.Scrollback != nil {
		t.Fatalf("got %+v", screen)
	}
}

func TestKeyEventFor(t *testing.T) {
	for name, want := range map[string]keyEvent{
		"Enter": {key: "enter"},
		"Space": {key: "space", codepoint: ' ', text: " "},
		"Up":    {key: "arrow_up"},
		"C-c":   {key: "key_c", mods: "ctrl", codepoint: 'c'},
		// What a terminal sends for these: as key events they deliver nothing.
		"C-i": {key: "tab"},
		"C-m": {key: "enter"},
	} {
		got, ok := keyEventFor(name)
		if !ok || got != want {
			t.Errorf("%s: got %+v, %v", name, got, ok)
		}
	}
	for _, name := range []string{"", "C-", "C-C", "C-ab", "F13", "M-x"} {
		if _, ok := keyEventFor(name); ok {
			t.Errorf("%q taken", name)
		}
	}
}
