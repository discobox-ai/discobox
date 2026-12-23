package execs

import (
	"context"
	"errors"
	"log/slog"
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
	// Nothing says when it ended, and its start is no answer.
	f.seed(t, Exec{ID: "undated", Status: StatusExited}, false)
	f.seed(t, Exec{ID: "old-kept", Status: StatusExited, ExitedAt: &old, Metadata: map[string]string{"owner": "x"}}, true)
	// Created long ago, ended just now: its age is its end's.
	f.seed(t, Exec{ID: "recent", Status: StatusExited, ExitedAt: &recent}, false)
	f.seed(t, Exec{ID: "running", Status: StatusStarting}, true)

	if pruned := f.prune(t, func(e Exec) bool { return e.Metadata["owner"] != "" }); pruned != 4 {
		t.Errorf("pruned %d execs, want 4", pruned)
	}
	if got, want := f.ids(t), []string{"old-kept", "recent", "running", "undated"}; !slices.Equal(got, want) {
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

// An earlier agent's runtime file can say a run ended and not when. Its
// durable record's end, which the store always has, is what ages it.
func TestPruneAgesAnUndatedRuntimeFileByItsRecord(t *testing.T) {
	f := newPruneFixture(t)
	old, recent := f.cutoff.Add(-time.Hour), f.cutoff.Add(time.Hour)
	for id, end := range map[string]*time.Time{"old": &old, "recent": &recent} {
		f.seed(t, Exec{ID: id, Status: StatusLost}, true)
		record := f.audit.records[id]
		record.ExitedAt = end
		f.audit.records[id] = record
	}
	if pruned := f.prune(t, keepNone); pruned != 1 {
		t.Errorf("pruned %d execs, want 1", pruned)
	}
	if got := f.ids(t); !slices.Equal(got, []string{"recent"}) {
		t.Errorf("listed %v, want only the recent one", got)
	}
}

// The pruner prunes as it starts, not an interval later, and ends with its
// context.
func TestRunPrunerPrunesAtOnceAndStops(t *testing.T) {
	f := newPruneFixture(t)
	old := f.cutoff.Add(-time.Hour)
	f.seed(t, Exec{ID: "old", Status: StatusExited, ExitedAt: &old}, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.manager.RunPruner(ctx, slog.New(slog.DiscardHandler), keepNone)
	}()
	waitUntil(t, "the first prune", func() bool {
		_, err := os.Stat(f.manager.runtimePath("old"))
		return os.IsNotExist(err)
	})
	select {
	case <-done:
		t.Fatal("the pruner stopped after one prune")
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the pruner did not stop with its context")
	}
}

type endedUnits struct{ fakeUnitManager }

func (*endedUnits) Status(_ context.Context, unit string) (UnitStatus, error) {
	// systemd still has the unit, on its way down, and gives no exit time.
	return UnitStatus{Unit: unit, Loaded: true, Status: StatusLost}, nil
}

// lastObserved is a recordingAudit that keeps the state it was last given.
type lastObserved struct {
	*recordingAudit
	exec Exec
}

func (a *lastObserved) ObserveExec(_ context.Context, exec Exec) error {
	a.exec = cloneExec(exec)
	return nil
}

// A run found ended with no time is recorded as ending when it was found, and
// a later look does not move that.
func TestRefreshRecordsAnEndNobodyGave(t *testing.T) {
	audit := &lastObserved{recordingAudit: newRecordingAudit()}
	manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: &endedUnits{}, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-time.Hour)
	exec := manager.withRuntimePaths(Exec{ID: "ex", Unit: "discobox-exec-ex", Status: StatusRunning, CreatedAt: started, StartedAt: &started})
	if err := writeRuntime(exec.RuntimePath, exec); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	first, _ := manager.Get(t.Context(), "ex")
	if first.Status != StatusLost || first.ExitedAt == nil || first.ExitedAt.Before(before) {
		t.Fatalf("status %s, ended %v, want lost, ended when it was found", first.Status, first.ExitedAt)
	}
	if end := audit.exec.ExitedAt; end == nil || !end.Equal(*first.ExitedAt) {
		t.Fatalf("recorded end %v, want %v", end, first.ExitedAt)
	}
	if second, _ := manager.Get(t.Context(), "ex"); second.ExitedAt == nil || !second.ExitedAt.Equal(*first.ExitedAt) {
		t.Fatalf("the next refresh moved the end from %v to %v", first.ExitedAt, second.ExitedAt)
	}
}

// The prune lets go of a rex run as Delete does: a run of this boot loses its
// unit, its keeper, its block and its rex run, and one of an earlier boot,
// which has none of the rest left, its rex run. Restore would otherwise list
// both runs at every start of the agent.
func TestPruneReleasesARexRunAsDeleteDoes(t *testing.T) {
	audit, units, rex, runs := newRecordingAudit(), &rexUnits{}, &fakeRex{ready: true}, newRunStore()
	manager, err := NewManagerWithConfig(ManagerConfig{WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: units, Audit: audit, Rex: rex, RexStore: runs})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	cutoff := time.Now().UTC().Add(-HistoryRetention)
	ended := cutoff.Add(-time.Hour)
	for _, id := range []string{"thisboot", "earlier"} {
		exec := Exec{ID: id, Unit: "discobox-exec-" + id + "-g1", Runtime: RuntimeRex, Kept: true, BlockID: "block-" + id, Status: StatusExited, CreatedAt: ended.Add(-time.Hour), ExitedAt: &ended}
		audit.records[id] = exec
		if err := runs.SaveRexRun(ctx, RexRun{ExecID: id, Unit: exec.Unit}); err != nil {
			t.Fatal(err)
		}
		if id == "thisboot" {
			exec = manager.withRuntimePaths(exec)
			if err := writeRuntime(exec.RuntimePath, exec); err != nil {
				t.Fatal(err)
			}
		}
	}
	if pruned, err := manager.Prune(ctx, cutoff, keepNone); err != nil || pruned != 2 {
		t.Fatalf("pruned %d execs, %v; want both", pruned, err)
	}
	unit := "discobox-exec-thisboot-g1"
	if want := []string{unit + ".scope", keeperUnit(unit)}; !slices.Equal(units.stopped, want) {
		t.Errorf("stopped %q, want %q", units.stopped, want)
	}
	if want := []string{unit + ".scope block-thisboot"}; !slices.Equal(rex.closed, want) {
		t.Errorf("closed blocks %q, want %q", rex.closed, want)
	}
	if left, _ := runs.ListRexRuns(ctx); len(left) != 0 {
		t.Errorf("rex runs left: %+v", left)
	}
}
