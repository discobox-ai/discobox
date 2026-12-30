package cli

import "testing"

func TestRestart(t *testing.T) {
	t.Parallel()
	t.Run("Restarting a running box ends its processes and keeps its files", func(t *testing.T) {
		t.Parallel()
		id, _ := newShell(t)
		run(t, "exec", id, "--", "sh", "-c", "echo kept > ~/kept.txt")
		startSleep(t, id)
		before := bootOf(t, id)
		res := try(t, "restart", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " restarted\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitRestarted(t, id, before)
		if got, want := run(t, "exec", id, "--", "sh", "-c", "cat ~/kept.txt"), "kept\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		// pgrep exits with 1 when it finds no process.
		res = try(t, "exec", id, "--", "pgrep", "-x", "sleep")
		if res.code != 1 {
			t.Fatalf("exit code of pgrep = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("processes = %q, want none", res.stdout)
		}
	})

	t.Run("Restarting a stopped box starts it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		before := bootOf(t, id)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		res := try(t, "restart", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " restarted\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitRestarted(t, id, before)
	})

	t.Run("Restarting a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "restart", noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `failed to restart discobox "nosuchbox-zz9": ` + noBoxError + "failed to restart 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}

// startSleep leaves a sleep running in the terminal of a box that newShell
// made, and returns what pgrep prints for it.
func startSleep(t *testing.T, id string) string {
	t.Helper()
	run(t, "send", id, "nohup sleep 98765 >/dev/null 2>&1 &")
	run(t, "send-key", id, "Enter")
	return run(t, "exec", id, "--", "timeout", "30", "sh", "-c", "until pgrep -x sleep; do :; done")
}
