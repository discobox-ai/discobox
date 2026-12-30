package cli

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// boxEvent is the part of a line of `events -o json` that the tests check.
type boxEvent struct {
	ID, Event string
	Data      struct{ SandboxID, State, DisplayState string }
}

func TestEvents(t *testing.T) {
	t.Parallel()
	t.Run("Following a box with -o json prints a line of JSON for each state it goes through", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		events := follow(t, "events", id, "-o", "json")
		seen := waitDisplayState(t, events, 0, id, "running")
		run(t, "stop", id)
		seen = waitDisplayState(t, events, seen, id, "stopping")
		seen = waitDisplayState(t, events, seen, id, "stopped")
		run(t, "start", id)
		seen = waitDisplayState(t, events, seen, id, "starting")
		waitDisplayState(t, events, seen, id, "running")
		for _, line := range events.lines() {
			if event := parseEvent(t, line); event.Data.SandboxID != id || event.Data.State != "ready" {
				t.Fatalf("event = %s, want one of box %s, whose state stays ready", line, id)
			}
		}
	})

	t.Run("Following a box prints a table line when it is paused and when it runs again", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		events := follow(t, "events", id)
		seen := waitEventLine(t, events, 0, id, "updated", "state=ready  power=running")
		run(t, "pause", id)
		seen = waitEventLine(t, events, seen, id, "updated", "state=ready  power=suspended")
		waitState(t, id, "paused")
		run(t, "start", id)
		waitEventLine(t, events, seen, id, "updated", "state=ready  power=running")
	})

	t.Run("Following a box prints nothing for what is typed into its shell", func(t *testing.T) {
		t.Parallel()
		id, prompt := newShell(t)
		events := follow(t, "events", id, "-o", "json")
		waitDisplayState(t, events, 0, id, "running")
		seen := len(events.lines())
		typeLine(t, id, "echo typed")
		waitScreen(t, id, prompt+" echo typed", "typed", prompt)
		// The server hears what a box's agent reports within 15 seconds, so an
		// event for the typing would come by then.
		time.Sleep(20 * time.Second)
		if lines := events.lines(); len(lines) != seen {
			t.Fatalf("events after the typing = %q, want none", lines[seen:])
		}
		// The stream still works: the next event is the stop's.
		run(t, "stop", id)
		waitDisplayState(t, events, seen, id, "stopping")
		if event := parseEvent(t, events.lines()[seen]); event.Data.DisplayState != "stopping" {
			t.Fatalf("first event after the stop = %+v, want stopping", event)
		}
	})

	t.Run("Following every box prints the events of this one among them", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		events := follow(t, "events", "-o", "json")
		seen := waitDisplayState(t, events, 0, id, "running")
		run(t, "stop", id)
		seen = waitDisplayState(t, events, seen, id, "stopping")
		waitDisplayState(t, events, seen, id, "stopped")
	})

	t.Run("Following a box that does not exist says how to find the right one", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "events", noBox), noBoxError)
	})

	t.Run("Following a box prints when it is archived and when it is deleted", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		events := follow(t, "events", id)
		seen := waitEventLine(t, events, 0, id, "updated", "state=ready  power=running")
		run(t, "rm", id)
		seen = waitEventLine(t, events, seen, id, "updated", "state=ready  desired=archived")
		seen = waitEventLine(t, events, seen, id, "updated", "state=archived  desired=archived")
		// A purge the server can't finish at once fails, and goes on in the
		// background.
		if res := try(t, "admin", "box", "purge", id); res.code != 0 && !strings.Contains(res.stderr, "it will be retried in the background") {
			t.Fatalf("exit code = %d, want 0", res.code)
		}
		waitEventLine(t, events, seen, id, "deleted", "state=deleted")
	})
}

// parseEvent decodes one line of `events -o json`.
func parseEvent(t *testing.T, line string) boxEvent {
	t.Helper()
	var event boxEvent
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		t.Fatalf("line = %q, want JSON: %v", line, err)
	}
	return event
}

// waitDisplayState waits until `events -o json` prints, after its first skip
// lines, that the box is in this state, and returns how many lines there are up
// to that one.
func waitDisplayState(t *testing.T, events *stream, skip int, id, state string) int {
	t.Helper()
	return events.waitLine(t, skip, "box "+id+" "+state, func(line string) bool {
		event := parseEvent(t, line)
		return event.Event == "sandbox.updated" && event.Data.SandboxID == id && event.Data.DisplayState == state
	})
}

// waitEventLine waits until `events` prints, after its first skip lines, a line
// of the test's one box with this event and these fields first, and returns how
// many lines there are up to that one.
func waitEventLine(t *testing.T, events *stream, skip int, id, event, fields string) int {
	t.Helper()
	want := "  " + event + "  " + boxName(t, "box") + "  " + id + "  " + fields + "  "
	line := regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d` + regexp.QuoteMeta(want) + `.*tags=` + regexp.QuoteMeta(me(t).tag) + `$`)
	return events.waitLine(t, skip, "a time and then "+want, line.MatchString)
}
