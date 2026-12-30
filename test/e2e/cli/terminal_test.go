package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// screenJSON is what `capture -o json` prints.
type screenJSON struct {
	Rows          int      `json:"rows"`
	Cols          int      `json:"cols"`
	CursorRow     int      `json:"cursorRow"`
	CursorCol     int      `json:"cursorCol"`
	CursorVisible bool     `json:"cursorVisible"`
	Title         string   `json:"title"`
	AltScreen     bool     `json:"altScreen"`
	Lines         []string `json:"lines"`
	Scrollback    []string `json:"scrollback"`
	OutputAt      string   `json:"outputAt"`
	Exited        bool     `json:"exited"`
}

// newShell makes a box, waits until its shell has printed its prompt, and
// returns the box's ID and that prompt.
func newShell(t *testing.T) (id, prompt string) {
	t.Helper()
	id = newBox(t)
	p := me(t)
	// A box starts its terminal after it is ready, and `capture` fails until
	// then. `wait` waits for the terminal.
	if _, err := p.output("wait", id, "--until", "idle=1s", "--for", "30s"); err != nil {
		t.Fatal(err)
	}
	wait(t, id, "showing a prompt", func() (string, error) {
		out, err := p.output("capture", "--trim", id)
		if err != nil {
			return "", err
		}
		prompt = strings.TrimSuffix(out, "\n")
		if strings.HasSuffix(prompt, "$") {
			return "showing a prompt", nil
		}
		return "showing " + prompt, nil
	})
	return id, prompt
}

// typeLine types text into the box's terminal and presses Enter.
func typeLine(t *testing.T, id, text string) {
	t.Helper()
	quiet(t, "send", id, text)
	quiet(t, "send-key", id, "Enter")
}

// quiet runs the CLI, which must exit with 0 and print nothing.
func quiet(t *testing.T, args ...string) {
	t.Helper()
	res := try(t, args...)
	if res.code != 0 || res.stdout != "" || res.stderr != "" {
		t.Fatalf("discobox %q: exit code = %d, stdout = %q, stderr = %q, want 0 and nothing printed", args, res.code, res.stdout, res.stderr)
	}
}

// rows is the text of a screen that shows these rows and nothing below them.
func rows(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// waitScreen waits until the box's terminal shows these rows and nothing below
// them.
func waitScreen(t *testing.T, id string, want ...string) {
	t.Helper()
	p := me(t)
	wait(t, id, rows(want...), func() (string, error) {
		return p.output("capture", "--trim", id)
	})
}

// waitExited waits until the program in the box's terminal has exited.
func waitExited(t *testing.T, id string) {
	t.Helper()
	p := me(t)
	wait(t, id, "exited", func() (string, error) {
		out, err := p.output("-o", "json", "capture", id)
		if err != nil {
			return "", err
		}
		var screen screenJSON
		if err := json.Unmarshal([]byte(out), &screen); err != nil {
			return "", err
		}
		if screen.Exited {
			return "exited", nil
		}
		return "in its shell", nil
	})
}
