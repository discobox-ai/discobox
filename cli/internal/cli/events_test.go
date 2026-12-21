package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// A dropped stream is resumed with the last event's ID, so nothing is printed
// twice and nothing is skipped; a discobox named filters what is printed, a
// reset included.
func TestFollowSandboxEventsResumesFromTheLastEvent(t *testing.T) {
	var (
		mu       sync.Mutex
		cursors  []string
		requests int
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		cursors = append(cursors, r.Header.Get("Last-Event-ID"))
		mu.Unlock()
		if r.URL.Path != "/api/projects/proj_1/events" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(id int, typ, sandbox, state string) {
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: {\"sandboxId\":%q,\"name\":%q,\"state\":%q,\"desiredState\":\"present\",\"runtimeState\":\"running\",\"program\":{\"state\":\"blocked\",\"kind\":\"permission\",\"app\":\"claude-code\"},\"tags\":{\"role\":\"worker\"}}\n\n", id, typ, sandbox, sandbox+"-name", state)
		}
		switch n {
		case 1:
			fmt.Fprint(w, "retry: 10\n\n")
			event(1, "sandbox.created", "sbx_a", "pending")
			event(2, "sandbox.created", "sbx_b", "pending")
			// The stream stands past its last event, and says so.
			fmt.Fprint(w, "id: 5\n\n")
			// The connection drops here.
		case 2:
			fmt.Fprint(w, ": ping\n\nevent: reset\ndata: {}\n\n")
			event(3, "sandbox.updated", "sbx_a", "ready")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	// Interrupted once the last event is printed.
	cmd.SetOut(writerFunc(func(p []byte) (int, error) {
		n, err := out.Write(p)
		if strings.Contains(string(p), "state=ready") {
			cancel()
		}
		return n, err
	}))
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- app.followSandboxEvents(cmd, "proj_1", "sbx_a") }()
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
	if strings.Join(cursors, ",") != ",5" {
		t.Fatalf("cursors sent = %q, want none and then the last ID the stream gave", cursors)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("printed:\n%s\nwant a's two events and the reset", out.String())
	}
	if !strings.Contains(lines[0], "created") || !strings.Contains(lines[0], "sbx_a") || strings.Contains(out.String(), "sbx_b") {
		t.Fatalf("printed:\n%s\nwant sbx_a's events only", out.String())
	}
	if !strings.HasPrefix(lines[1], "reset:") {
		t.Fatalf("second line %q, want the reset", lines[1])
	}
	for _, want := range []string{"updated", "state=ready", "power=running", "agent=blocked(permission) claude-code", "tags=role=worker"} {
		if !strings.Contains(lines[2], want) {
			t.Fatalf("line %q lacks %q", lines[2], want)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// With -o json each event is a line of JSON holding its id, type and data.
func TestWriteSandboxEventAsJSON(t *testing.T) {
	app := &App{output: "json"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	event := sandboxEvent{ID: "7", Event: "sandbox.deleted", Data: sandboxEventData{SandboxID: "sbx_a", State: "archived", DesiredState: "deleted", ParentSandboxID: "sbx_lead"}}
	if err := app.writeSandboxEvent(cmd, event); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("not one JSON value: %q: %v", out.String(), err)
	}
	if got["id"] != "7" || got["event"] != "sandbox.deleted" || got["data"].(map[string]any)["sandboxId"] != "sbx_a" {
		t.Fatalf("json = %v", got)
	}
	if got["data"].(map[string]any)["parentSandboxId"] != "sbx_lead" {
		t.Fatalf("parent dropped from JSON: %s", out.String())
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("json spans lines: %q", out.String())
	}
}

// A stream the server refuses is the command's error, with the server's
// reason, and is not retried.
func TestFollowSandboxEventsReportsARefusal(t *testing.T) {
	var requests int
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"project not found"}`))
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse}
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetContext(context.Background())
	err := app.followSandboxEvents(cmd, "proj_1", "")
	if err == nil || !strings.Contains(err.Error(), "project not found") {
		t.Fatalf("error = %v, want the server's reason", err)
	}
	if requests != 1 {
		t.Fatalf("asked %d times, want once", requests)
	}
}

func TestSandboxEventJSONPreservesWarningSnapshots(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i, message := range []string{`,"errorMessage":"ensure failed"`, `,"errorMessage":"replacement failure"`, ``} {
			fmt.Fprintf(w, "id: %d\nevent: sandbox.updated\ndata: {\"sandboxId\":\"sbx_a\",\"state\":\"failed\",\"displayState\":\"running\",\"runtimeState\":\"running\"%s}\n\n", i+1, message)
		}
	}))
	defer server.Close()
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, output: "json"}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	_, err := app.readSandboxEvents(ctx, "proj_1", "", nil, nil, func(event sandboxEvent) error { return app.writeSandboxEvent(cmd, event) })
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("output: %s", out.String())
	}
	for i, message := range []string{"ensure failed", "replacement failure", ""} {
		var event struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &event); err != nil {
			t.Fatal(err)
		}
		got, present := event.Data["errorMessage"]
		if message == "" {
			if present {
				t.Fatal("cleared error remains")
			}
		} else if got != message {
			t.Fatalf("error dropped: %s", lines[i])
		}
	}
}

// An event names a discobox as "discobox ls" does, and -o json passes the
// handle on beside that name.
func TestSandboxEventCarriesTheListingSnapshot(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: 1\nevent: sandbox.updated\ndata: "+`{"sandboxId":"sbx_a","name":"Greeting and wait","handle":"kind_hawking","state":"ready","runtimeState":"stopping","createdAt":"2026-12-07T00:00:00Z","harnessConfig":{"id":"cfg","slug":"shell","name":"Shell"},"pool":{"id":"pool","name":"Local"},"config":{"source":{"kind":"git","localDirectory":"/work"}},"meta":{"description":"Example"},"originKey":"key","origin":{"hostId":"host"}}`+"\n\n")
	}))
	defer server.Close()
	for _, output := range []string{"", "json"} {
		app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, output: output}
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if _, err := app.readSandboxEvents(context.Background(), "proj_1", "", nil, nil, func(event sandboxEvent) error { return app.writeSandboxEvent(cmd, event) }); err != nil {
			t.Fatal(err)
		}
		if output == "" {
			if !strings.Contains(out.String(), "updated  Greeting and wait  sbx_a  state=ready") {
				t.Fatalf("line = %q, want the box named as ls names it", out.String())
			}
			continue
		}
		var event struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event.Data["name"] != "Greeting and wait" || event.Data["handle"] != "kind_hawking" ||
			event.Data["createdAt"] != "2026-12-07T00:00:00Z" || event.Data["originKey"] != "key" {
			t.Fatalf("unexpected JSON snapshot: %v", event.Data)
		}
		for _, field := range []string{"harnessConfig", "pool", "config", "meta", "origin"} {
			if _, ok := event.Data[field].(map[string]any); !ok {
				t.Fatalf("JSON snapshot dropped %s: %v", field, event.Data)
			}
		}
	}
}

// What raises a console band is on the line, each only when present, and
// carried whole by -o json, so a script can tell a new request or refusal
// from one it has seen. The harnessChanges an older server still sends is
// read past: nothing raises a band for it.
func TestSandboxEventShowsWhatRaisesABand(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i, data := range []string{
			`"approvals":[{"id":"sr_1","kind":"credential"},{"id":"sr_2","kind":"credential"}]`,
			`"approvals":[{"id":"ht_1","kind":"trust"},{"id":"sr_1","kind":"credential"}],"rejections":[{"secretId":"sec_1","host":"api.example.com","firstSeen":"2026-12-02T10:00:00Z","harnessConfigId":"hc_1"}],"harnessChanges":{"candidateId":"cand_1","state":"pending"}`,
			`"tags":{"role":"worker"}`,
		} {
			fmt.Fprintf(w, "id: %d\nevent: sandbox.updated\ndata: {\"sandboxId\":\"sbx_a\",\"state\":\"ready\",\"runtimeState\":\"running\",%s}\n\n", i+1, data)
		}
	}))
	defer server.Close()
	read := func(output string) []string {
		app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, output: output}
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if _, err := app.readSandboxEvents(ctx, "proj_1", "", nil, nil, func(event sandboxEvent) error { return app.writeSandboxEvent(cmd, event) }); err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(out.String()), "\n")
	}
	lines := read("")
	if len(lines) != 3 {
		t.Fatalf("printed:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[0], "approvals=2") || strings.Contains(lines[0], "approvals=2(") || strings.Contains(lines[0], "rejected=") {
		t.Fatalf("line %q, want two credential requests alone", lines[0])
	}
	for _, want := range []string{"approvals=2(credential,trust)", "rejected=1"} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("line %q lacks %q", lines[1], want)
		}
	}
	if strings.Contains(lines[1], "harness") {
		t.Fatalf("line %q shows an older server's harness changes", lines[1])
	}
	for _, absent := range []string{"approvals=", "rejected="} {
		if strings.Contains(lines[2], absent) {
			t.Fatalf("line %q has %q, which nothing raises", lines[2], absent)
		}
	}

	var event struct {
		Data struct {
			Approvals      []map[string]string `json:"approvals"`
			Rejections     []map[string]string `json:"rejections"`
			HarnessChanges any                 `json:"harnessChanges"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(read("json")[1]), &event); err != nil {
		t.Fatal(err)
	}
	if len(event.Data.Approvals) != 2 || event.Data.Approvals[0]["id"] != "ht_1" || event.Data.Approvals[0]["kind"] != "trust" {
		t.Fatalf("approvals = %v", event.Data.Approvals)
	}
	if len(event.Data.Rejections) != 1 || event.Data.Rejections[0]["secretId"] != "sec_1" || event.Data.Rejections[0]["host"] != "api.example.com" ||
		event.Data.Rejections[0]["firstSeen"] != "2026-12-02T10:00:00Z" || event.Data.Rejections[0]["harnessConfigId"] != "hc_1" {
		t.Fatalf("rejections = %v", event.Data.Rejections)
	}
	if event.Data.HarnessChanges != nil {
		t.Fatalf("harness changes = %v, want an older server's left out", event.Data.HarnessChanges)
	}
}

// An event's out-of-memory kill is on its line, and whole in -o json.
func TestWriteSandboxEventCarriesTheLastOutOfMemoryKill(t *testing.T) {
	data := `{"sandboxId":"sbx_a","state":"ready","runtimeState":"running","oomKill":{"at":"2026-12-02T10:00:00Z","count":2,"command":"node\u001b[2J","pid":7,"terminalId":"ex_1","limit":"host","limitBytes":3221225472}}`
	var event sandboxEvent
	event.Event = "sandbox.updated"
	if err := json.Unmarshal([]byte(data), &event.Data); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{}).writeSandboxEvent(cmd, event); err != nil {
		t.Fatal(err)
	}
	if line := out.String(); !strings.Contains(line, "oom-kills=2") || !strings.Contains(line, `oom-killed="node\x1b[2J"`) {
		t.Fatalf("line = %q, want the kill count and its command, quoted and escaped", line)
	}
	out.Reset()
	if err := (&App{output: "json"}).writeSandboxEvent(cmd, event); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data struct {
			OOMKill map[string]any `json:"oomKill"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"at", "count", "command", "pid", "terminalId", "limit", "limitBytes"} {
		if _, ok := got.Data.OOMKill[field]; !ok {
			t.Errorf("-o json dropped oomKill.%s: %s", field, out.String())
		}
	}
}

// A protected discobox says so on its line, so the event a protect or an
// unprotect records reads differently from the one before it.
func TestWriteSandboxEventSaysProtected(t *testing.T) {
	for _, tc := range []struct {
		data string
		want bool
	}{
		{`{"sandboxId":"sbx_a","state":"ready","protected":true}`, true},
		{`{"sandboxId":"sbx_a","state":"ready"}`, false},
	} {
		var event sandboxEvent
		event.Event = "sandbox.updated"
		if err := json.Unmarshal([]byte(tc.data), &event.Data); err != nil {
			t.Fatal(err)
		}
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := (&App{}).writeSandboxEvent(cmd, event); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "  protected"); got != tc.want {
			t.Fatalf("line = %q, protected shown %v, want %v", out.String(), got, tc.want)
		}
	}
}
