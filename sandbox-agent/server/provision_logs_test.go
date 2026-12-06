package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
)

// provisionedTracker runs a real provisioning of two features over a
// temporary root, whose steps print, and is its tracker and log directory.
func provisionedTracker(t *testing.T) (*provision.Tracker, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the runner provisions Linux")
	}
	dir := t.TempDir()
	root, tree := filepath.Join(dir, "root"), filepath.Join(dir, "tree")
	for name, script := range map[string]string{
		"alpha": "#!/bin/sh\necho alpha says hello\necho 'fetch https://h.example/x?token=secret1' >&2\n",
		"beta":  "#!/bin/sh\necho beta says hello\n",
	} {
		feature := filepath.Join(tree, provisionspec.FeaturesDir, name)
		if err := os.MkdirAll(feature, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(feature, provisionspec.FileName), []byte("apiVersion: discobox.ai/provision/v1\nsteps:\n  - name: say\n    run: say.sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(feature, "say.sh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	features, err := provisionspec.Load(tree)
	if err != nil {
		t.Fatal(err)
	}
	tracker := provision.NewTracker("")
	runner := &provision.Runner{
		Root:     root,
		Records:  provision.Records{Dir: filepath.Join(root, "records")},
		Platform: provision.Platform{OS: "linux", Arch: "amd64", ID: "ubuntu", IDLike: []string{"debian"}},
		LogDir:   "/logs",
		Tracker:  tracker,
	}
	if _, err := runner.Provision(context.Background(), features, provision.Options{}); err != nil {
		t.Fatal(err)
	}
	return tracker, filepath.Join(root, "logs")
}

type provisionLogEvent struct {
	event string
	data  string
}

// readProvisionLogEvents reads server-sent events from body until it ends,
// or until stop says so.
func readProvisionLogEvents(t *testing.T, body *bufio.Reader, stop func([]provisionLogEvent) bool) []provisionLogEvent {
	t.Helper()
	var events []provisionLogEvent
	var current provisionLogEvent
	for {
		line, err := body.ReadString('\n')
		if err != nil {
			return events
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			current.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			current.data = strings.TrimPrefix(line, "data: ")
		case line == "":
			events = append(events, current)
			current = provisionLogEvent{}
			if stop != nil && stop(events) {
				return events
			}
		}
	}
}

func lineRecords(t *testing.T, events []provisionLogEvent) []provisionspec.LogRecord {
	t.Helper()
	var records []provisionspec.LogRecord
	for _, event := range events {
		if event.event != provisionspec.LogEventLine {
			continue
		}
		var record provisionspec.LogRecord
		if err := json.Unmarshal([]byte(event.data), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

// The route is read with exec:read: the box's status first, then every
// item's lines, merged and redacted; an item names a feature the box
// reports, never a path.
func TestProvisionLogsServeStatusThenLines(t *testing.T) {
	tracker, logs := provisionedTracker(t)
	router, token, _ := runtimeConfigRouterWithPoolConfig(t, func(cfg *Config) {
		cfg.Provision, cfg.ProvisionLogs = tracker, logs
	})
	serve := func(tok, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/projects/project-1/sandboxes/sandbox-1/provision/logs"+query, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}
	if resp := serve(token(ScopeStatusRead), ""); resp.Code != http.StatusForbidden && resp.Code != http.StatusUnauthorized {
		t.Fatalf("with status:read = %d, want refused", resp.Code)
	}
	if resp := serve(token(ScopeExecRead), "?item=../../etc/passwd"); resp.Code != http.StatusBadRequest {
		t.Fatalf("a path as an item = %d %s", resp.Code, resp.Body.String())
	}

	resp := serve(token(ScopeExecRead), "?tail=0")
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d %s", resp.Code, resp.Body.String())
	}
	events := readProvisionLogEvents(t, bufio.NewReader(resp.Body), nil)
	if len(events) == 0 || events[0].event != provisionspec.LogEventStatus {
		t.Fatalf("events %+v, want a status first", events)
	}
	var status struct {
		Run      int `json:"run"`
		Features map[string]struct {
			StartedAt string `json:"startedAt"`
			EndedAt   string `json:"endedAt"`
		} `json:"features"`
	}
	if err := json.Unmarshal([]byte(events[0].data), &status); err != nil {
		t.Fatal(err)
	}
	if status.Run != 1 || status.Features["alpha"].StartedAt == "" || status.Features["alpha"].EndedAt == "" {
		t.Errorf("status %s", events[0].data)
	}
	records := lineRecords(t, events)
	var said []string
	for _, record := range records {
		if record.Stream != provisionspec.LogAgent {
			said = append(said, record.Item+": "+record.Text)
		}
		if record.Run != 1 || record.Time.IsZero() {
			t.Errorf("record %+v", record)
		}
	}
	// A step's stdout and stderr are two pipes, read as they come: the
	// order between them is the box's, not the route's.
	slices.Sort(said)
	want := "alpha: alpha says hello\nalpha: fetch https://h.example/x?token=REDACTED\nbeta: beta says hello"
	if got := strings.Join(said, "\n"); got != want {
		t.Errorf("lines:\n%s\nwant:\n%s", got, want)
	}

	resp = serve(token(ScopeExecRead), "?item=beta&tail=0")
	for _, record := range lineRecords(t, readProvisionLogEvents(t, bufio.NewReader(resp.Body), nil)) {
		if record.Item != "beta" {
			t.Errorf("item=beta served %+v", record)
		}
	}
}

// Following sends what is written after the request, and keeps the
// stream open after provisioning ends.
func TestProvisionLogsFollow(t *testing.T) {
	tracker, logs := provisionedTracker(t)
	router, token, _ := runtimeConfigRouterWithPoolConfig(t, func(cfg *Config) {
		cfg.Provision, cfg.ProvisionLogs = tracker, logs
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/projects/project-1/sandboxes/sandbox-1/provision/logs?item=alpha&tail=1&follow=true", nil)
	req.Header.Set("Authorization", "Bearer "+token(ScopeExecRead))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	first := readProvisionLogEvents(t, body, func(events []provisionLogEvent) bool { return len(events) == 2 })
	if len(first) != 2 || first[0].event != provisionspec.LogEventStatus || first[1].event != provisionspec.LogEventLine {
		t.Fatalf("first events %+v", first)
	}
	file, err := os.OpenFile(filepath.Join(logs, "alpha.log"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString(time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " 1 say | written later\n")
	_ = file.Close()
	later := lineRecords(t, readProvisionLogEvents(t, body, func(events []provisionLogEvent) bool { return len(events) == 1 }))
	if len(later) != 1 || later[0].Text != "written later" || later[0].Step != "say" {
		t.Fatalf("followed %+v", later)
	}
}
