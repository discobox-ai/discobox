package cli

import (
	"strings"
	"testing"
)

func TestSend(t *testing.T) {
	t.Parallel()
	t.Run("Sending text and then Enter runs it in the box's shell", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		// The words that `run` was given are not typed into a shell.
		if got, want := run(t, "capture", id, "--trim"), rows(prompt); got != want {
			t.Fatalf("screen of a new box = %q, want its prompt alone, %q", got, want)
		}
		if host := strings.ReplaceAll(id, "_", "-"); !strings.HasSuffix(prompt, "@"+host+":/workspace$") {
			t.Fatalf("prompt = %q, want USER@%s:/workspace$", prompt, host)
		}
		typeLine(t, id, "echo marker123")
		waitScreen(t, id, prompt+" echo marker123", "marker123", prompt)
	})

	t.Run("Sending text without Enter leaves it on the prompt line and runs nothing", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		quiet(t, "send", id, "echo not-yet")
		waitScreen(t, id, prompt+" echo not-yet")
		quiet(t, "send-key", id, "C-u")
		waitScreen(t, id, prompt)
	})

	t.Run("Sending several arguments joins them with single spaces", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		quiet(t, "send", id, "echo", "two words")
		quiet(t, "send-key", id, "Enter")
		waitScreen(t, id, prompt+" echo two words", "two words", prompt)
	})

	t.Run("Sending quotes and variables types them as they are, for the box's shell to expand", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		home := strings.TrimSpace(run(t, "exec", id, "--", "sh", "-c", "echo $HOME"))
		typeLine(t, id, `echo "a b" $HOME; echo done`)
		waitScreen(t, id, prompt+` echo "a b" $HOME; echo done`, "a b "+home, "done", prompt)
	})

	t.Run("Sending to a terminal the box does not have is refused and types nothing", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		res := try(t, "send", id, "-t", "nosuchterm", "x")
		checkRefused(t, res, "no exec ID matches short ID \"nosuchterm\"\n")
		if got, want := run(t, "capture", id, "--trim"), rows(prompt); got != want {
			t.Fatalf("screen = %q, want %q", got, want)
		}
	})

	t.Run("Sending to a shell that has exited is refused, and its last screen can still be read", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		// The box stops when its first shell exits, so this is another one.
		terminal, prompt := newTerminal(t, id)
		quiet(t, "send", id, "-t", terminal, "exit")
		quiet(t, "send-key", id, "-t", terminal, "Enter")
		run(t, "wait", id, "-t", terminal, "--until", "exit", "--for", "30s")
		screen := try(t, "capture", id, "-t", terminal, "--trim")
		refused := try(t, "send", id, "-t", terminal, "x")
		if screen.code != 0 {
			t.Fatalf("capture: exit code = %d, want 0", screen.code)
		}
		if want := rows(prompt+" exit", "logout"); screen.stdout != want {
			t.Fatalf("capture: stdout = %q, want %q", screen.stdout, want)
		}
		if want := "The terminal's program has exited: this is its last screen, and it takes no more input.\n"; screen.stderr != want {
			t.Fatalf("capture: stderr = %q, want %q", screen.stderr, want)
		}
		if refused.code != 1 {
			t.Fatalf("send: exit code = %d, want 1", refused.code)
		}
		if refused.stdout != "" {
			t.Fatalf("send: stdout = %q, want nothing", refused.stdout)
		}
		for _, want := range []string{"request failed: 409", "sandbox exec has ended"} {
			if !strings.Contains(refused.stderr, want) {
				t.Fatalf("send: stderr = %q, want it to contain %q", refused.stderr, want)
			}
		}
	})

	t.Run("Sending exit to a box's first shell stops the box, and ls says why", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		typeLine(t, id, "exit")
		waitState(t, id, "stopped (shell exited)")
	})
}
