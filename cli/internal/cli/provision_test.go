package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

const provisionTestStatus = `{"state":"provisioning","ready":false,"updatedAt":"2026-12-01T10:00:00Z","run":2,` +
	`"features":{"core":{"state":"ready","how":"installed","startedAt":"2026-12-01T10:00:00Z","endedAt":"2026-12-01T10:00:41Z","run":2},` +
	`"node":{"state":"provisioning","step":"install","stepStartedAt":"2026-12-01T10:00:41Z","startedAt":"2026-12-01T10:00:41Z","run":2},` +
	`"go":{"state":"pending","async":true}}}`

// The route is read at its own path, with the query asked; the items are
// listed, and with lines asked for, each is printed escaped, its item named
// when several are shown.
func TestProvisionReadsTheStreamAndPrints(t *testing.T) {
	var query string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/proj_1/sandboxes/sbx_1/agent/provision/logs" {
			t.Errorf("path = %q", r.URL.Path)
		}
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", provisionTestStatus)
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"node\",\"time\":\"2026-12-01T10:00:42Z\",\"run\":2,\"step\":\"install\",\"stream\":\"stdout\",\"text\":\"added \\u001b[31m3 packages\"}\n\n")
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"node\",\"time\":\"2026-12-01T10:00:43Z\",\"run\":2,\"step\":\"install\",\"stream\":\"agent\",\"text\":\"applied\"}\n\n")
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	printer := &provisionPrinter{cmd: cmd, withItem: true}
	err := app.readProvisionLogs(cmd.Context(), "proj_1", "sbx_1", provisionLogQuery{items: []string{"node", "core"}, tail: 7, run: 2, follow: true}, printer.items, printer.line)
	// The server ended a follow its reader had not: the stream was cut.
	if !errors.Is(err, errProvisionLogsEnded) {
		t.Fatalf("err = %v, want the follow cut", err)
	}
	if query != "follow=true&item=node&item=core&run=2&tail=7" {
		t.Errorf("query %q", query)
	}
	printed := out.String()
	for _, want := range []string{"ITEM", "core", "installed", "41s", "node", "install", "go", "pending (background)", "node | added \\x1b[31m3 packages", "node | -- install: applied"} {
		if !strings.Contains(printed, want) {
			t.Errorf("printed:\n%s\nwant %q", printed, want)
		}
	}
	if strings.Contains(printed, "\x1b") {
		t.Errorf("a raw escape reached the terminal:\n%q", printed)
	}
}

// A follow that reads nothing, not even the agent's ping, for
// provisionLogsIdle is taken for a connection gone half-open; one read to its
// end without follow is not cut.
func TestProvisionLogsFollowGoneQuiet(t *testing.T) {
	idle := provisionLogsIdle.Load()
	provisionLogsIdle.Store(int64(time.Second))
	t.Cleanup(func() { provisionLogsIdle.Store(idle) })
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", provisionTestStatus)
		if r.URL.Query().Get("follow") != "true" {
			return
		}
		// Pings keep it alive, then nothing does.
		for range 4 {
			w.(http.Flusher).Flush()
			time.Sleep(400 * time.Millisecond)
			fmt.Fprint(w, ": ping\n\n")
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	err := app.readProvisionLogs(ctx, "proj_1", "sbx_1", provisionLogQuery{follow: true}, func(provisionspec.Status) error { return nil }, func(provisionspec.LogRecord) error { return nil })
	if !errors.Is(err, errProvisionLogsQuiet) {
		t.Fatalf("err = %v, want the stream gone quiet", err)
	}
	if took := time.Since(started); took < 1600*time.Millisecond {
		t.Errorf("taken for quiet after %v, while it was pinged", took)
	}
	if err := app.readProvisionLogs(ctx, "proj_1", "sbx_1", provisionLogQuery{tail: 1}, func(provisionspec.Status) error { return nil }, func(provisionspec.LogRecord) error { return nil }); err != nil {
		t.Errorf("a read without follow: %v", err)
	}
}

// A reader slow to take a line, a pager not scrolled, is not the stream gone
// quiet: the follow goes on to the stream's own end.
func TestProvisionLogsSlowReaderIsNotQuiet(t *testing.T) {
	idle := provisionLogsIdle.Load()
	provisionLogsIdle.Store(int64(300 * time.Millisecond))
	t.Cleanup(func() { provisionLogsIdle.Store(idle) })
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", provisionTestStatus)
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"core\",\"text\":\"one\"}\n\n")
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"core\",\"text\":\"two\"}\n\n")
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	var read []string
	err := app.readProvisionLogs(context.Background(), "proj_1", "sbx_1", provisionLogQuery{follow: true}, func(provisionspec.Status) error { return nil }, func(record provisionspec.LogRecord) error {
		read = append(read, record.Text)
		time.Sleep(time.Second)
		return nil
	})
	if !errors.Is(err, errProvisionLogsEnded) || len(read) != 2 {
		t.Fatalf("err = %v after %v, want both lines and the stream's end", err, read)
	}
}

