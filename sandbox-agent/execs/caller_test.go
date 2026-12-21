package execs

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
)

// testCaller is who a test's operations are made by, where the test does not
// say otherwise.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}

// recordedCallers is the ID each event since the last call names, by type, for
// the events that name somebody.
func (a *eventAudit) recordedCallers() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	callers := map[string]string{}
	for i, event := range a.events {
		if caller := a.callers[i]; caller.Known() {
			typ, _, _ := strings.Cut(event, ": ")
			callers[typ] += caller.ID + ";"
		}
	}
	a.events, a.callers = nil, nil
	return callers
}

// await waits for an event of a type that another goroutine records.
func (a *eventAudit) await(t *testing.T, typ string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		a.mu.Lock()
		events := slices.Clone(a.events)
		a.mu.Unlock()
		if slices.ContainsFunc(events, func(event string) bool { return strings.HasPrefix(event, typ+": ") }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s in %q", typ, events)
		}
	}
}

// attachedClient is a websocket client of Manager.Attach.
type attachedClient struct {
	conn   net.Conn
	served chan error
}

// dialAttach attaches to an exec as caller, and returns once the attach has
// sent output.
func dialAttach(t *testing.T, manager *Manager, caller execcaller.Caller, id string) *attachedClient {
	t.Helper()
	client := &attachedClient{served: make(chan error, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client.served <- manager.Attach(r.Context(), caller, w, r, id, false, func() {})
	}))
	t.Cleanup(server.Close)
	ws, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	client.conn = websocket.NetConn(t.Context(), ws, websocket.MessageBinary)
	t.Cleanup(func() { _ = client.conn.Close() })
	if _, err := frame.Read(client.conn); err != nil {
		t.Fatal(err)
	}
	// The rest is read too: a client that reads nothing holds the attach up.
	go func() { _, _ = io.Copy(io.Discard, client.conn) }()
	return client
}

// close ends the attach and waits for it to be over.
func (c *attachedClient) close(t *testing.T) {
	t.Helper()
	_ = c.conn.Close()
	select {
	case <-c.served:
	case <-time.After(10 * time.Second):
		t.Fatal("the attach outlived its client")
	}
}

// Each operation is recorded as its own caller's, while the exec stays its
// creator's: whoever runs it again later is on that run's events alone (ADR
// 26-12-21-903 §4).
func TestEachOperationIsRecordedAsItsCallers(t *testing.T) {
	rex := &fakeRex{ready: true, open: fakeData(t), signalErr: errors.New("the launcher is gone")}
	audit := &eventAudit{recordingAudit: newRecordingAudit()}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: filepath.Join(t.TempDir(), "rt"), Units: &rexUnits{}, Rex: rex, Audit: audit,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	by := func(id string) execcaller.Caller { return execcaller.Caller{Kind: execcaller.KindUser, ID: id} }
	recorded := func(want map[string]string) {
		t.Helper()
		if got := audit.recordedCallers(); !maps.Equal(got, want) {
			t.Errorf("events named %v, want %v", got, want)
		}
	}
	created, err := manager.Create(ctx, by("creator"), CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	recorded(map[string]string{"exec.created": "creator;"})
	if audit.records[created.ID].Caller != by("creator") {
		t.Fatalf("record's caller = %+v", audit.records[created.ID].Caller)
	}
	if _, err := manager.Start(ctx, by("starter"), created.ID); err != nil {
		t.Fatal(err)
	}
	recorded(map[string]string{"exec.started": "starter;"})
	if err := manager.Input(ctx, by("typist"), created.ID, []shimruntime.InputPart{{Text: "ls"}, {Key: "Enter"}}); err != nil {
		t.Fatal(err)
	}
	recorded(map[string]string{"exec.input": "typist;"})

	// A Rex client is on the trail once however much it types, and again
	// when it closes the block. What is not a run's block is nobody's.
	client := manager.RexClient(by("rex"))
	for range 3 {
		client.Input(ctx, created.Unit+".scope", []byte("x"))
	}
	client.Close(ctx, created.Unit+".scope")
	client.Close(ctx, "somebody-elses.scope")
	recorded(map[string]string{"exec.input": "rex;", "exec.stop.requested": "rex;"})
	manager.RexClient(by("another")).Input(ctx, created.Unit+".scope", []byte("x"))
	recorded(map[string]string{"exec.input": "another;"})

	// An attach names who attached as it opens and as it closes, and so does a
	// signal that client sends.
	attached := dialAttach(t, manager, by("attacher"), created.ID)
	recorded(map[string]string{"exec.attach.opened": "attacher;"})
	if err := frame.Write(attached.conn, frame.Signal, []byte("INT")); err != nil {
		t.Fatal(err)
	}
	audit.await(t, "exec.signal.failed")
	recorded(map[string]string{"exec.signal.failed": "attacher;"})
	attached.close(t)
	recorded(map[string]string{"exec.attach.closed": "attacher;"})
	oneShot, err := manager.ConnectOneShot(ctx, by("one-shot"), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	oneShot.Close()
	recorded(map[string]string{"exec.attach.opened": "one-shot;"})

	if _, err := manager.Stop(ctx, by("stopper"), created.ID); err != nil {
		t.Fatal(err)
	}
	got := audit.recordedCallers()
	if got["exec.stop.requested"] != "stopper;" {
		t.Errorf("a stop named %v", got)
	}
	if _, err := manager.Relaunch(ctx, by("relauncher"), RelaunchRequest{ID: created.ID}); err != nil {
		t.Fatal(err)
	}
	recorded(map[string]string{"exec.relaunched": "relauncher;"})
	if exec, ok := manager.Get(ctx, created.ID); !ok || exec.Caller != by("creator") {
		t.Errorf("after a relaunch by another the exec's caller = %+v, want its creator", exec.Caller)
	}
	if err := manager.Delete(ctx, by("deleter"), created.ID); err != nil {
		t.Fatal(err)
	}
	if got := audit.recordedCallers(); got["exec.deleted"] != "deleter;" {
		t.Errorf("a delete named %v", got)
	}
}
