package cli

import (
	"fmt"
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
	return id, waitPrompt(t, id, "primary")
}

// newTerminal starts one more shell in the box, beside the one newShell waited
// for, and returns the terminal's ID and its prompt. The box stays up when this
// shell exits.
func newTerminal(t *testing.T, id string) (terminal, prompt string) {
	t.Helper()
	out := run(t, "admin", "terminal", "create", id)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[1], "ex_") {
		t.Fatalf("stdout = %q, want a heading and the new terminal's row", out)
	}
	terminal = strings.Fields(lines[1])[0]
	return terminal, waitPrompt(t, id, terminal)
}

// waitPrompt waits until a new shell shows its prompt, and returns it. A shell
// that shows anything more fails the test: nothing has been typed into it.
func waitPrompt(t *testing.T, id, terminal string) string {
	t.Helper()
	p := me(t)
	// A box starts its terminal after it is ready, and `capture` fails until
	// then. `wait` waits for the terminal.
	if _, err := p.Output("wait", id, "-t", terminal, "--until", "idle=1s", "--for", "30s"); err != nil {
		t.Fatal(err)
	}
	var prompt string
	wait(t, id, "showing a prompt", func() (string, error) {
		out, err := p.Output("capture", "--trim", "-t", terminal, id)
		if err != nil {
			return "", err
		}
		prompt = strings.TrimSuffix(out, "\n")
		if strings.Contains(prompt, "\n") {
			return "", fmt.Errorf("the new shell shows %q, want its prompt alone", out)
		}
		if strings.HasSuffix(prompt, "$") {
			return "showing a prompt", nil
		}
		return "showing " + prompt, nil
	})
	return prompt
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
		return p.Output("capture", "--trim", id)
	})
}