// A discobox whose route is missing on the way predates the log; one that
// is not running is refused with what the server said.
func TestProvisionLogsRefusals(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		check  func(error) bool
	}{
		{http.StatusNotFound, "404 page not found\n", func(err error) bool { return errors.Is(err, errProvisionLogsUnsupported) }},
		{http.StatusConflict, `{"error":"discobox sbx_1 is not running"}`, func(err error) bool {
			var refused *provisionLogsRefused
			return errors.As(err, &refused) && refused.code == http.StatusConflict && strings.Contains(refused.message, "not running")
		}},
	} {
		server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
			if strings.HasPrefix(tc.body, "{") {
				w.Header().Set("Content-Type", "application/json")
			} else {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
		err := app.readProvisionLogs(context.Background(), "proj_1", "sbx_1", provisionLogQuery{}, func(provisionspec.Status) error { return nil }, func(provisionspec.LogRecord) error { return nil })
		server.Close()
		if !tc.check(err) {
			t.Errorf("%d: err = %v", tc.status, err)
		}
	}
}

// A wait draws the items readiness waits for and the log of those running,
// tells a blocking item's failure with its last lines in lines that stay,
// and takes its rows down when readiness is decided.
func TestFollowProvisionWaitDrawsAndTellsAFailure(t *testing.T) {
	failed := strings.Replace(provisionTestStatus, `"node":{"state":"provisioning","step":"install"`, `"node":{"state":"failed","error":"exit status 1"`, 1)
	failed = strings.Replace(failed, `"state":"provisioning","ready":false`, `"state":"failed","ready":false`, 1)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "true" {
			t.Errorf("query %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", provisionTestStatus)
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"node\",\"stream\":\"stderr\",\"text\":\"npm ERR! nope\"}\n\n")
		fmt.Fprint(w, "event: line\ndata: {\"item\":\"go\",\"stream\":\"stdout\",\"text\":\"background chatter\"}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(3 * provisionWaitRedraw)
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", failed)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	var (
		mu      sync.Mutex
		drawn   [][]string
		printed []string
	)
	wait := provisionWait{
		line: func(string) {},
		detail: func(rows []string) {
			mu.Lock()
			defer mu.Unlock()
			drawn = append(drawn, rows)
		},
		print: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			printed = append(printed, fmt.Sprintf(format, args...))
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	told, served := app.followProvisionWait(ctx, "proj_1", "sbx_1", wait)
	if !served {
		t.Fatal("the follow failed")
	}
	if !slices.Equal(told, []string{"node"}) {
		t.Errorf("told %q, want node", told)
	}
	if ctx.Err() != nil {
		t.Fatal("the follow did not end when readiness failed")
	}
	mu.Lock()
	defer mu.Unlock()
	var sawLog bool
	for _, rows := range drawn {
		joined := strings.Join(rows, "\n")
		if strings.Contains(joined, "background chatter") || strings.Contains(joined, "  go  ") {
			t.Errorf("drew a background item:\n%s", joined)
		}
		if strings.Contains(joined, "  node  provisioning  install") && strings.Contains(joined, "node | npm ERR! nope") {
			sawLog = true
		}
	}
	if !sawLog {
		t.Errorf("drew %q, want node's line and its log", drawn)
	}
	if last := drawn[len(drawn)-1]; last != nil {
		t.Errorf("left %q drawn", last)
	}
	if len(printed) != 1 || !strings.Contains(printed[0], "node failed to provision: exit status 1") || !strings.Contains(printed[0], "npm ERR! nope") {
		t.Errorf("printed %q", printed)
	}
}

// The window shows only the item picked when one is.
func TestProvisionWaitShowsThePickedItem(t *testing.T) {
	view := &sandboxcreate.ProvisionWait{Lines: 3, Item: "core"}
	view.Status(provisionspec.Status{Features: map[string]provisionspec.FeatureStatus{
		"core": {State: provisionspec.StateProvisioning}, "node": {State: provisionspec.StateProvisioning},
	}})
	view.Line(provisionspec.LogRecord{Item: "node", Text: "n"})
	view.Line(provisionspec.LogRecord{Item: "core", Text: "c\rprogress 50%\rprogress 90%"})
	rows := strings.Join(view.Rows(time.Now()), "\n")
	if strings.Contains(rows, "    node") || !strings.Contains(rows, "    progress 90%") {
		t.Errorf("rows:\n%s", rows)
	}
}

// A discobox that is not running lists what it last reported: the list
// asked alone succeeds, with a note of why, naming the box once; lines asked
// for fail. The list alone asks for the least of the log.
func TestProvisionListsWhatAStoppedBoxReported(t *testing.T) {
	var tails []string
	refusal := `{"error":"discobox ` + reprovisionSandboxID + ` is not running"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/project-1/sandboxes":
			_, _ = w.Write([]byte(`{"sandboxes":[` + reprovisionSandbox(`{}`) + `]}`))
		case "/projects/project-1/sandboxes/" + reprovisionSandboxID:
			_, _ = w.Write([]byte(reprovisionSandbox(`{"state":"failed","ready":true,"features":{"go":{"state":"failed","async":true,"error":"download: EOF"}}}`)))
		case "/projects/project-1/sandboxes/" + reprovisionSandboxID + "/agent/provision/logs":
			tails = append(tails, r.URL.Query().Get("tail"))
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(refusal))
		default:
			http.Error(w, `{"error":"unexpected"}`, http.StatusTeapot)
		}
	}))
	defer server.Close()
	out := runCLI(t, server.URL, "provision", reprovisionSandboxID)
	for _, want := range []string{"go", "download: EOF", "discobox " + reprovisionSandboxID + " is not running; listed what it last reported"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, reprovisionSandboxID) != 1 {
		t.Errorf("the box is not named once:\n%s", out)
	}
	if refused := runCLIRefused(t, server.URL, "provision", "-f", reprovisionSandboxID); !strings.Contains(refused, "not running") {
		t.Errorf("following refused with %q", refused)
	}
	if len(tails) == 0 || tails[0] != "1" {
		t.Errorf("the list alone asked tail %q", tails)
	}
	// A refusal that does not name the box, as a pool's may not, is given
	// its name.
	refusal = `{"error":"sandbox pool is not assigned"}`
	if out := runCLI(t, server.URL, "provision", reprovisionSandboxID); !strings.Contains(out, "discobox "+reprovisionSandboxID+": sandbox pool is not assigned; listed") {
		t.Errorf("the refusal does not name the box:\n%s", out)
	}
}

// A wait that ended in an error tells each blocking item that failed with
// its error and its own last lines, read then, but not one the follow
// already told.
func TestTellProvisionFailureReadsTheFailedItemsTail(t *testing.T) {
	failed := strings.Replace(provisionTestStatus, `"node":{"state":"provisioning","step":"install"`, `"node":{"state":"failed","error":"exit status 1"`, 1)
	failed = strings.Replace(failed, `"state":"provisioning","ready":false`, `"state":"failed","ready":false`, 1)
	var (
		mu      sync.Mutex
		queries []string
	)
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		if r.URL.Query().Get("follow") != "" {
			t.Errorf("followed: %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", failed)
		if r.URL.Query().Get("item") == "node" {
			fmt.Fprint(w, "event: line\ndata: {\"item\":\"node\",\"stream\":\"stderr\",\"text\":\"npm ERR! nope\"}\n\n")
		}
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}

	var out bytes.Buffer
	app.tellProvisionFailure(context.Background(), &out, "proj_1", "sbx_1", nil)
	if got := out.String(); !strings.Contains(got, "node failed to provision: exit status 1") || !strings.Contains(got, "  npm ERR! nope") {
		t.Errorf("told %q", got)
	}
	mu.Lock()
	if len(queries) != 2 || !strings.Contains(queries[1], "item=node") || !strings.Contains(queries[1], fmt.Sprintf("tail=%d", sandboxcreate.ProvisionFailureLines)) {
		t.Errorf("queries %q", queries)
	}
	mu.Unlock()

	out.Reset()
	app.tellProvisionFailure(context.Background(), &out, "proj_1", "sbx_1", []string{"node"})
	if out.Len() != 0 {
		t.Errorf("told again what the follow told: %q", out.String())
	}
}

// A discobox that has not started provisioning, still fetching what it
// provisions, is not said to provision nothing.
func TestProvisionTableBeforeProvisioningStarts(t *testing.T) {
	pending := provisionspec.Status{State: provisionspec.StatePending, Features: map[string]provisionspec.FeatureStatus{}}
	if got := sandboxcreate.ProvisionTable(pending, time.Now()); !strings.Contains(got, "not started provisioning") {
		t.Errorf("pending with no items: %q", got)
	}
	none := provisionspec.Status{State: provisionspec.StateReady, Ready: true, Features: map[string]provisionspec.FeatureStatus{}}
	if got := sandboxcreate.ProvisionTable(none, time.Now()); !strings.Contains(got, "provisions nothing") {
		t.Errorf("ready with no items: %q", got)
	}
}

// A follow whose connection breaks, the discobox stopped under it, is cut
// as one whose stream ended, never a bare transport error.
func TestProvisionLogsFollowBroken(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", provisionTestStatus)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	err := app.readProvisionLogs(context.Background(), "proj_1", "sbx_1", provisionLogQuery{follow: true}, func(provisionspec.Status) error { return nil }, func(provisionspec.LogRecord) error { return nil })
	if !errors.Is(err, errProvisionLogsEnded) {
		t.Fatalf("err = %v, want the follow cut", err)
	}
}
