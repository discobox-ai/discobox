package execs

import (
	"context"
	"os"
	"testing"

	"github.com/discobox-ai/x/shorttmp"
)

// leftUnits is systemd as a second agent finds it: a unit is loaded while the
// shim the first agent started is still waiting.
type leftUnits struct {
	fakeUnitManager
	loaded  bool
	stopped []string
}

func (u *leftUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	if !u.loaded {
		return UnitStatus{Unit: unitBaseName(unit), Status: StatusExited}, nil
	}
	return UnitStatus{Unit: unitBaseName(unit), Loaded: true, Active: true, Status: StatusRunning}, nil
}

func (u *leftUnits) Stop(_ context.Context, unit string) error {
	u.stopped = append(u.stopped, unit)
	u.loaded = false
	return nil
}

func agents(t *testing.T, units UnitManager) func() *Manager {
	t.Helper()
	dir := shorttmp.Dir(t)
	return func() *Manager {
		manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: "/workspace", RuntimeDir: dir, Units: units})
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}
		return manager
	}
}

func createLeft(t *testing.T, manager *Manager) Exec {
	t.Helper()
	created, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"true"}, TTY: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return created
}

// Only the agent that made a launch is working on it: to that agent a starting
// run with no unit yet is in progress, and to the next one it has failed.
func TestAStartingExecWithNoUnitFailsOnlyInALaterAgent(t *testing.T) {
	ctx := context.Background()
	newAgent := agents(t, &leftUnits{})
	first := newAgent()
	created := createLeft(t, first)

	if got, _ := first.Get(ctx, created.ID); got.Status != StatusStarting {
		t.Fatalf("status in the agent that created it = %q, want %q", got.Status, StatusStarting)
	}
	next := newAgent()
	next.Sweep(ctx)
	got, _ := next.Get(ctx, created.ID)
	if !got.NeverRan() || got.Error != leftError {
		t.Fatalf("status in the next agent = %q (%q), want a failure that never ran", got.Status, got.Error)
	}
}

// A shim still waiting can be told to start by whoever created the exec, so a
// later agent leaves it until something ends it on purpose.
func TestALeftExecWithAWaitingShimIsEndedOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	units := &leftUnits{loaded: true}
	newAgent := agents(t, units)
	created := createLeft(t, newAgent())
	if err := os.WriteFile(created.SocketPath, nil, 0o600); err != nil {
		t.Fatalf("write socket: %v", err)
	}

	next := newAgent()
	got, _ := next.Get(ctx, created.ID)
	if got.Status != StatusStarting || !next.LeftStarting(got) {
		t.Fatalf("status = %q, left = %v; want a left starting exec", got.Status, next.LeftStarting(got))
	}
	ended, err := next.EndLeftLaunch(ctx, created.ID)
	if err != nil {
		t.Fatalf("end left launch: %v", err)
	}
	if !ended.NeverRan() {
		t.Fatalf("status = %q, want a failure that never ran", ended.Status)
	}
	if len(units.stopped) != 1 || unitBaseName(units.stopped[0]) != unitBaseName(created.Unit) {
		t.Fatalf("stopped units = %v, want %q", units.stopped, created.Unit)
	}
	if _, err := os.Stat(created.SocketPath); !os.IsNotExist(err) {
		t.Fatalf("socket stat error = %v, want it removed", err)
	}
}

// A rex run has no unit until it starts, so a later agent can still start it.
func TestALeftRexExecStaysStarting(t *testing.T) {
	ctx := context.Background()
	newAgent := agents(t, &leftUnits{})
	created := createLeft(t, newAgent())
	record, err := readRuntime(created.RuntimePath)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	record.Runtime = RuntimeRex
	if err := writeRuntime(created.RuntimePath, record); err != nil {
		t.Fatalf("write record: %v", err)
	}

	if got, _ := newAgent().Get(ctx, created.ID); got.Status != StatusStarting {
		t.Fatalf("status = %q, want %q", got.Status, StatusStarting)
	}
}

// A start by id takes up a left run, so it is no longer there to end.
func TestAStartedLeftExecIsNotEnded(t *testing.T) {
	ctx := context.Background()
	units := &leftUnits{loaded: true}
	newAgent := agents(t, units)
	created := createLeft(t, newAgent())
	next := newAgent()
	// No shim answers in this test, so the start itself waits until its
	// context ends.
	starting, cancel := context.WithCancel(ctx)
	cancel()
	record, _ := readRuntime(created.RuntimePath)
	_, _ = next.Start(starting, testCaller, created.ID)
	if next.LeftStarting(record) {
		t.Fatal("a run this agent was asked to start still reads as left")
	}
}
