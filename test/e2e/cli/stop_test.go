package cli

import (
	"reflect"
	"strings"
	"testing"
)

// boxOutcomes is what `stop -o json` and `rm -o json` print. Each result is a
// map, so that a key it should not have shows.
type boxOutcomes struct {
	Results []map[string]string `json:"results"`
}

func TestStop(t *testing.T) {
	t.Parallel()
	t.Run("Stopping a box ends what runs in it and keeps its files", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "exec", id, "--", "sh", "-c", "echo kept > ~/kept.txt; echo gone > /dev/shm/gone.txt")
		before := bootOf(t, id)
		res := try(t, "stop", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " stopped\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitState(t, id, "stopped")
		run(t, "start", id)
		waitRestarted(t, id, before)
		if got, want := run(t, "exec", id, "--", "sh", "-c", "cat ~/kept.txt; ls /dev/shm/gone.txt 2>/dev/null || true"), "kept\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Stopping several boxes reports each in the order given", func(t *testing.T) {
		t.Parallel()
		a := newNamedBox(t, "a")
		b := newNamedBox(t, "b")
		res := try(t, "stop", boxName(t, "b"), a)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := b + " stopped\n" + a + " stopped\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitState(t, a, "stopped")
		waitState(t, b, "stopped")
	})

	t.Run("Stopping a box and one that does not exist stops the first and fails for the other", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "stop", noBox, id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if want := id + " stopped\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if want := `failed to stop discobox "nosuchbox-zz9": ` + noBoxError + "failed to stop 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitState(t, id, "stopped")
	})

	t.Run("Stopping with -o json writes a result or an error for each box", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		stopped := map[string]string{"argument": id, "id": id, "result": "stopped"}
		var got boxOutcomes
		parseJSON(t, run(t, "stop", "-o", "json", id), &got)
		if want := []map[string]string{stopped}; !reflect.DeepEqual(got.Results, want) {
			t.Fatalf("results = %q, want %q", got.Results, want)
		}

		// A box that does not exist gets an error entry, and the command fails.
		res := try(t, "stop", "-o", "json", id, noBox)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		got = boxOutcomes{}
		parseJSON(t, res.stdout, &got)
		if want := []map[string]string{stopped, {"argument": noBox, "error": strings.TrimSpace(noBoxError)}}; !reflect.DeepEqual(got.Results, want) {
			t.Fatalf("results = %q, want %q", got.Results, want)
		}
		if want := `failed to stop discobox "nosuchbox-zz9": ` + noBoxError + "failed to stop 1 discobox\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitState(t, id, "stopped")
	})

	t.Run("Stopping a box that is already stopped succeeds and changes nothing", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		res := try(t, "stop", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " stopped\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitState(t, id, "stopped")
	})

	t.Run("Stopping without naming a box is refused", func(t *testing.T) {
		t.Parallel()
		res := try(t, "stop")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "requires at least 1 arg(s), only received 0\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})
}
