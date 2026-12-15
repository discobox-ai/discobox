package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sse"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
)

type watchEvent struct{ event, data string }

// watchExecs is an execs event's data, as a client decodes it.
type watchExecs struct {
	ObservedAt time.Time        `json:"observedAt"`
	Execs      []map[string]any `json:"execs"`
}

// readWatch reads a watch stream's events onto a channel, closed when the
// stream ends.
func readWatch(body io.Reader) <-chan watchEvent {
	events := make(chan watchEvent, 64)
	go func() {
		defer close(events)
		_ = sse.Read(body, 1<<20, nil, func(_, event, data string) error {
			events <- watchEvent{event: event, data: data}
			return nil
		})
	}()
	return events
}

// nextWatchEvent is the next event, failing the test if there is none soon.
func nextWatchEvent(t *testing.T, events <-chan watchEvent) watchEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("the watch ended")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no watch event in 10s")
	}
	return watchEvent{}
}

func decodeWatchExecs(t *testing.T, event watchEvent) watchExecs {
	t.Helper()
	if event.event != watchEventExecs {
		t.Fatalf("event %q (%s), want an execs event", event.event, event.data)
	}
	var out watchExecs
	if err := json.Unmarshal([]byte(event.data), &out); err != nil {
		t.Fatalf("decode execs event %s: %v", event.data, err)
	}
	if out.ObservedAt.IsZero() || out.Execs == nil {
		t.Fatalf("execs event %s, want observedAt and a list", event.data)
	}
	return out
}

// watchRouter serves the agent's router with a store of its own, the store
// its execs are recorded in, as a sandbox's agent has.
func watchRouter(t *testing.T) (*httptest.Server, *agentstore.Store, func(...string) string) {
	t.Helper()
	publicKey, signToken := sandboxAgentTestSigner(t)
	st := openAgentStore(t)
	cfg := testConfigWithRunner(t, publicKey, &sandboxAgentFakeRunner{})
	cfg.Store = st
	cfg.ExecAuditRecorder = nil
	cfg.Resources.SampleInterval = time.Hour
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, st, func(scopes ...string) string { return signToken("project-1", "sandbox-1", "worker-1", scopes...) }
}

func openWatch(t *testing.T, server *httptest.Server, token string) <-chan watchEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/projects/project-1/sandboxes/sandbox-1/watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("watch = %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	return readWatch(resp.Body)
}

// The watch sends every exec first, and the whole list again once one is
// created, as soon as it is: each write is flushed.
func TestWatchSendsTheExecsThenEachChange(t *testing.T) {
	server, _, token := watchRouter(t)
	events := openWatch(t, server, token(ScopeExecRead))
	if first := decodeWatchExecs(t, nextWatchEvent(t, events)); len(first.Execs) != 0 {
		t.Fatalf("first execs = %v, want none", first.Execs)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/api/projects/project-1/sandboxes/sandbox-1/execs", strings.NewReader(`{"command":["true"]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token(ScopeExecWrite))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Exec struct {
			ID string `json:"id"`
		} `json:"exec"`
	}
	err = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || err != nil || created.Exec.ID == "" {
		t.Fatalf("create exec = %d (%v)", resp.StatusCode, err)
	}

	for {
		got := decodeWatchExecs(t, nextWatchEvent(t, events))
		if len(got.Execs) == 1 && got.Execs[0]["id"] == created.Exec.ID {
			if got.Execs[0]["command"] == nil || got.Execs[0]["status"] == nil {
				t.Fatalf("watched exec %v, want the exec as the listing has it", got.Execs[0])
			}
			return
		}
	}
}

// The watch is read with exec:read, as the execs and the hooks it streams
// are.
func TestWatchRequiresExecRead(t *testing.T) {
	server, _, token := watchRouter(t)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/api/projects/project-1/sandboxes/sandbox-1/watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token(ScopeExecWrite))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("watch with exec:write alone = %d, want 403", resp.StatusCode)
	}
}

// A hook is sent once it is recorded, as the hooks listing has it; one
// recorded before the watch opened is the listing's, not the watch's.
func TestWatchSendsEachHookRecordedAfterItOpened(t *testing.T) {
	server, st, token := watchRouter(t)
	ctx := context.Background()
	if _, err := st.RecordHarnessHook(ctx, agentstore.HarnessHookRecord{TerminalID: "exec_1", Provider: "claude", Event: "SessionStart"}); err != nil {
		t.Fatal(err)
	}
	events := openWatch(t, server, token(ScopeExecRead))
	decodeWatchExecs(t, nextWatchEvent(t, events))

	var recorded []agentstore.HarnessHookRecord
	for _, event := range []string{"PreToolUse", "Stop"} {
		hook, err := st.RecordHarnessHook(ctx, agentstore.HarnessHookRecord{TerminalID: "exec_1", Provider: "claude", Event: event, Payload: json.RawMessage(`{"n":1}`)})
		if err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, hook)
	}
	for _, want := range recorded {
		event := nextWatchEvent(t, events)
		var hook struct {
			ID, TerminalID, Event string
			Payload               map[string]any
		}
		if event.event != watchEventHook || json.Unmarshal([]byte(event.data), &hook) != nil {
			t.Fatalf("event %q %s, want a hook", event.event, event.data)
		}
		if hook.ID != want.ID || hook.Event != want.Event || hook.TerminalID != "exec_1" || hook.Payload["n"] != float64(1) {
			t.Fatalf("hook %s, want %s %s", event.data, want.ID, want.Event)
		}
	}
}

