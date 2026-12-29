package cli

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestRm(t *testing.T) {
	t.Parallel()
	t.Run("Removing a box archives it and says until when it is kept and how to restore it", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "rm", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " archived\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if want := archiveNotice(id); !want.MatchString(res.stderr) {
			t.Fatalf("stderr = %q, want a match of %q", res.stderr, want)
		}
		waitState(t, id, "archived")
		if out := list(t, "-q"); out != "" {
			t.Fatalf("boxes = %q, want none", out)
		}
	})

	t.Run("Removing by a name two boxes share is refused, with both IDs, and archives neither", func(t *testing.T) {
		t.Parallel()
		a := newNamedBox(t, "twin")
		b := newNamedBox(t, "twin")
		name := boxName(t, "twin")
		res := try(t, "rm", name)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stdout != "" {
			t.Fatalf("stdout = %q, want nothing", res.stdout)
		}
		// The IDs come in either order.
		refusal := func(first, second string) string {
			return fmt.Sprintf("failed to archive discobox %q: %q names more than one discobox (%s, %s); use the discobox ID\nfailed to archive 1 discobox\n", name, name, first, second)
		}
		if res.stderr != refusal(a, b) && res.stderr != refusal(b, a) {
			t.Fatalf("stderr = %q, want %q", res.stderr, refusal(a, b))
		}
		waitState(t, a, "running")
		waitState(t, b, "running")
	})

	t.Run("Removing a box and one that does not exist archives the first and fails for the other", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "rm", noBox, id)
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if want := id + " archived\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		for _, want := range []string{`failed to archive discobox "nosuchbox-zz9": ` + noBoxError, id + " is kept until ", "failed to archive 1 discobox\n"} {
			if !strings.Contains(res.stderr, want) {
				t.Fatalf("stderr = %q, want it to contain %q", res.stderr, want)
			}
		}
		waitState(t, id, "archived")
	})

	t.Run("Removing with -o json writes the result on stdout and keeps the notice on stderr", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		res := try(t, "rm", "-o", "json", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		var got boxOutcomes
		parseJSON(t, res.stdout, &got)
		if want := []map[string]string{{"argument": id, "id": id, "result": "archived"}}; !reflect.DeepEqual(got.Results, want) {
			t.Fatalf("results = %q, want %q", got.Results, want)
		}
		if want := archiveNotice(id); !want.MatchString(res.stderr) {
			t.Fatalf("stderr = %q, want a match of %q", res.stderr, want)
		}
	})

	t.Run("Removing a box that is already archived succeeds and does not put its purge off", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "rm", id)
		waitState(t, id, "archived")
		since := archivedAt(t, id)
		res := try(t, "rm", id)
		if res.code != 0 {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		if want := id + " archived\n"; res.stdout != want {
			t.Fatalf("stdout = %q, want %q", res.stdout, want)
		}
		if want := archiveNotice(id); !want.MatchString(res.stderr) {
			t.Fatalf("stderr = %q, want a match of %q", res.stderr, want)
		}
		again := try(t, "rm", id)
		if again.code != 0 {
			t.Fatalf("exit code = %d, want 0", again.code)
		}
		if again.stderr != res.stderr {
			t.Fatalf("stderr of the next rm = %q, want %q", again.stderr, res.stderr)
		}
		if got := archivedAt(t, id); got != since {
			t.Fatalf("time it was archived = %q, want %q", got, since)
		}
	})

	t.Run("Removing is also spelled delete, remove and archive", func(t *testing.T) {
		t.Parallel()
		help := run(t, "rm", "--help")
		if want := "\n  rm, delete, remove, archive\n"; !strings.Contains(help, want) {
			t.Fatalf("stdout = %q, want it to contain %q", help, want)
		}
		for _, alias := range []string{"delete", "remove", "archive"} {
			if got := run(t, alias, "--help"); got != help {
				t.Fatalf("help of %s = %q, want %q", alias, got, help)
			}
		}

		// Each of them archives a box.
		for _, alias := range []string{"delete", "remove", "archive"} {
			id := newNamedBox(t, alias)
			if got, want := run(t, alias, id), id+" archived\n"; got != want {
				t.Fatalf("stdout of %s = %q, want %q", alias, got, want)
			}
			waitState(t, id, "archived")
		}
	})
}

// archiveNotice matches the whole of what `discobox rm` says on stderr of a box
// it archived.
func archiveNotice(id string) *regexp.Regexp {
	return regexp.MustCompile(`^` + id + ` is kept until .+ \(archive retention .+\) and then purged; until then "discobox admin box unarchive ` + id + `" restores it\n$`)
}

// archivedAt is when the box was archived, which its purge is counted from. The
// notice shows it to the minute only.
func archivedAt(t *testing.T, id string) string {
	t.Helper()
	out := run(t, "-o", "json", "admin", "box", "get", id)
	var box struct {
		Runtime struct{ StateChangedAt string }
	}
	if err := json.Unmarshal([]byte(out), &box); err != nil || box.Runtime.StateChangedAt == "" {
		t.Fatalf("stdout = %q, want a runtime.stateChangedAt: %v", out, err)
	}
	return box.Runtime.StateChangedAt
}
