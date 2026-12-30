package cli

import "testing"

func TestPause(t *testing.T) {
	t.Parallel()
	t.Run("Pausing a box freezes it, and starting it goes on with the same processes", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		process := startSleep(t, id)
		res := try(t, "pause", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " paused\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitState(t, id, "paused")
		if got, want := run(t, "start", id), id+" started\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		waitState(t, id, "running")
		if got := run(t, "exec", id, "--", "pgrep", "-x", "sleep"); got != process {
			t.Fatalf("process = %q, want %q", got, process)
		}
	})

	t.Run("Executing in a paused box resumes it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "pause", id)
		waitState(t, id, "paused")
		if got, want := run(t, "exec", id, "--", "echo", "hi"), "hi\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		waitState(t, id, "running")
	})

	t.Run("Pausing a stopped box is refused and leaves it stopped", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		res := try(t, "pause", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "failed to pause discobox \"" + id + "\": request failed: 409 Conflict: cannot suspend sandbox: it is not running\nfailed to pause 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitState(t, id, "stopped")
	})

	t.Run("Pausing a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "pause", noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `failed to pause discobox "nosuchbox-zz9": ` + noBoxError + "failed to pause 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}
