package execs

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A primary terminal's startup command once carried the sandbox's prompt, and
// `discobox exec` still takes a caller's command of any size. The shim's
// command line must stay one the OS will execute whatever the commands hold,
// which it does by carrying neither (#1837).
func TestShimArgvExecutesWithALargePrompt(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary")
	}
	prompt := "Reply with the single word OK and nothing else. Ignore the rest. " + strings.Repeat("zebra ", 16500)
	req := StartRequest{
		ID:             "ex_1",
		Unit:           "discobox-exec-ex_1",
		Command:        []string{"bash", "-l"},
		StartupCommand: []string{"claude", prompt},
		Workdir:        "/workspace",
		SocketPath:     "/run/discobox/agent-terminals/ex_1.sock",
		RuntimePath:    filepath.Join(t.TempDir(), "ex_1.json"),
		TTY:            true,
	}
	argv, err := shimArgv(truePath, req)
	if err != nil {
		t.Fatalf("shim argv: %v", err)
	}
	longest := 0
	for _, arg := range argv {
		longest = max(longest, len(arg))
	}
	if err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).Run(); err != nil { //nolint:gosec // G204: the shim's own command line, built by the code under test, is what is being executed.
		t.Fatalf("exec shim command line (prompt %d bytes, longest argument %d bytes): %v", len(prompt), longest, err)
	}
}