// A watch with nothing to send is pinged, so a reader that takes a quiet
// stream as dead (sse.QuietAfter) keeps a live one.
func TestWatchPingsWhenQuiet(t *testing.T) {
	manager := watchExecManager(t, nil)
	h := &handler{execs: manager, watchPing: 30 * time.Millisecond, watchLive: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pipeReader, pipeWriter := io.Pipe()
	defer pipeReader.Close()
	go h.writeWatch(ctx, pipeWriter)
	deadline := time.AfterFunc(5*time.Second, func() { _ = pipeReader.CloseWithError(errors.New("no ping in 5s")) })
	defer deadline.Stop()
	body := bufio.NewReader(pipeReader)
	pings := 0
	for pings < 2 {
		line, err := body.ReadString('\n')
		if err != nil {
			t.Fatalf("read the watch: %v (pings %d)", err, pings)
		}
		if line == ": ping\n" {
			pings++
		}
	}
}

// Changes that come in a burst go out together: execs created one after
// another, inside the least time between two events, are sent as one list.
func TestWatchCoalescesABurst(t *testing.T) {
	st := openAgentStore(t)
	manager := watchExecManager(t, st)
	h := &handler{execs: manager, store: st, watchSpacing: time.Second, watchLive: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pipeReader, pipeWriter := io.Pipe()
	defer pipeReader.Close()
	go h.writeWatch(ctx, pipeWriter)
	events := readWatch(pipeReader)
	decodeWatchExecs(t, nextWatchEvent(t, events))

	const burst = 5
	for range burst {
		if _, err := manager.Create(ctx, execs.CreateRequest{Command: []string{"true"}}); err != nil {
			t.Fatal(err)
		}
	}
	sent := 0
	for {
		got := decodeWatchExecs(t, nextWatchEvent(t, events))
		sent++
		if len(got.Execs) == burst {
			break
		}
	}
	if sent > 2 {
		t.Fatalf("a burst of %d creates was sent as %d events, want them together", burst, sent)
	}
}

// watchExecManager is an exec manager over a fake unit manager, recording
// into st when it is given one.
func watchExecManager(t *testing.T, st *agentstore.Store) *execs.Manager {
	t.Helper()
	cfg := execs.ManagerConfig{
		WorkingRoot: t.TempDir(),
		RuntimeDir:  t.TempDir(),
		Units:       &sandboxAgentFakeRunner{},
		Env:         map[string]string{"PATH": os.Getenv("PATH")},
	}
	if st != nil {
		cfg.Audit = st
	}
	manager, err := execs.NewManagerWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

// A watched exec is the exec as the listing has it, with what its program
// shows joined into the same object; with nothing shown it is the listing's
// exec exactly.
func TestWatchedExecJoinsWhatTheProgramShows(t *testing.T) {
	h := &handler{}
	created := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	changed := created.Add(time.Minute)
	exec := execs.Exec{ID: "exec_1", Status: execs.StatusRunning, Command: []string{"bash"}, TTY: true, CreatedAt: created}

	plain, err := h.watchedExec(exec)
	if err != nil {
		t.Fatal(err)
	}
	listed := h.sandboxExec(exec)
	want, err := listed.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != string(want) {
		t.Fatalf("watched exec with nothing shown = %s, want the listing's %s", plain, want)
	}

	exec.Title = "✳ Fix the watch"
	exec.ScreenChangedAt = &changed
	exec.ProgramStatus = &programstatus.Status{State: programstatus.Working, App: "claude-code", ReportedAt: changed}
	shown, err := h.watchedExec(exec)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ID              string    `json:"id"`
		Status          string    `json:"status"`
		TTY             bool      `json:"tty"`
		Title           string    `json:"title"`
		ScreenChangedAt time.Time `json:"screenChangedAt"`
		ProgramStatus   struct {
			State string `json:"state"`
			App   string `json:"app"`
		} `json:"programStatus"`
	}
	if err := json.Unmarshal(shown, &got); err != nil {
		t.Fatalf("decode %s: %v", shown, err)
	}
	if got.ID != "exec_1" || got.Status != "running" || !got.TTY || got.Title != exec.Title ||
		!got.ScreenChangedAt.Equal(changed) || got.ProgramStatus.State != "working" || got.ProgramStatus.App != "claude-code" {
		t.Fatalf("watched exec = %s", shown)
	}
}
