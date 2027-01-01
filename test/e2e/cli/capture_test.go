package cli

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCapture(t *testing.T) {
	t.Parallel()
	t.Run("Capturing prints every row of the screen, and --trim drops the blank rows at its end", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		height := captureJSON(t, id).Rows
		if got, want := run(t, "capture", id), padded(height, prompt); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		typeLine(t, id, "echo cap-marker")
		written := []string{prompt + " echo cap-marker", "cap-marker", prompt}
		waitScreen(t, id, written...)
		if got, want := run(t, "capture", id), padded(height, written...); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if got, want := run(t, "capture", id, "--trim"), rows(written...); got != want {
			t.Fatalf("stdout with --trim = %q, want %q", got, want)
		}
	})

	t.Run("Capturing prints the last screenful, and --scrollback adds the lines above it", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		height := captureJSON(t, id).Rows
		typeLine(t, id, "seq 1 300")
		waitScreen(t, id, append(numbers(302-height, 300), prompt)...)
		if got, want := run(t, "capture", id, "--scrollback", "200", "--trim"), rows(append(numbers(102-height, 300), prompt)...); got != want {
			t.Fatalf("stdout with --scrollback 200 = %q, want %q", got, want)
		}
		if got, want := run(t, "capture", id, "--scrollback", "0"), run(t, "capture", id); got != want {
			t.Fatalf("stdout with --scrollback 0 = %q, want what it is without the flag, %q", got, want)
		}
	})

	t.Run("Capturing with -o json describes the screen, and adds the scrollback when asked", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		screen := captureJSON(t, id)
		if screen.Rows < 1 || screen.Cols < 1 || len(screen.Lines) != screen.Rows {
			t.Fatalf("rows = %d, cols = %d and %d lines, want a size and a line for each row", screen.Rows, screen.Cols, len(screen.Lines))
		}
		if screen.Lines[0] != prompt {
			t.Fatalf("first line = %q, want %q", screen.Lines[0], prompt)
		}
		// The cursor is after the prompt and its space.
		if screen.CursorRow != 0 || screen.CursorCol != len(prompt)+1 || !screen.CursorVisible {
			t.Fatalf("cursor = row %d, column %d, visible %v, want row 0, column %d, visible", screen.CursorRow, screen.CursorCol, screen.CursorVisible, len(prompt)+1)
		}
		if screen.AltScreen || screen.Exited || len(screen.Scrollback) != 0 {
			t.Fatalf("altScreen = %v, exited = %v, scrollback = %q, want false, false and none", screen.AltScreen, screen.Exited, screen.Scrollback)
		}
		if _, err := time.Parse(time.RFC3339, screen.OutputAt); err != nil {
			t.Fatalf("outputAt = %q, want a time: %v", screen.OutputAt, err)
		}

		typeLine(t, id, "seq 1 300")
		waitScreen(t, id, append(numbers(302-screen.Rows, 300), prompt)...)
		screen = captureJSON(t, id, "--scrollback", "20")
		if want := numbers(282-screen.Rows, 301-screen.Rows); !slices.Equal(screen.Scrollback, want) {
			t.Fatalf("scrollback = %q, want %q", screen.Scrollback, want)
		}
	})

	t.Run("Capturing colored output prints the text without its color codes", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		typeLine(t, id, `printf '\033[31mred\033[0m\n'`)
		want := []string{prompt + ` printf '\033[31mred\033[0m\n'`, "red", prompt}
		waitScreen(t, id, want...)
		if got, want := run(t, "--color", "always", "capture", id, "--trim"), rows(want...); got != want {
			t.Fatalf("stdout with --color always = %q, want %q", got, want)
		}
	})

	t.Run("Capturing a stopped box is refused and leaves it stopped", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		res := try(t, "capture", id)
		if res.code == 0 || res.stdout != "" || !strings.Contains(res.stderr, "is not running") {
			t.Fatalf("capture of a stopped box: exit %d, stdout %q, stderr %q; want a refusal that says it is not running", res.code, res.stdout, res.stderr)
		}
		if got := boxState(t, list(t), id); got != "stopped" {
			t.Fatalf("STATE = %q, want %q", got, "stopped")
		}
	})
}

// captureJSON is the box's screen as `capture -o json` gives it.
func captureJSON(t *testing.T, id string, args ...string) screenJSON {
	t.Helper()
	var screen screenJSON
	parseJSON(t, run(t, append([]string{"capture", "-o", "json", id}, args...)...), &screen)
	return screen
}

// padded is the text of a screen of this height that shows these rows.
func padded(height int, lines ...string) string {
	return rows(lines...) + strings.Repeat("\n", height-len(lines))
}

// numbers are the lines `seq first last` prints.
func numbers(first, last int) []string {
	var lines []string
	for n := first; n <= last; n++ {
		lines = append(lines, strconv.Itoa(n))
	}
	return lines
}
