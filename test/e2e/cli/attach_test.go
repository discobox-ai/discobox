package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// `attach` without --raw opens a window, which needs a terminal, so only --raw
// is covered here.
func TestAttach(t *testing.T) {
	t.Parallel()
	const attaching = "Attaching to the discobox's primary terminal (Ctrl-A d to detach)\n"

	t.Run("Attaching with --raw and piped input types the input into the box's shell", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		// attach detaches when its input ends, so it may print none of the
		// terminal's output. The box's own screen has it.
		res := invoke(t, call{Call: testcli.Call{Stdin: "echo raw-marker-$((40+2))\n"}}, "attach", "--raw", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if !strings.Contains(res.stderr, attaching) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, attaching)
		}
		waitScreen(t, id, prompt+" echo raw-marker-$((40+2))", "raw-marker-42", prompt)
	})

	t.Run("Attaching with --raw prints the terminal's output while the input stays open", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		stdin, input, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close() //nolint:errcheck // The command has its own copy.
		defer input.Close() //nolint:errcheck // Closed below, unless the test fails first.
		attached := followWithInput(t, stdin, "attach", "--raw", id)
		if _, err := input.WriteString("echo keep-open-$((1+1))\n"); err != nil {
			t.Fatal(err)
		}
		// What is typed is echoed as $((1+1)), so only the shell's answer
		// matches.
		attached.waitLine(t, 0, "keep-open-2", func(line string) bool {
			return strings.Contains(line, "keep-open-2")
		})
		attached.running(t)
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		if code := attached.waitEnd(t).ExitCode(); code != 0 {
			t.Fatalf("exit code after the input ended = %d, want 0", code)
		}
	})

	t.Run("Attaching with --raw to a stopped box starts it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		boot := bootOf(t, id)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		if res := try(t, "attach", "--raw", id); res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		waitRestarted(t, id, boot)
		waitState(t, id, "running")
	})

	t.Run("Attaching with --raw to a box that does not exist says that nothing matches it", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "attach", "--raw", noShortID), noShortIDError)
	})

	t.Run("Attaching with --raw to two boxes at once is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "attach", "--raw", noShortID, "extra"), "accepts at most 1 arg(s), received 2\n")
	})
}
