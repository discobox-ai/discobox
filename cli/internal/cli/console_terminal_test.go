package cli

import (
	"strings"
	"testing"
)

// The console and configure draw a full-screen window, which needs a terminal
// on stdin and stdout. Without one (a script, CI, `ssh host discobox ...`)
// they refuse with a plain message before asking the server anything, rather
// than handing Bubble Tea a terminal it cannot open.
func TestConsoleWithoutATerminalSaysItNeedsOne(t *testing.T) {
	for _, command := range []string{"console", "configure"} {
		refused := runCLIRefused(t, "http://127.0.0.1:1", command)
		if !strings.Contains(refused, "discobox "+command+" needs a terminal") || strings.Contains(refused, "bubbletea") {
			t.Errorf("discobox %s without a terminal = %q, want it to say it needs a terminal", command, refused)
		}
	}
}
