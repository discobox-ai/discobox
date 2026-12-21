package execs

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/execcaller"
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

// Each operation is recorded as its own caller's, while the exec stays its
// creator's: whoever runs it again later is on that run's events alone (ADR
// 26-12-21-903 §4).
func TestEachOperationIsRecordedAsItsCallers(t *testing.T) {
	rex := &fakeRex{ready: true}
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
