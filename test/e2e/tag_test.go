package e2e

import (
	"maps"
	"strings"
	"testing"
)

func TestTag(t *testing.T) {
	t.Parallel()
	t.Run("Tagging a box prints all its tags, and ls finds it by them", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "tag", id, "wip", "ticket=ENG-1")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := me(t).tag + "\nticket=ENG-1\nwip\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
		for _, tag := range []string{"wip", "ticket=ENG-1"} {
			if got, want := list(t, "-q", "--tag", tag), id+"\n"; got != want {
				t.Fatalf("boxes tagged %s = %q, want %q", tag, got, want)
			}
		}

		// Setting a tag again replaces its value.
		if got, want := run(t, "tag", id, "ticket=ENG-9"), me(t).tag+"\nticket=ENG-9\nwip\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if got, want := list(t, "-q", "--tag", "ticket=ENG-9"), id+"\n"; got != want {
			t.Fatalf("boxes tagged ticket=ENG-9 = %q, want %q", got, want)
		}
		if got := list(t, "-q", "--tag", "ticket=ENG-1"); got != "" {
			t.Fatalf("boxes tagged ticket=ENG-1 = %q, want none", got)
		}
	})

	t.Run("Tagging with --rm removes a tag, and one the box does not have is no error", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "tag", id, "wip", "ticket=ENG-1")
		if got, want := run(t, "tag", id, "--rm", "wip"), me(t).tag+"\nticket=ENG-1\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if got := list(t, "-q", "--tag", "wip"); got != "" {
			t.Fatalf("boxes tagged wip = %q, want none", got)
		}
		res := try(t, "tag", id, "--rm", "nosuchtag")
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := me(t).tag + "\nticket=ENG-1\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if res.stderr != "" {
			t.Fatalf("stderr = %q, want nothing", res.stderr)
		}
	})

	t.Run("Tagging with --description sets the description, and an empty one clears it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "tag", id, "--description", "Fix the test")
		if got, want := listJSON(t).Sandboxes[0].Meta["description"], "Fix the test"; got != want {
			t.Fatalf("description = %q, want %q", got, want)
		}
		run(t, "tag", id, "--description", "")
		if got, ok := listJSON(t).Sandboxes[0].Meta["description"]; ok {
			t.Fatalf("description = %q, want none", got)
		}
	})

	t.Run("Tagging with nothing to change says what to give", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "tag", id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		if want := "nothing to change: give a KEY[=VALUE] to set, --rm KEY, or --description\n"; res.stderr != want {
			t.Fatalf("stderr = %q, want %q", res.stderr, want)
		}
	})

	t.Run("Tagging with an invalid key is refused, and says what is wrong with it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		for _, tc := range []struct{ tag, want string }{
			{"=novalue", `tag "=novalue": a tag key cannot be empty` + "\n"},
			{"bad key", `tag "bad key": tag key "bad key" cannot contain whitespace or control characters` + "\n"},
			{"a,b", `tag "a,b": tag key "a,b" cannot contain ','` + "\n"},
		} {
			res := try(t, "tag", id, tc.tag)
			if res.code != 1 {
				t.Fatalf("exit code = %d, want 1", res.code)
			}
			if res.stdout != "" {
				t.Fatalf("stdout = %q, want nothing", res.stdout)
			}
			if res.stderr != tc.want {
				t.Fatalf("stderr = %q, want %q", res.stderr, tc.want)
			}
		}
		// None of them was set.
		if got, want := run(t, "tag", id, "good"), me(t).tag+"\ngood\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Tagging a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		res := try(t, "tag", noBox, "wip")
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

	t.Run("Tagging with -o json writes the box's ID, description and tags", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		var got struct {
			ID          string            `json:"id"`
			Description *string           `json:"description"`
			Tags        map[string]string `json:"tags"`
		}
		parseJSON(t, run(t, "tag", "-o", "json", id, "label"), &got)
		if got.ID != id {
			t.Fatalf("id = %q, want %q", got.ID, id)
		}
		if got.Description == nil || *got.Description != "" {
			t.Fatalf("description = %v, want an empty one", got.Description)
		}
		_, value, _ := strings.Cut(me(t).tag, "=")
		if want := map[string]string{cleanupTag: value, "label": ""}; !maps.Equal(got.Tags, want) {
			t.Fatalf("tags = %q, want %q", got.Tags, want)
		}
	})
}
