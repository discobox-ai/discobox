package proxy

import (
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// A model response on a route its sandbox's harness declared is counted from
// its recording, off the request path: the exchange's own row carries its
// tokens, the sandbox's total and the task since a send sum them, and another
// sandbox, which declared nothing, has its traffic counted for nothing.
func TestAModelResponseOnADeclaredRouteIsCounted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const stream = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":12,"cache_creation_input_tokens":300,"cache_read_input_tokens":4000,"output_tokens":1}}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":57}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	})
	defer origin.Close()

	dir := t.TempDir()
	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1", "sandbox-2"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	route := modelusage.Route{Hosts: []string{"127.0.0.1"}, Paths: []string{"/v1/messages"}, Format: modelusage.FormatAnthropicMessages}
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               filepath.Join(dir, "audit.db"),
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 16, BodyDir: filepath.Join(dir, "bodies")},
		Usage:                     UsageConfig{Clients: map[string][]modelusage.Route{"sandbox-1": {route}}},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)

	send := func(clientID string) {
		t.Helper()
		client := mtlsHTTPClient(t, addr.String(), prepared.Clients[clientID])
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-5"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do() error = %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	send("sandbox-1")
	// The audit timestamp is captured when the proxy finalizes the response.
	// Wait for the row and a strictly later clock tick before marking the task.
	var taskSince time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := server.ClientHTTPAudit(ctx, "sandbox-1", AuditQuery{})
		if err != nil {
			t.Fatalf("read the first audit exchange: %v", err)
		}
		taskSince = time.Now().UTC()
		if len(rows) == 1 && taskSince.After(rows[0].CreatedAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first audit exchange did not precede the task cutoff %v: %+v", taskSince, rows)
		}
		time.Sleep(20 * time.Millisecond)
	}
	send("sandbox-1")
	send("sandbox-2")

	control := httptest.NewServer(server.ControlHandler())
	defer control.Close()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := NewControlClient(control.URL, key, "", "", nil)
	var usage AuditUsage
	deadline = time.Now().Add(10 * time.Second)
	for {
		if usage, err = reader.Usage(ctx, "sandbox-1", taskSince); err != nil {
			t.Fatalf("Usage() error = %v", err)
		}
		if len(usage.Models) == 1 && usage.Models[0].Requests == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandbox-1's usage = %+v, want two counted responses", usage)
		}
		time.Sleep(20 * time.Millisecond)
	}
	want := modelusage.Counts{Input: 24, CacheWrite: 600, CacheRead: 8000, Output: 114}
	if got := usage.Models[0]; got.Model != "claude-opus-5-5" || got.Counts != want || usage.SeriesID == "" {
		t.Fatalf("sandbox-1's total = %+v in series %q, want %+v", got, usage.SeriesID, want)
	}
	if usage.Task == nil || len(usage.Task.Models) != 1 || usage.Task.Models[0].Requests != 1 || usage.Task.Models[0].Output != 57 {
		t.Fatalf("sandbox-1's task = %+v, want the one response since the send", usage.Task)
	}

	rows, err := server.ClientHTTPAudit(ctx, "sandbox-1", AuditQuery{})
	if err != nil || len(rows) != 2 {
		t.Fatalf("sandbox-1's rows = %d, %v", len(rows), err)
	}
	for _, row := range rows {
		if row.Usage.State != audit.UsageStateRecorded || row.Usage.OutputTokens != 57 || row.Usage.ResponseID != "msg_1" {
			t.Fatalf("row %s usage = %+v, want its response's tokens", row.ID, row.Usage)
		}
	}

	// The row is written after the response has gone back. A response that is to
	// be counted has its row inserted as pending, so the first read that finds
	// the row shows whether this one is.
	deadline = time.Now().Add(10 * time.Second)
	for {
		if rows, err = server.ClientHTTPAudit(ctx, "sandbox-2", AuditQuery{}); err != nil {
			t.Fatalf("read sandbox-2's audit exchange: %v", err)
		}
		if len(rows) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sandbox-2's audit exchange was not written")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(rows) != 1 || rows[0].Usage.State != "" {
		t.Fatalf("sandbox-2's row = %+v; want one with no usage state", rows)
	}
	other, err := reader.Usage(ctx, "sandbox-2", time.Time{})
	if err != nil || len(other.Models) != 0 || other.SeriesID != "" {
		t.Fatalf("sandbox-2's usage = %+v, %v; want nothing counted", other, err)
	}
}
