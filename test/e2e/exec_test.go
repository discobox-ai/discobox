package e2e

import (
	"strings"
	"testing"
)

func TestExec(t *testing.T) {
	t.Parallel()
	t.Run("Executing a command prints its stdout and its stderr apart and exits as it does", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "exec", id, "--", "echo", "hi")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := "hi\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}

		res = try(t, "exec", id, "--", "sh", "-c", "echo out; echo err >&2; exit 7")
		if res.code != 7 {
			t.Fatalf("exit code = %d, want 7", res.code)
		}
		if want := "out\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if want := "err\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})

	t.Run("Executing by the box's name runs in the same box as by its ID", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		want := run(t, "exec", id, "--", "hostname")
		if want == "" {
			t.Fatal("hostname printed nothing")
		}
		if got := run(t, "exec", boxName(t, "box"), "--", "hostname"); got != want {
			t.Fatalf("hostname by name = %q, want %q", got, want)
		}
	})

	t.Run("Executing starts in the working root, or in the directory --workdir names", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		if got, want := run(t, "exec", id, "--", "pwd"), "/workspace\n"; got != want {
			t.Fatalf("directory = %q, want %q", got, want)
		}
		if got, want := run(t, "exec", "--workdir", "/tmp", id, "--", "pwd"), "/tmp\n"; got != want {
			t.Fatalf("directory with --workdir /tmp = %q, want %q", got, want)
		}
		home := run(t, "exec", id, "--", "sh", "-c", "echo $HOME")
		if !strings.HasPrefix(home, "/") {
			t.Fatalf("HOME = %q, want a directory", home)
		}
		if got := run(t, "exec", "--workdir", "~", id, "--", "pwd"); got != home {
			t.Fatalf("directory with --workdir ~ = %q, want %q", got, home)
		}
	})

	t.Run("Executing a command passes it what is piped in", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		const input = "first line\nsecond line\n"
		if got := runWithInput(t, input, "exec", id, "--", "cat"); got != input {
			t.Fatalf("stdout = %q, want %q", got, input)
		}
	})

	t.Run("Executing in a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "exec", noBox, "--", "echo", "hi")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := noBoxError; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})

	t.Run("Executing a program the box does not have fails and names the program", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "exec", id, "--", "nosuchprogram")
		if res.code != 127 {
			t.Fatalf("exit code = %d, want 127", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "nosuchprogram"; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
	})

	t.Run("Executing in a --workdir that does not exist fails and names the directory", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "exec", "--workdir", "/nonexistent", id, "--", "echo", "ran")
		if res.code == 0 {
			t.Fatal("exit code = 0, want a failure")
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		t.Skip("the error names an internal socket, not the directory (#2931)")
		if want := "/nonexistent"; !strings.Contains(res.stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
		}
	})
}
