package execs

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// pruneFixture is a manager whose execs a test ages by hand: seed puts one in
// the durable store and, for one of this boot, in the runtime directory.
type pruneFixture struct {
	manager *Manager
	audit   *recordingAudit
	units   *stopCountingUnits
	cutoff  time.Time
}

type stopCountingUnits struct {
	fakeUnitManager
	stopped []string
	stopErr error
	onStop  func()
}

func (u *stopCountingUnits) Stop(_ context.Context, unit string) error {
	u.stopped = append(u.stopped, unit)
	if u.onStop != nil {
		u.onStop()
	}
	return u.stopErr
}

func newPruneFixture(t *testing.T) *pruneFixture {
	t.Helper()
	f := &pruneFixture{audit: newRecordingAudit(), units: &stopCountingUnits{}, cutoff: time.Now().UTC().Add(-HistoryRetention)}
	manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: f.units, Audit: f.audit})
	if err != nil {
		t.Fatal(err)
	}
	f.manager = manager
	return f
}

func (f *pruneFixture) seed(t *testing.T, exec Exec, thisBoot bool) {
	t.Helper()
	exec.Unit = "discobox-exec-" + exec.ID
	if exec.CreatedAt.IsZero() {
		exec.CreatedAt = f.cutoff.Add(-48 * time.Hour)
	}
	f.audit.records[exec.ID] = exec
	if thisBoot {
		exec = f.manager.withRuntimePaths(exec)
		if err := writeRuntime(exec.RuntimePath, exec); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *pruneFixture) prune(t *testing.T, keep func(Exec) bool) int {
	t.Helper()
	pruned, err := f.manager.Prune(t.Context(), f.cutoff, keep)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	return pruned
}

func (f *pruneFixture) ids(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, exec := range f.manager.List(t.Context()) {
		ids = append(ids, exec.ID)
	}
	slices.Sort(ids)
	return ids
}

func keepNone(Exec) bool { return false }

func TestPruneTakesOnlySettledExecsPastTheCutoff(t *testing.T) {
	f := newPruneFixture(t)
	old, recent := f.cutoff.Add(-time.Hour), f.cutoff.Add(time.Hour)
	f.seed(t, Exec{ID: "old-exited", Status: StatusExited, ExitedAt: &old}, false)
	f.seed(t, Exec{ID: "old-failed", Status: StatusFailed, ExitedAt: &old}, false)
	f.seed(t, Exec{ID: "old-lost", Status: StatusLost, ExitedAt: &old}, false)
	f.seed(t, Exec{ID: "old-this-boot", Status: StatusExited, ExitedAt: &old}, true)
	// An older agent recorded some ends without their time.
	f.seed(t, Exec{ID: "old-undated", Status: StatusExited}, false)
	f.seed(t, Exec{ID: "old-kept", Status: StatusExited, ExitedAt: &old, Metadata: map[string]string{"owner": "x"}}, true)
	// Created long ago, ended just now: its age is its end's.
	f.seed(t, Exec{ID: "recent", Status: StatusExited, ExitedAt: &recent}, false)
	f.seed(t, Exec{ID: "running", Status: StatusStarting}, true)

	if pruned := f.prune(t, func(e Exec) bool { return e.Metadata["owner"] != "" }); pruned != 5 {
		t.Errorf("pruned %d execs, want 5", pruned)
	}
	if got, want := f.ids(t), []string{"old-kept", "recent", "running"}; !slices.Equal(got, want) {
		t.Errorf("listed after the prune: %v, want %v", got, want)
	}
	if _, err := os.Stat(f.manager.runtimePath("old-this-boot")); !os.IsNotExist(err) {
		t.Errorf("a pruned exec's runtime file is still there: %v", err)
	}
	// Only an exec of this boot can have a unit left.
	if want := []string{"discobox-exec-old-this-boot"}; !slices.Equal(f.units.stopped, want) {
		t.Errorf("stopped %v, want %v", f.units.stopped, want)
	}
	if pruned := f.prune(t, func(e Exec) bool { return e.Metadata["owner"] != "" }); pruned != 0 {
		t.Errorf("a second prune removed %d execs", pruned)
	}
}

// The runtime file is this boot's word on an exec, and the durable state can
// be behind it.
func TestPruneGoesByTheRuntimeFile(t *testing.T) {
	f := newPruneFixture(t)
	old := f.cutoff.Add(-time.Hour)
	f.seed(t, Exec{ID: "relaunched", Status: StatusStarting}, true)
	record := f.audit.records["relaunched"]
	record.Status, record.ExitedAt = StatusExited, &old
	f.audit.records["relaunched"] = record
	if pruned := f.prune(t, keepNone); pruned != 0 {
		t.Fatalf("pruned %d execs, want the running one left", pruned)
	}
}

// An exec started again while its old unit was being stopped is not the one
// the prune decided on.
func TestPruneLeavesAnExecThatMovedOn(t *testing.T) {
	f := newPruneFixture(t)
	old := f.cutoff.Add(-time.Hour)
	f.seed(t, Exec{ID: "ex", Status: StatusExited, ExitedAt: &old}, true)
	f.units.onStop = func() {
		exec, _ := f.manager.readRuntime("ex")
		exec.Status, exec.ExitedAt, exec.Unit = StatusStarting, nil, "discobox-exec-ex-g2"
		if err := writeRuntime(exec.RuntimePath, exec); err != nil {
			t.Error(err)
		}
	}
	if pruned := f.prune(t, keepNone); pruned != 0 {
		t.Fatalf("pruned %d execs, want the relaunched one left", pruned)
	}
	if exec, ok := f.manager.readRuntime("ex"); !ok || exec.Status != StatusStarting {
		t.Fatalf("runtime = %+v, %v, want the new run", exec, ok)
	}
}

// A failure leaves the exec whole for the next prune, and the rest pruned.
func TestPruneFailureLeavesTheExecWhole(t *testing.T) {
	f := newPruneFixture(t)
	old := f.cutoff.Add(-time.Hour)
	f.seed(t, Exec{ID: "stuck", Status: StatusExited, ExitedAt: &old}, true)
	f.seed(t, Exec{ID: "old", Status: StatusExited, ExitedAt: &old}, false)
	f.units.stopErr = errors.New("bus is away")
	if pruned, err := f.manager.Prune(t.Context(), f.cutoff, keepNone); err == nil || pruned != 1 {
		t.Fatalf("prune = %d, %v, want one pruned and an error", pruned, err)
	}
	if got := f.ids(t); !slices.Equal(got, []string{"stuck"}) {
		t.Fatalf("listed %v, want the exec that failed", got)
	}
	f.units.stopErr = nil
	if pruned := f.prune(t, keepNone); pruned != 1 {
		t.Fatalf("the next prune removed %d execs, want 1", pruned)
	}
}
