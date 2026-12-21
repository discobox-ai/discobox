package execs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// runStore is a RexRunStore kept in memory.
type runStore struct {
	mu   sync.Mutex
	runs map[string]RexRun
}

func newRunStore() *runStore { return &runStore{runs: map[string]RexRun{}} }

func (s *runStore) SaveRexRun(_ context.Context, run RexRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[run.ExecID] = run
	return nil
}

func (s *runStore) ListRexRuns(context.Context) ([]RexRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []RexRun
	for _, run := range s.runs {
		out = append(out, run)
	}
	return out, nil
}

func (s *runStore) update(execID, unit string, change func(*RexRun)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run, ok := s.runs[execID]; ok && run.Unit == unit {
		change(&run)
		s.runs[execID] = run
	}
	return nil
}

func (s *runStore) RecordRexEnd(_ context.Context, execID, unit, outcome string) error {
	return s.update(execID, unit, func(run *RexRun) { run.Outcome = outcome })
}

func (s *runStore) SetRexRecord(_ context.Context, execID, unit, record string) error {
	return s.update(execID, unit, func(run *RexRun) { run.Record = record })
}

func (s *runStore) SetRexRunnerStarted(_ context.Context, execID, unit string) error {
	return s.update(execID, unit, func(run *RexRun) { run.RunnerStarted = true })
}

func (s *runStore) DeleteRexRun(_ context.Context, execID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, execID)
	return nil
}

// takeAll is a terminal layer that takes back whatever it is asked about, as
// the box's own user.
type takeAll struct{}

func (takeAll) Restores(Exec, bool) bool { return true }
func (takeAll) Resume(context.Context, Exec) (RestoredShell, error) {
	return RestoredShell{Env: map[string]string{}}, nil
}
func (takeAll) Failed(context.Context, string) {}
func (takeAll) Released(context.Context)       {}

// A run taken back is recorded as it started, so the next restart takes it
// back again: a box's terminal comes through every restart, not the first.
func TestARestoredRunIsRestoredAgain(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rex restores Linux terminals")
	}
	// The box's user, who is not the agent's.
	user := &User{Name: "nobody"}
	store := newRunStore()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace",
		RuntimeDir:  t.TempDir(),
		Units:       &rexUnits{},
		Rex:         &fakeRex{ready: true},
		RexStore:    store,
		AgentPath:   os.Executable,
		DefaultUser: user,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.SetRestorer(takeAll{})
	ctx := context.Background()
	resolved, err := manager.ResolveUser(CreateRequest{})
	if err != nil {
		t.Skipf("no user to run as: %v", err)
	}
	ids, err := launchIdentity(resolved)
	if err != nil {
		t.Fatal(err)
	}
	plan := rexexec.Plan{Restore: true, UID: ids.uid, GID: ids.gid, Groups: ids.groups}

	manager.Instance("first", true)
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	for restart, instance := range []string{"second", "third", "fourth"} {
		manager.ResumeRecords(ctx, started.BlockID, true)
		manager.Instance(instance, true)
		expected := manager.Expect(ctx, instance, plan, []rexexec.RestoreBlock{{ID: started.BlockID, PID: 42}})
		if len(expected) != 1 || expected[0].ExecID != created.ID {
			runs, _ := store.ListRexRuns(ctx)
			t.Fatalf("restart %d expects %+v, want the run taken back; runs %+v", restart+1, expected, runs)
		}
		if _, err := manager.Takeover(ctx, expected[0], rexexec.TakeoverRef{HelperPID: 43}); err != nil {
			t.Fatal(err)
		}
		if err := manager.Confirm(ctx, expected[0], true); err != nil {
			t.Fatal(err)
		}
		runs, _ := store.ListRexRuns(ctx)
		if len(runs) != 1 || runs[0].UID != ids.uid || runs[0].GID != ids.gid || !slices.Equal(runs[0].Groups, ids.groups) {
			t.Fatalf("restart %d recorded %+v, want the identity %+v", restart+1, runs, ids)
		}
	}
}

// A terminal stopped while its restored shell was on its way is left stopped,
// and only the restored block goes.
func TestAStoppedRunIsNotTakenBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rex restores Linux terminals")
	}
	store := newRunStore()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: &rexUnits{},
		Rex: &fakeRex{ready: true}, RexStore: store, AgentPath: os.Executable,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.SetRestorer(takeAll{})
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Stop(ctx, testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	expected := rexexec.Expected{ExecID: created.ID, BlockID: started.BlockID, PID: 42}
	if _, err := manager.Takeover(ctx, expected, rexexec.TakeoverRef{}); !errors.Is(err, rexexec.ErrNotRestorable) {
		t.Fatalf("takeover of a stopped run = %v, want ErrNotRestorable", err)
	}
}

// A takeover that fails after its run was confirmed is a failed start, not
// the harness exiting: the primary's start is cleared, as a failed start's is.
func TestAFailedTakeoverClearsTheStartItConfirmed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rex restores Linux terminals")
	}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: &rexUnits{},
		Rex: &fakeRex{ready: true}, RexStore: newRunStore(), AgentPath: os.Executable,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.StartedAt == nil {
		t.Fatalf("the run did not start: %+v", started)
	}
	manager.failTakeover(ctx, created.ID, started.BlockID, "the restored shell was not taken back")
	got, ok := manager.Get(context.Background(), created.ID)
	if !ok || got.Status != StatusFailed || got.StartedAt != nil || got.PID != 0 {
		t.Fatalf("exec = %s, started %v, pid %d (found %v)", got.Status, got.StartedAt, got.PID, ok)
	}
}

// A takeover the agent failed itself is over: the keeper's exit line for it
// does not fail it a second time.
func TestAFailedTakeoverIsNotFailedTwice(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rex restores Linux terminals")
	}
	store := newRunStore()
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: &rexUnits{},
		Rex: &fakeRex{ready: true}, RexStore: store, AgentPath: os.Executable,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	created, err := manager.Create(ctx, testCaller, CreateRequest{Command: []string{"bash"}, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ctx, testCaller, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.runs[created.ID]; !ok {
		t.Fatal("the run was not recorded")
	}
	if err := store.RecordRexEnd(ctx, created.ID, unitBaseName(started.Unit), RexGone); err != nil {
		t.Fatal(err)
	}
	manager.TakeoverFailed(ctx, started.BlockID)
	if got, _ := manager.Get(context.Background(), created.ID); got.Status != StatusRunning {
		t.Fatalf("a run whose takeover the agent had ended is %s, want it left alone", got.Status)
	}
}

// A box that has run execs since it started is running, not starting.
func TestRanThisBoot(t *testing.T) {
	dir := t.TempDir()
	if RanThisBoot(dir) {
		t.Error("a box with no records reads as having run")
	}
	if err := writeRuntime(filepath.Join(dir, "ex.json"), Exec{ID: "ex", Status: StatusExited}); err != nil {
		t.Fatal(err)
	}
	if !RanThisBoot(dir) {
		t.Error("a box with a record reads as starting")
	}
}
