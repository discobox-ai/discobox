package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type raised struct{ title, body string }

// The notifier announces what is waiting when it starts, then only what is
// new: a reconnect and a reset re-send state it has seen and announce
// nothing, and a request and a refusal arriving later are announced with
// what the inbox and the refusals say about them.
func TestNotifierAnnouncesEachNewWaitOnce(t *testing.T) {
	var (
		mu          sync.Mutex
		connections int
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/events"):
			mu.Lock()
			connections++
			n := connections
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			event := func(id int, typ, sandbox, extra string) {
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: {\"sandboxId\":%q,\"name\":%q,\"state\":\"ready\"%s}\n\n", id, typ, sandbox, sandbox+"-name", extra)
			}
			switch n {
			case 1:
				fmt.Fprint(w, "retry: 10\n\n")
				event(1, "sandbox.created", "sbx_a", `,"approvals":[{"id":"sreq_1","kind":"credential"}]`)
				event(2, "sandbox.created", "sbx_b", "")
				// The connection drops here.
			case 2:
				fmt.Fprint(w, "event: reset\ndata: {}\n\n")
				event(3, "sandbox.updated", "sbx_a", `,"approvals":[{"id":"sreq_1","kind":"credential"}]`)
				// A harness's refusal is on every box running it, and is
				// announced on the first.
				refusal := `"rejections":[{"secretId":"sec_1","host":"api.github.com","firstSeen":"2026-12-01T00:00:00Z","harnessConfigId":"hc_1"}]`
				event(4, "sandbox.updated", "sbx_c", ","+refusal)
				event(5, "sandbox.updated", "sbx_b", `,"approvals":[{"id":"htr_2","kind":"trust"}],`+refusal)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		case strings.HasSuffix(r.URL.Path, "/sandboxes/sbx_a"):
			// Renamed: `ls` shows box-a, not the handle the event carries.
			_, _ = w.Write([]byte(listedSandboxJSON("sbx_a", "2026-01-01T00:00:00Z")))
		case strings.HasSuffix(r.URL.Path, "/approval-requests"):
			_, _ = w.Write([]byte(`{"approvalRequests":[` +
				`{"kind":"credential","credential":{"id":"sreq_1","projectId":"proj_1","sandboxId":"sbx_a","requestedBy":"agent","status":"pending","name":"github","justification":"the task asks me\nto open a PR","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}},` +
				`{"kind":"trust","trust":{"id":"htr_2","projectId":"proj_1","sandboxId":"sbx_b","host":"k8s.internal","requestedBy":"agent","status":"pending","justification":"deploy","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/secret-rejections"):
			_, _ = w.Write([]byte(`{"secretRejections":[{"projectId":"proj_1","secretId":"sec_1","secretName":"gh-token\u001b[2J","host":"api.github.com","reason":"refresh-failed","count":1,` +
				`"firstSeenAt":"2026-12-01T00:00:00Z","lastSeenAt":"2026-12-01T00:00:00Z"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var got []raised
	var out, bell bytes.Buffer
	n := &notifier{
		out:  &out,
		bell: &bell,
		raise: func(_ context.Context, title, body string) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, raised{title, body})
			if len(got) == 3 {
				cancel()
			}
			return nil
		},
		now: time.Now,
	}
	app := &App{serverURL: srv.URL, autoStart: autoStartServerFalse, projectID: "proj_1"}
	done := make(chan error, 1)
	go func() { done <- n.follow(ctx, &server{name: "local", primary: true, app: app}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("follow did not end when its context did")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("raised %d notifications: %+v, want three", len(got), got)
	}
	if got[0].title != "box-a is waiting on you" || got[0].body != "credential request (github): the task asks me to open a PR" {
		t.Fatalf("first notification = %+v", got[0])
	}
	if got[1].title != "sbx_c-name is waiting on you" || got[1].body != "credential "+terminalSafe("gh-token\x1b[2J")+" refused by api.github.com" {
		t.Fatalf("second notification = %+v", got[1])
	}
	if got[2].title != "sbx_b-name is waiting on you" || got[2].body != "trust of k8s.internal: deploy" {
		t.Fatalf("third notification = %+v, want the trust request alone: the refusal was announced", got[2])
	}
	if bell.Len() != 0 {
		t.Fatalf("rang the bell %q with the desktop answering and no --bell", bell.String())
	}
	if !strings.Contains(out.String(), "box-a is waiting on you: credential request (github)") {
		t.Fatalf("printed:\n%s\nwant a line per notification", out.String())
	}
}

// A desktop that cannot be told is said once, and the bell rings instead for
// each notification.
func TestNotifierFallsBackToTheBell(t *testing.T) {
	var out, bell bytes.Buffer
	n := &notifier{
		out:   &out,
		bell:  &bell,
		raise: func(context.Context, string, string) error { return errors.New("no session bus") },
		now:   time.Now,
	}
	n.announce(context.Background(), "a", []string{"credential request"})
	n.announce(context.Background(), "b", []string{"credential request"})
	if bell.String() != "\a\a" {
		t.Fatalf("bell = %q, want one ring per notification", bell.String())
	}
	if c := strings.Count(out.String(), "no session bus"); c != 1 {
		t.Fatalf("printed:\n%s\nwant the desktop's failure said once", out.String())
	}

	bell.Reset()
	n = &notifier{out: &out, bell: &bell, ring: true, raise: func(context.Context, string, string) error { return nil }, now: time.Now}
	n.announce(context.Background(), "a", []string{"credential request"})
	if bell.String() != "\a" {
		t.Fatalf("--bell rang %q, want the bell beside the desktop", bell.String())
	}
}

// A notification lists at most a few waits and says how many more.
func TestNotifierCapsALongNotification(t *testing.T) {
	var body string
	n := &notifier{out: &bytes.Buffer{}, bell: &bytes.Buffer{}, now: time.Now,
		raise: func(_ context.Context, _, b string) error { body = b; return nil }}
	n.announce(context.Background(), "a", []string{"1", "2", "3", "4", "5"})
	if body != "1\n2\n3\nand 2 more" {
		t.Fatalf("body = %q", body)
	}
}

// One notifier per user: a second refuses to start.
func TestASecondNotifierRefusesToStart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	setHome(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first notifier asks for the stream only once it holds the lock, so
	// the second is started after that: started at once, either could win.
	streaming := make(chan struct{}, 1)
	srv := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case streaming <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	first := NewRootCommand()
	first.SetArgs([]string{"--server", srv.URL, "--project", "proj_1", "notify"})
	first.SetOut(&bytes.Buffer{})
	first.SetErr(&bytes.Buffer{})
	done := make(chan error, 1)
	go func() { done <- first.ExecuteContext(ctx) }()
	select {
	case <-streaming:
	case err := <-done:
		t.Fatalf("first notifier ended before following: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("first notifier never asked for the stream")
	}

	second := NewRootCommand()
	second.SetArgs([]string{"--server", srv.URL, "--project", "proj_1", "notify"})
	second.SetOut(&bytes.Buffer{})
	second.SetErr(&bytes.Buffer{})
	short, stop := context.WithTimeout(ctx, 10*time.Second)
	err := second.ExecuteContext(short)
	stop()
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second notifier: %v, want it refused while the first runs", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("first notifier: %v", err)
	}
}
