package cli

import (
	"strings"
	"testing"
)

func TestStart(t *testing.T) {
	t.Parallel()
	t.Run("Starting a stopped box brings it back with the same ID and files", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "exec", id, "--", "sh", "-c", "echo kept > ~/kept.txt")
		before := bootOf(t, id)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		res := try(t, "start", boxName(t, "box"))
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " started\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitRestarted(t, id, before)
		if got, want := run(t, "exec", id, "--", "sh", "-c", "cat ~/kept.txt"), "kept\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Starting a box that is already running succeeds and leaves it running", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		// A file in memory is gone if the box is started again.
		run(t, "exec", id, "--", "sh", "-c", "echo up > /dev/shm/up.txt")
		res := try(t, "start", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " started\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitState(t, id, "running")
		if got, want := run(t, "exec", id, "--", "cat", "/dev/shm/up.txt"), "up\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Starting an archived box is refused and leaves it archived", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "rm", id)
		waitState(t, id, "archived")
		res := try(t, "start", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		for _, want := range []string{"failed to start discobox \"" + id + "\": ", "archived", "failed to start 1 discobox\n"} {
			if !strings.Contains(res.stderr, want) {
				t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
			}
		}
		waitState(t, id, "archived")
	})

	t.Run("Starting a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "start", noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `failed to start discobox "nosuchbox-zz9": ` + noBoxError + "failed to start 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}
