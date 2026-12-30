package cli

import (
	"strings"
	"testing"
	"time"
)

func TestWait(t *testing.T) {
	t.Parallel()
	t.Run("Waiting for idle ends once the terminal has been quiet for five seconds", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		// Nothing has been typed yet, so there is little or nothing to wait for.
		start := time.Now()
		checkWait(t, try(t, "wait", id, "--until", "idle", "--for", "30s"), "idle", 0)
		if took := time.Since(start); took > 15*time.Second {
			t.Fatalf("the wait on a new box took %s, want about 5s at most", took)
		}

		start = time.Now()
		typeLine(t, id, "echo hi")
		checkWait(t, try(t, "wait", id, "--until", "idle", "--for", "30s"), "idle", 0)
		// The five seconds begin at the shell's last output, after start.
		if took := time.Since(start); took < 5*time.Second {
			t.Fatalf("the wait ended %s after the input, want at least 5s", took)
		}
		if got, want := run(t, "capture", id, "--trim"), rows(prompt+" echo hi", "hi", prompt); got != want {
			t.Fatalf("screen = %q, want %q", got, want)
		}
	})

	t.Run("Waiting for idle with a duration does not end while a command still prints", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		typeLine(t, id, "for i in $(seq 1 8); do echo $i; sleep 1; done")
		checkWait(t, try(t, "wait", id, "--until", "idle=3s", "--for", "40s"), "idle", 0)
		if out := run(t, "capture", id, "--trim"); !strings.Contains(out, "\n7\n8\n") {
			t.Fatalf("screen = %q, want the loop's last lines, 7 and 8", out)
		}

		// The default of five seconds would end this wait before "last".
		typeLine(t, id, "echo first; sleep 7; echo last")
		checkWait(t, try(t, "wait", id, "--until", "idle=10s", "--for", "60s"), "idle", 0)
		if out, want := run(t, "capture", id, "--trim"), "\nfirst\nlast\n"+prompt+"\n"; !strings.HasSuffix(out, want) {
			t.Fatalf("screen = %q, want it to end with %q", out, want)
		}
	})

	t.Run("Waiting for longer than --for exits with 124 and says timeout", func(t *testing.T) {
		t.Parallel()
		// A shell never says that it is done.
		id, _ := newShell(t)
		start := time.Now()
		checkWait(t, try(t, "wait", id, "--until", "done", "--for", "3s"), "timeout", 124)
		if took := time.Since(start); took < 3*time.Second {
			t.Fatalf("the wait took %s, want at least 3s", took)
		}
		checkWait(t, try(t, "wait", id, "--until", "done", "--for", "0s"), "timeout", 124)
	})

	t.Run("Waiting for a misspelled word is refused and suggests the right one", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "wait", id, "--until", "idel", "--for", "5s"),
			`unknown --until "idel"; did you mean "idle"? (hook:idel for a hook of that name)`+"\n")
	})

	t.Run("Waiting with no --until is refused and lists what can be waited for", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		checkRefused(t, try(t, "wait", id, "--for", "10s"),
			"nothing to wait for: give --until blocked, done, error, idle, exit, or a hook\n")
	})

	t.Run("Waiting on a stopped box is refused and leaves it stopped", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		checkRefused(t, try(t, "wait", id, "--until", "idle", "--for", "10s"),
			"discobox "+id+" is stopped; wait does not start it\n")
		if got := boxState(t, list(t), id); got != "stopped" {
			t.Fatalf("STATE = %q, want %q", got, "stopped")
		}
	})

	t.Run("Waiting ends with exit when the shell exits, whatever it waits for", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		// The box stops when its first shell exits, so this is another one.
		terminal, _ := newTerminal(t, id)
		quiet(t, "send", id, "-t", terminal, "exit")
		quiet(t, "send-key", id, "-t", terminal, "Enter")
		checkWait(t, try(t, "wait", id, "-t", terminal, "--until", "exit", "--for", "30s"), "exit", 0)
		checkWait(t, try(t, "wait", id, "-t", terminal, "--until", "idle", "--for", "10s"), "exit", 0)
	})
}

// checkWait checks a finished or timed out wait: its exit code, and its one
// line, which is how it ended and then the time a later wait can go on from.
func checkWait(t *testing.T, res result, state string, code int) {
	t.Helper()
	if res.code != code {
		t.Fatalf("exit code = %d, want %d", res.code, code)
	}
	if res.stderr != "" {
		t.Fatalf("stderr = %q, want nothing", res.stderr)
	}
	got, at, _ := strings.Cut(strings.TrimSuffix(res.stdout, "\n"), " ")
	if _, err := time.Parse(time.RFC3339, at); err != nil || got != state {
		t.Fatalf("stdout = %q, want %q and a time", res.stdout, state)
	}
}
