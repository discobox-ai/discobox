package cli

import (
	"fmt"
	"strings"
	"testing"
)

func TestRename(t *testing.T) {
	t.Parallel()
	t.Run("Renaming a box lists it by the new name, and the old one no longer finds it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		name := boxName(t, "my new name")
		res := try(t, "rename", boxName(t, "box"), name)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := name + "\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		waitColumn(t, id, "NAME", name)

		res = try(t, "rename", boxName(t, "box"), boxName(t, "other"))
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := fmt.Sprintf("no discobox named %q; run `discobox ls` to see them, or write the discobox ID\n", boxName(t, "box")); res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}

		// A name with spaces finds the box.
		if got, want := run(t, "rename", name, boxName(t, "third")), boxName(t, "third")+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		waitColumn(t, id, "NAME", boxName(t, "third"))
	})

	t.Run("Renaming a box to a name another box has is allowed", func(t *testing.T) {
		t.Parallel()
		a := newNamedBox(t, "a")
		b := newNamedBox(t, "b")
		shared := boxName(t, "b")
		if got, want := run(t, "rename", a, shared), shared+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		waitColumn(t, a, "NAME", shared)
		waitColumn(t, b, "NAME", shared)
	})

	t.Run("Renaming with no name clears it, and the box is listed by another", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "rename", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		fallback := strings.TrimSpace(res.stdout)
		if fallback == "" || strings.Contains(fallback, boxName(t, "")) {
			t.Fatalf("stdout = %q, want a name the box was not given", res.stdout)
		}
		waitColumn(t, id, "NAME", fallback)
	})

	t.Run("Renaming to an empty name is refused and the name is kept", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "rename", id, "")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "the name is empty: leave NAME out to clear the name\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
		waitColumn(t, id, "NAME", boxName(t, "box"))
	})

	t.Run("Renaming with -o json writes the box's ID and new name", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		type renamed struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		var got renamed
		parseJSON(t, run(t, "rename", "-o", "json", id, boxName(t, "json")), &got)
		if want := (renamed{ID: id, Name: boxName(t, "json")}); got != want {
			t.Fatalf("stdout = %+v, want %+v", got, want)
		}
	})
}
