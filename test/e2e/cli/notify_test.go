package cli

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// notify tells of every box on the server, so each test looks for the lines
// of its own box. On Linux the tests' CLI has no desktop to tell, as me sets it
// up, so notify also prints a line that says so. On macOS it raises real
// notifications.
//
// The tests of TestNotify run one after another. notify rings for a request of
// any box, so a request of another test could otherwise make the bell that the
// --bell test waits for.
func TestNotify(t *testing.T) {
	t.Parallel()
	t.Run("Watching a box that asks for nothing prints nothing about it until it asks", func(t *testing.T) {
		id := newBox(t)
		notify := follow(t, "notify")
		staysQuiet(t, notify, "box")
		// It was watching all along: a request made now is told.
		requestAccess(t, id)
		waitTold(t, notify, "box")
	})

	t.Run("A request that is already waiting is told in one line with the box and the reason", func(t *testing.T) {
		id, other := newBox(t), newNamedBox(t, "other")
		requestAccess(t, id)
		notify := follow(t, "notify")
		waitTold(t, notify, "box")
		// The box's later events carry the request too. notify handles events
		// in order, so it is past them once it tells of the other box.
		run(t, "stop", id)
		waitState(t, id, "stopped")
		requestAccess(t, other)
		waitTold(t, notify, "other")
		if told := toldOf(t, notify, "box"); len(told) != 1 {
			t.Fatalf("lines about the box = %q, want one", told)
		}
	})

	t.Run("Watching with --bell rings the terminal bell for a request", func(t *testing.T) {
		requestAccess(t, newBox(t))
		notify := follow(t, "notify", "--bell")
		waitTold(t, notify, "box")
		// The bell follows the line, on stderr. With no desktop to tell, notify
		// rings without --bell too, so on Linux this can't tell that --bell is
		// what rang.
		for end := time.Now().Add(waitLimit); !strings.Contains(notify.stderr.String(), "\a"); time.Sleep(200 * time.Millisecond) {
			checkTime(t, me(t))
			notify.running(t)
			if time.Now().After(end) {
				t.Fatalf("stderr = %q, want a bell character", notify.stderr.String())
			}
		}
	})

	t.Run("A second notify is refused while one runs, and names its process", func(t *testing.T) {
		requestAccess(t, newBox(t))
		first := follow(t, "notify")
		// The first one holds the lock by the time it prints.
		waitTold(t, first, "box")
		checkRefused(t, try(t, "notify"), fmt.Sprintf("discobox notify is already running (pid %d)\n", first.cmd.Process.Pid))
		first.running(t)
	})

	t.Run("A request that was denied before notify started is not told", func(t *testing.T) {
		denied, waiting := newNamedBox(t, "denied"), newNamedBox(t, "waiting")
		request := requestAccess(t, denied)
		requestAccess(t, waiting)
		run(t, "api-access", "deny", request)
		notify := follow(t, "notify")
		// notify has read the server's requests once it tells of the other box.
		waitTold(t, notify, "waiting")
		staysQuiet(t, notify, "denied")
	})

	t.Run("An argument is refused", func(t *testing.T) {
		checkRefused(t, try(t, "notify", "extra"), "unknown command \"extra\" for \"discobox notify\"\n")
	})

	t.Run("An option that does not exist is refused", func(t *testing.T) {
		checkRefused(t, try(t, "notify", "--nope"), "unknown flag: --nope\n")
	})
}

// requestAccess has the box ask for API access, which leaves a request waiting
// for a person, and returns the request's ID.
func requestAccess(t *testing.T, id string) string {
	t.Helper()
	// The command waits for the answer. The test's end stops it.
	follow(t, "exec", id, "--", "discobox", "api-access", "request", "--reason", accessReason(t))
	p := me(t)
	var request string
	wait(t, id, "asking for API access", func() (string, error) {
		requests, err := accessRequests(p.Client)
		if err != nil {
			return "", err
		}
		for _, r := range requests {
			if r.RequesterSandboxID == id && r.Status == "pending" {
				request = r.ID
				return "asking for API access", nil
			}
		}
		return "asking for nothing", nil
	})
	return request
}

// accessReason is the reason the test's boxes give for their requests.
func accessReason(t *testing.T) string {
	t.Helper()
	return me(t).name + " notify test"
}

// toldOf are the lines notify has printed about the test's box called name.
func toldOf(t *testing.T, notify *stream, name string) []string {
	t.Helper()
	var told []string
	for _, line := range notify.lines() {
		if strings.Contains(line, boxName(t, name)+" is waiting on you") {
			told = append(told, line)
		}
	}
	return told
}

// waitTold waits until notify prints the whole line for the request of the
// test's box called name.
func waitTold(t *testing.T, notify *stream, name string) {
	t.Helper()
	want := boxName(t, name) + " is waiting on you: discobox API access: " + accessReason(t)
	line := regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d  ` + regexp.QuoteMeta(want) + `$`)
	notify.waitLine(t, 0, "a time and then "+want, line.MatchString)
}

// staysQuiet checks that notify runs on and prints nothing about
// the test's box called name.
func staysQuiet(t *testing.T, notify *stream, name string) {
	t.Helper()
	// The server hears what a box's agent reports within 15 seconds, so an event
	// that would make notify print comes by then.
	time.Sleep(20 * time.Second)
	notify.running(t)
	if told := toldOf(t, notify, name); len(told) != 0 {
		t.Fatalf("lines about the box = %q, want none", told)
	}
}
