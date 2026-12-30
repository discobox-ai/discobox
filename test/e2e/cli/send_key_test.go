package cli

import "testing"

func TestSendKey(t *testing.T) {
	t.Parallel()
	t.Run("Sending C-u clears what is typed on the prompt line", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		quiet(t, "send", id, "echo not-yet")
		waitScreen(t, id, prompt+" echo not-yet")
		quiet(t, "send-key", id, "C-u")
		waitScreen(t, id, prompt)
	})

	t.Run("Sending C-c interrupts the running command", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		// The screen shows "running" only once the shell runs the line.
		const command = "echo running; sleep 100"
		typeLine(t, id, command)
		waitScreen(t, id, prompt+" "+command, "running")
		quiet(t, "send-key", id, "C-c")
		waitScreen(t, id, prompt+" "+command, "running", "^C", prompt)
	})

	t.Run("Sending several keys presses them in order", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		typeLine(t, id, "echo again")
		waitScreen(t, id, prompt+" echo again", "again", prompt)
		// Up recalls the last command, and Enter runs it.
		quiet(t, "send-key", id, "Up", "Enter")
		waitScreen(t, id, prompt+" echo again", "again", prompt+" echo again", "again", prompt)
	})

	t.Run("Sending a key that does not exist is refused, lists the keys and types nothing", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		// A name that is a key does not make up for one that isn't.
		res := try(t, "send-key", id, "Enter", "Nope")
		checkRefused(t, res, `"Nope" names no key; keys are Enter, Tab, Escape (Esc), BSpace, DC (Delete), Up, Down, Left, Right, Home, End, PPage (PageUp), NPage (PageDown), Space, and C-a through C-z (^A too). Text is "discobox send"`+"\n")
		if got, want := run(t, "capture", id, "--trim"), rows(prompt); got != want {
			t.Fatalf("screen = %q, want %q", got, want)
		}
	})
}
