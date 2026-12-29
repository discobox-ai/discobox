package cli

import "testing"

func TestUnprotect(t *testing.T) {
	t.Parallel()
	t.Run("Unprotecting a protected box lets it be removed again", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "protect", id)
		waitColumn(t, id, "PROTECTED", "yes")
		res := try(t, "unprotect", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " unprotected\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitColumn(t, id, "PROTECTED", "-")

		res = try(t, "rm", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " archived\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if want := archiveNotice(id); !want.MatchString(res.stderr) {
			t.Fatalf("stderr = %q, want a match of %q", res.stderr, want)
		}
	})

	t.Run("Unprotecting a box that is not protected succeeds and changes nothing", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "unprotect", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " unprotected\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitColumn(t, id, "PROTECTED", "-")
	})

	t.Run("Unprotecting a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "unprotect", noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := `failed to unprotect discobox "nosuchbox-zz9": ` + noBoxError + "failed to unprotect 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}
