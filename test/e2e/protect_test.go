package e2e

import "testing"

func TestProtect(t *testing.T) {
	t.Parallel()
	t.Run("Protecting a box makes rm and purge refuse it, and it keeps running", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "protect", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " protected\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitColumn(t, id, "PROTECTED", "yes")

		res = try(t, "rm", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "failed to archive discobox \"" + id + "\": request failed: 409 Conflict: sandbox " + id + " is protected, so it cannot be archived or purged; a person clears the protection with `discobox unprotect " + id + "`\nfailed to archive 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}

		res = try(t, "admin", "box", "purge", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "failed to purge discobox \"" + id + "\": request failed: 409 Conflict: sandbox " + id + " is protected, so it cannot be archived or purged; a person clears the protection with `discobox unprotect " + id + "`\nfailed to purge 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitState(t, id, "running")
		waitColumn(t, id, "PROTECTED", "yes")
	})

	t.Run("Protecting a box that is already protected succeeds and changes nothing", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "protect", id)
		res := try(t, "protect", boxName(t, "box"))
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " protected\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitColumn(t, id, "PROTECTED", "yes")
	})

	t.Run("Protecting an archived box is refused, and says to unarchive it first", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "rm", id)
		waitState(t, id, "archived")
		res := try(t, "protect", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "failed to protect discobox \"" + id + "\": request failed: 409 Conflict: an archived sandbox cannot be protected; unarchive it first\nfailed to protect 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitColumn(t, id, "PROTECTED", "-")
	})

	t.Run("Protecting a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "protect", noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `failed to protect discobox "nosuchbox-zz9": ` + noBoxError + "failed to protect 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}
