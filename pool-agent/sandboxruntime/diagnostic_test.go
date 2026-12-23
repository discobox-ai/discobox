package sandboxruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/handover"
)

// snapshots are the diagnostic snapshots of sandboxID in the pool's outbox,
// oldest first, once every one under way is taken.
func snapshots(t *testing.T, r *sandboxCore, sandboxID string) []sandboxdiagnostic.Document {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := r.AwaitBackground(ctx); err != nil {
		t.Fatalf("snapshots still being taken: %v", err)
	}
	documents, err := r.diagnosticOutbox().Pending(sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	// Two taken in one millisecond have IDs in no order.
	slices.SortFunc(documents, func(a, b sandboxdiagnostic.Document) int { return a.At.Compare(b.At) })
	return documents
}

func wantSnapshots(t *testing.T, r *sandboxCore, sandboxID string, want int) []sandboxdiagnostic.Document {
	t.Helper()
	documents := snapshots(t, r, sandboxID)
	if len(documents) != want {
		t.Fatalf("%d snapshots, want %d: %+v", len(documents), want, documents)
	}
	return documents
}

func wantNamed(t *testing.T, err error, id string) {
	t.Helper()
	if err == nil || !strings.HasSuffix(err.Error(), "(diagnostic "+id+")") {
		t.Fatalf("error = %v, want it to end naming diagnostic %s", err, id)
	}
}

// ageCaptures makes every capture recorded of sandboxID too old to be
// repeated.
func ageCaptures(t *testing.T, r *sandboxCore, sandboxID string) {
	t.Helper()
	r.diagnosticsMu.Lock()
	defer r.diagnosticsMu.Unlock()
	record, _ := r.readDiagnostics(sandboxID)
	for key, earlier := range record.Captures {
		earlier.At = earlier.At.Add(-diagnosticRepeat)
		record.Captures[key] = earlier
	}
	r.writeDiagnostics(sandboxID, record)
}

func createdMachine(t *testing.T, sandboxID string) *machineFixture {
	t.Helper()
	f := newMachineFixture(t, nil)
	if _, err := f.runtime.CreateSandbox(context.Background(), machineCreate(sandboxID)); err != nil {
		t.Fatal(err)
	}
	wantSnapshots(t, &f.runtime.sandboxCore, sandboxID, 0)
	return f
}

// A start that fails takes one snapshot, names it in its error, and names it
// again rather than take another while the same failure repeats. Only an
// operation that brings the sandbox up ends the run of failures.
func TestAFailedStartIsCapturedOnceAndNamed(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.startRefused.Store(true)
	err := r.StartSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	operation := document.Operation
	if !document.First || document.SandboxID != "sbx_1" || !sandboxdiagnostic.ValidID(document.ID) ||
		operation.Kind != "start" || operation.Trigger != "instruction" || operation.Outcome != "stalled" ||
		operation.Step != PhaseStartingContainer || operation.ProblemType != workerapimodel.ErrorTypeOperationStalled ||
		!sandboxdiagnostic.ValidID(operation.ID) || !strings.Contains(operation.Message, "refused") ||
		operation.Ended.Before(operation.Began) {
		t.Fatalf("document = %+v", document)
	}
	if len(document.Steps.Steps) == 0 || document.Steps.Steps[0].WindowSeconds != int64(machineStartTimeout/time.Second) {
		t.Fatalf("steps = %+v", document.Steps)
	}
	pool := document.Pool
	if pool == nil || pool.PowerLock == nil || !pool.PowerLock.Held || pool.PowerLock.Holder != "start" || pool.PowerLock.OperationID != operation.ID ||
		pool.Started == nil || !*pool.Started || pool.Layer == "" || !strings.Contains(pool.SandboxAgentVersion, "@sha256:") || pool.PoolAgentVersion == "" || pool.Error != "" {
		t.Fatalf("pool = %+v", pool)
	}
	if document.Provider == nil || document.Provider.State != "stopped" || document.Provider.ID == "" || document.Provider.Error != "" {
		t.Fatalf("provider = %+v", document.Provider)
	}
	if document.Guest == nil || !strings.Contains(document.Guest.Error, "stopped") {
		t.Fatalf("guest = %+v, want it to say why it was not asked", document.Guest)
	}

	// The same outcome again.
	wantNamed(t, r.StartSandbox(ctx, "sbx_1", nil), document.ID)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)
	// Another kind of operation is another key, and not the first of the run.
	err = r.EnsureSandboxRunning(WithTrigger(ctx, TriggerStartOnUse), "sbx_1")
	second := wantSnapshots(t, &r.sandboxCore, "sbx_1", 2)[1]
	wantNamed(t, err, second.ID)
	if second.First || second.Operation.Kind != "ensure-running" || second.Operation.Trigger != "start-on-use" {
		t.Fatalf("second = %+v", second)
	}
	// Past the repeat window the same outcome is captured again.
	ageCaptures(t, &r.sandboxCore, "sbx_1")
	third := func() sandboxdiagnostic.Document {
		err := r.StartSandbox(ctx, "sbx_1", nil)
		documents := wantSnapshots(t, &r.sandboxCore, "sbx_1", 3)
		wantNamed(t, err, documents[2].ID)
		return documents[2]
	}()
	if third.First {
		t.Fatal("a third failure in a row was marked the first")
	}

	// A stop does not end the run; a start that brings it up does.
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if record, _ := r.readDiagnostics("sbx_1"); !record.Open {
		t.Fatal("a stop ended the run of failures")
	}
	f.driver.startRefused.Store(false)
	if err := r.StartSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if record, _ := r.readDiagnostics("sbx_1"); record.Open {
		t.Fatal("a start that brought the sandbox up left the run of failures open")
	}
}

// A stall behind a driver call an earlier operation abandoned takes no
// snapshot of its own, and names the earlier one, which the call's mark keeps
// for either agent of a handover.
func TestAStallBehindAnAbandonedCallNamesTheSnapshotOfTheOneThatAbandonedIt(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_9")
	r := f.runtime
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang

	stop, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	stopErr := r.StopSandbox(stop, "sbx_9", nil)
	if !errors.Is(PowerOutcome(stopErr), ErrStalled) {
		t.Fatalf("stop = %v, want a stall", stopErr)
	}
	document := wantSnapshots(t, &r.sandboxCore, "sbx_9", 1)[0]
	wantNamed(t, stopErr, document.ID)
	if document.Operation.Outcome != "stalled" || document.Operation.Step != stepStopping ||
		len(document.Pool.AbandonedCalls) != 1 || document.Pool.AbandonedCalls[0].Operation != "stop" {
		t.Fatalf("document = %+v, pool = %+v", document.Operation, document.Pool)
	}
	// The machine still runs, so its guest is asked.
	if !strings.Contains(document.Guest.Journal, "journalctl -n 200 --no-pager -o short-iso") || !strings.Contains(document.Guest.SystemState, "is-system-running") ||
		document.Guest.Jobs == "" || document.Guest.FailedUnits == "" || document.Guest.Error != "" {
		t.Fatalf("guest = %+v", document.Guest)
	}
	name, err := machineName("sbx_9")
	if err != nil {
		t.Fatal(err)
	}
	if note, ok := readAbandoned(r.abandonedMarkPath(name)); !ok || note.Operation != "stop" || note.Diagnostic != document.ID {
		t.Fatalf("the abandoned call's mark says %+v, %v", note, ok)
	}

	for _, attempt := range []func(context.Context) error{
		func(ctx context.Context) error { return r.StopSandbox(ctx, "sbx_9", nil) },
		func(ctx context.Context) error {
			// As the other agent of a handover meets it: by the mark alone.
			value, _ := r.abandoned.LoadAndDelete(name)
			defer r.abandoned.Store(name, value)
			return r.StopSandbox(ctx, "sbx_9", nil)
		},
	} {
		waiting, cancelWaiting := context.WithTimeout(ctx, 300*time.Millisecond)
		err := attempt(waiting)
		cancelWaiting()
		wantNamed(t, err, document.ID)
		wantSnapshots(t, &r.sandboxCore, "sbx_9", 1)
	}
	// An accepted start waits no longer than the request that began it asked,
	// whose caller may leave first.
	waiting, cancelWaiting := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelWaiting()
	if err := r.StartSandbox(waiting, "sbx_9", nil); err == nil {
		t.Fatal("a start behind an abandoned stop succeeded")
	}
	wantSnapshots(t, &r.sandboxCore, "sbx_9", 1)
}

// A machine recorded as needing a repair refuses its starts naming the
// snapshot of the failure that recorded it, until the record is cleared.
func TestARefusalForARepairNamesTheSnapshotOfWhatNeededIt(t *testing.T) {
	ctx := context.Background()
	shortenGuestInitWait(t, 200*time.Millisecond)
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initGone.Store(true)
	err := r.StartSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if document.Operation.Outcome != "failed" || document.Operation.ProblemType != "" {
		t.Fatalf("operation = %+v", document.Operation)
	}
	ageCaptures(t, &r.sandboxCore, "sbx_1")
	wantNamed(t, r.StartSandbox(ctx, "sbx_1", nil), document.ID)
	wantNamed(t, r.RestartSandbox(ctx, "sbx_1", nil), document.ID)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)
	if err := r.ArchiveSandbox(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if record, _, err := r.readMachineRecord("sbx_1"); err != nil || record.RefusalDiagnostic != "" {
		t.Fatalf("record after an archive = %+v, %v", record, err)
	}
}

// A machine whose root is recorded lost refuses its starts as a lost root,
// naming the snapshot of the start that found it, and takes none of its own:
// a box started again and again keeps the snapshot that matters among the
// newest it keeps.
func TestARefusalForALostRootNamesTheSnapshotOfWhatFoundIt(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.initMissing.Store(true)
	err := r.StartSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if !errors.Is(err, ErrRootLost) || document.Operation.Outcome != "failed" || document.Operation.ProblemType != workerapimodel.ErrorTypeSandboxRootLost {
		t.Fatalf("start = %v, operation = %+v", err, document.Operation)
	}
	if lost := document.Pool.RootLost; lost == nil || !*lost {
		t.Fatalf("the snapshot's pool section = %+v, want the root recorded lost", document.Pool)
	}
	ageCaptures(t, &r.sandboxCore, "sbx_1")
	for name, err := range map[string]error{
		"start":   r.StartSandbox(ctx, "sbx_1", nil),
		"restart": r.RestartSandbox(ctx, "sbx_1", nil),
	} {
		if !errors.Is(err, ErrRootLost) {
			t.Errorf("a later %s = %v, want it refused as a lost root", name, err)
		}
		wantNamed(t, err, document.ID)
	}
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)
	if err := r.ArchiveSandbox(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if record, _, err := r.readMachineRecord("sbx_1"); err != nil || record.RootLost || record.RefusalDiagnostic != "" {
		t.Fatalf("record after an archive = %+v, %v", record, err)
	}
}

// A failure that records what refuses every later start takes a snapshot of
// its own even where it repeats an earlier outcome, since each of those
// refusals names it; any other repeat names the earlier one.
func TestAFailureThatRefusesLaterStartsIsNeverARepeat(t *testing.T) {
	f := createdMachine(t, "sbx_1")
	r := &f.runtime.sandboxCore
	capture := func(mayRepeat bool) string {
		t.Helper()
		document := sandboxdiagnostic.Document{
			SandboxID: "sbx_1", At: time.Now().UTC(),
			Operation: sandboxdiagnostic.Operation{Kind: string(opStart), Outcome: sandboxdiagnostic.OutcomeFailed, Step: PhaseStartingContainer, Message: "failed"},
		}
		entry, id := r.recordCapture(&document, mayRepeat)
		if entry != nil {
			if err := entry.Finish(document); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	first := capture(true)
	if repeat := capture(true); repeat != first {
		t.Fatalf("a repeat named %s, want the earlier %s", repeat, first)
	}
	if own := capture(false); own == "" || own == first {
		t.Fatalf("a failure that refuses later starts named %q, want a snapshot of its own", own)
	}
}

// A record that refuses starts with no snapshot to name, as one an earlier
// release wrote, has the next refused start take one and keep it, and the
// refusals after it name that one.
func TestARefusalWithNoSnapshotTakesOneAndKeepsIt(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	record, _, err := r.readMachineRecord("sbx_1")
	if err != nil {
		t.Fatal(err)
	}
	record.RootLost = true
	if err := r.writeMachineRecord("sbx_1", record); err != nil {
		t.Fatal(err)
	}
	err = r.StartSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if !errors.Is(err, ErrRootLost) {
		t.Fatalf("start = %v, want it refused as a lost root", err)
	}
	if record, _, err := r.readMachineRecord("sbx_1"); err != nil || record.RefusalDiagnostic != document.ID {
		t.Fatalf("record = %+v, %v, want it to keep diagnostic %s", record, err, document.ID)
	}
	ageCaptures(t, &r.sandboxCore, "sbx_1")
	wantNamed(t, r.StartSandbox(ctx, "sbx_1", nil), document.ID)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)
}

// An answer that says what the sandbox is, or an operation never accepted,
// takes no snapshot and names none.
func TestARefusalTakesNoSnapshot(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	refused := func(name string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || strings.Contains(err.Error(), "diagnostic") {
			t.Errorf("%s = %v, want %v with no snapshot named", name, err, want)
		}
	}
	r.authorizeStart = func(context.Context, string, int64) error { return ErrStartNotAuthorized }
	req := &workerapimodel.PoolSandboxOperationRequest{}
	req.StartEpoch.SetTo(3)
	refused("a start not authorized", r.StartSandbox(ctx, "sbx_1", req), ErrStartNotAuthorized)
	r.authorizeStart = nil
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	refused("a suspend of a stopped sandbox", r.SuspendSandbox(ctx, "sbx_1", nil), ErrNotRunning)
	_, err := r.PowerDownSandbox(ctx, "sbx_1", PowerDownIdle)
	refused("a power-down of a stopped sandbox", err, ErrPowerDownRefused)
	if err := r.ArchiveSandbox(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	refused("a start of an archived sandbox", r.StartSandbox(ctx, "sbx_1", nil), ErrArchived)
	refused("a start of no sandbox", r.StartSandbox(ctx, "sbx_2", nil), ErrNotFound)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 0)
	wantSnapshots(t, &r.sandboxCore, "sbx_2", 0)
}

// A suspend whose freeze its driver refuses failed. A power-down whose freeze
// fails goes on to a stop, and only that stop's end is its outcome.
func TestAFreezeThatFailsIsASuspendsFailureAndNotAPowerDowns(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	f.driver.pauseRefused.Store(true)
	err := r.SuspendSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if document.Operation.Kind != "suspend" || document.Operation.Outcome != "failed" || document.Operation.Step != stepFreezing {
		t.Fatalf("operation = %+v", document.Operation)
	}
	// Its stop refused too, the power-down ends as the stop does.
	f.driver.shutdownRefused.Store(true)
	f.driver.killRefused.Store(true)
	_, err = r.PowerDownSandbox(ctx, "sbx_1", PowerDownSleep)
	document = wantSnapshots(t, &r.sandboxCore, "sbx_1", 2)[1]
	wantNamed(t, err, document.ID)
	if document.Operation.Kind != "power-down" || document.Operation.Trigger != "power-down" || document.Operation.Outcome != "stalled" || document.Operation.Step != stepStopping {
		t.Fatalf("operation = %+v", document.Operation)
	}
	f.driver.shutdownRefused.Store(false)
	f.driver.killRefused.Store(false)
	if _, err := r.PowerDownSandbox(ctx, "sbx_1", PowerDownSleep); err != nil {
		t.Fatal(err)
	}
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 2)
}

// An accepted start that fails once its caller has gone is captured holding
// the power lock, and whoever joined it, or reads its failure kept for its
// admission, is given the same snapshot.
func TestAStartThatOutlivesItsCallerNamesOneSnapshotToAll(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	r.agentReadyTimeout = 2 * time.Second
	r.authorizeStart = func(context.Context, string, int64) error { return nil }
	f.agents.mu.Lock()
	f.agents.healthzHeld, f.agents.healthzAsked = make(chan struct{}), make(chan struct{}, 1)
	f.agents.mu.Unlock()
	req := &workerapimodel.PoolSandboxOperationRequest{}
	req.StartEpoch.SetTo(3)
	start, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	err := r.StartSandbox(start, "sbx_1", req)
	if !errors.Is(err, ErrOperationRunning) || strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("start whose caller left = %v, want it still running and no snapshot named", err)
	}
	if _, locked, err := r.tryLockPower("sbx_1", "test"); err != nil || locked {
		t.Fatalf("lock after the caller left = %v, %v; want the operation to hold it", locked, err)
	}
	joined := r.StartSandbox(ctx, "sbx_1", req)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, joined, document.ID)
	lock := document.Pool.PowerLock
	if document.Operation.Kind != "start" || document.Operation.Step != PhaseWaitingForAgent || document.Operation.Outcome != "failed" ||
		!lock.Held || lock.OperationID != document.Operation.ID {
		t.Fatalf("document = %+v, lock = %+v", document.Operation, lock)
	}
	// Too old to be repeated, so a start that ran again would take another.
	ageCaptures(t, &r.sandboxCore, "sbx_1")
	wantNamed(t, r.StartSandbox(ctx, "sbx_1", req), document.ID)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)
}

// A guest that does not answer costs the snapshot its deadline and only the
// answers it did not give, holds the lock no longer, and has the next snapshot
// ask nothing outside the pool while it is still being asked.
func TestAGuestThatDoesNotAnswerBoundsTheCapture(t *testing.T) {
	previous := captureTimeout
	captureTimeout = 700 * time.Millisecond
	t.Cleanup(func() { captureTimeout = previous })
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f.driver.questionsHang, f.driver.journalAnswers = hang, true
	f.driver.shutdownRefused.Store(true)
	f.driver.killRefused.Store(true)

	began := time.Now()
	err := r.StopSandbox(ctx, "sbx_1", nil)
	if took := time.Since(began); took >= captureTimeout {
		t.Fatalf("the stop's caller waited %s, for its snapshot", took)
	}
	// The snapshot holds the lock until it is taken.
	if holder, ok := r.powerHolder("sbx_1"); !ok || holder.Operation != "stop" || holder.OperationID == "" {
		t.Fatalf("holder while the snapshot is taken = %+v, %v", holder, ok)
	}
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if document.Guest.Journal == "" || !strings.Contains(document.Guest.Error, "systemctl list-jobs did not answer within 700ms") || strings.Contains(document.Guest.Error, "journalctl") {
		t.Fatalf("guest = %+v", document.Guest)
	}
	if document.Provider.State != "running" || document.Provider.Error != "" {
		t.Fatalf("provider = %+v", document.Provider)
	}
	if _, ok := r.powerHolder("sbx_1"); ok {
		t.Fatal("the lock still names a holder once the snapshot is taken")
	}
	if held, err := handover.Held(r.captureMarkPath("sbx_1")); err != nil || !held {
		t.Fatalf("capture mark = %v, %v; want it held by the questions still unanswered", held, err)
	}
	err = r.RestartSandbox(ctx, "sbx_1", nil)
	second := wantSnapshots(t, &r.sandboxCore, "sbx_1", 2)[1]
	wantNamed(t, err, second.ID)
	for _, reason := range []string{second.Provider.Error, second.Guest.Error} {
		if !strings.Contains(reason, "earlier snapshot") {
			t.Fatalf("provider = %+v, guest = %+v", second.Provider, second.Guest)
		}
	}
}

// Whoever gives up waiting for the power lock is logged with what holds it.
func TestGivingUpOnThePowerLockNamesItsHolder(t *testing.T) {
	logged := captureLog(t)
	core := &sandboxCore{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"}
	unlock, err := core.lockPower(context.Background(), "sbx_1", "cache clear")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := core.beginPower(ctx, "sbx_1", powerStop, TriggerInstruction); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("beginPower = %v", err)
	}
	unlock()
	if out := logged.String(); strings.Count(out, "gave up waiting") != 1 || !strings.Contains(out, `holder="cache clear"`) || !strings.Contains(out, "operation=stop") {
		t.Fatalf("logged %q", out)
	}
	if data, err := os.ReadFile(core.powerLockPath("sbx_1")); err != nil || len(data) != 0 {
		t.Fatalf("a lock let go of still says %q (%v)", data, err)
	}
}

// A process that exited between writing a snapshot and recording it left the
// record short; the outbox makes it up, before anything is sent from it.
func TestARecordLeftShortIsMadeUpFromTheOutbox(t *testing.T) {
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	if err := r.StopSandbox(ctx, "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	f.driver.startRefused.Store(true)
	_ = r.StartSandbox(ctx, "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	if err := os.Remove(r.diagnosticsRecordPath("sbx_1")); err != nil {
		t.Fatal(err)
	}
	sending, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	var sent sandboxdiagnostic.Document
	r.SendDiagnostics(sending, slog.Default(), func(_ context.Context, document sandboxdiagnostic.Document) error {
		sent = document
		stop()
		return nil
	})
	if sent.ID != document.ID {
		t.Fatalf("sent %q, want %q", sent.ID, document.ID)
	}
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 0)
	wantNamed(t, r.StartSandbox(ctx, "sbx_1", nil), document.ID)
	if data, err := os.ReadFile(r.diagnosticsRecordPath("sbx_1")); err != nil || !json.Valid(data) {
		t.Fatalf("record = %q, %v", data, err)
	}
}

// A removal that fails after the tree is gone does not make the tree again to
// record its snapshot.
func TestASnapshotOfARemovedSandboxMakesNoTree(t *testing.T) {
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), projectID: "proj_1", poolID: "pool_1"})
	ctx, attempt, err := r.beginPower(context.Background(), "sbx_1", powerRemoval, TriggerReconcile)
	if err != nil {
		t.Fatal(err)
	}
	attemptFrom(ctx).step(stepRemoving, 0)
	err = attempt.end(errors.New("the registry would not answer"))
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if _, err := os.Stat(filepath.Dir(r.diagnosticsRecordPath("sbx_1"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the tree of a removed sandbox: %v, want none", err)
	}
	if document.Provider.Error == "" || document.Guest.Error == "" {
		t.Fatalf("a daemon that cannot be reached left provider %+v and guest %+v", document.Provider, document.Guest)
	}
}

// A container's provider section is Docker's: how it exited, and the end of
// its log.
func TestADockerSnapshotSaysHowTheContainerExited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/_ping"):
		case strings.HasSuffix(path, "/containers/json"):
			_, _ = io.WriteString(w, `[{"Id":"ctr_1","Labels":{}}]`)
		case strings.HasSuffix(path, "/containers/ctr_1/json"):
			_, _ = io.WriteString(w, `{"Id":"ctr_1","Name":"/box","Image":"sha256:img","State":{"Status":"exited","Running":false,"ExitCode":137,"OOMKilled":true,"FinishedAt":"2026-12-21T10:00:00Z"},"Config":{"Tty":true,"Labels":{"`+sandboxLabelSandbox+`":"sbx_1"}}}`)
		case strings.HasSuffix(path, "/containers/ctr_1/logs"):
			_, _ = io.Copy(w, bytes.NewBufferString("Welcome to Ubuntu\nlast words\n"))
		case strings.HasSuffix(path, "/containers/ctr_1/start"):
			http.Error(w, `{"message":"cannot allocate memory"}`, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	r := testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: cli, projectID: "proj_1", poolID: "pool_1"})
	err = r.StartSandbox(context.Background(), "sbx_1", nil)
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	provider := document.Provider
	if provider.ID != "ctr_1" || provider.State != "exited" || provider.ExitCode == nil || *provider.ExitCode != 137 ||
		provider.OOMKilled == nil || !*provider.OOMKilled || provider.FinishedAt == nil || !strings.Contains(provider.LogTail, "last words") {
		t.Fatalf("provider = %+v", provider)
	}
	if document.Operation.Outcome != "failed" || document.Operation.Step != PhaseStartingContainer || !strings.Contains(document.Guest.Error, "it is") {
		t.Fatalf("operation = %+v, guest = %+v", document.Operation, document.Guest)
	}
}

// A create's source pull runs beside it, so what the pull publishes is no step
// of the create until the create waits for it.
func TestASourcePullBesideACreateIsNoStepOfIt(t *testing.T) {
	c := newOperationCore(t)
	create := func(id string, body func(context.Context, func()) error, pullErr error) error {
		published, publish := make(chan struct{}), make(chan struct{})
		ctx := WithSourcePull(context.Background(), func(ctx context.Context) (map[string]sourcecache.Delivery, error) {
			<-publish
			c.PublishSandboxProgress(ctx, SandboxProgressObservation{SandboxID: id, Phase: PhaseFetchingSource})
			close(published)
			return nil, pullErr
		})
		_, err := runOp(ctx, c, opRun[*Sandbox]{
			id: id, kind: opCreate, admission: admission{create: id}, trigger: TriggerReconcile,
			body: func(ctx context.Context) (*Sandbox, error) {
				return withSourcePull(ctx, func(ctx context.Context) (*Sandbox, error) {
					return nil, body(ctx, func() { close(publish); <-published })
				})
			},
		})
		return err
	}
	_ = create("sbx_1", func(ctx context.Context, pull func()) error {
		c.publishSandboxPhase(ctx, "sbx_1", PhaseCreatingContainer)
		pull()
		return errors.New("no space left")
	}, nil)
	if operation := wantSnapshots(t, c, "sbx_1", 1)[0].Operation; operation.Step != PhaseCreatingContainer {
		t.Fatalf("step = %q, want the one the create failed at", operation.Step)
	}
	_ = create("sbx_2", func(ctx context.Context, pull func()) error {
		c.publishSandboxPhase(ctx, "sbx_2", PhaseCreatingContainer)
		pull()
		return nil
	}, errors.New("the remote refused"))
	if operation := wantSnapshots(t, c, "sbx_2", 1)[0].Operation; operation.Step != PhaseFetchingSource {
		t.Fatalf("step = %q, want the pull that failed the create", operation.Step)
	}
}

// A removal whose request goes away while its driver hangs stalled: nobody
// knows how the removal ended.
func TestARemovalCutByItsRequestStalled(t *testing.T) {
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	f.driver.shutdownRefused.Store(true)
	f.driver.killHangs = hang
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	err := r.DeleteSandbox(ctx, "sbx_1")
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if !errors.Is(err, ErrStalled) || document.Operation.Kind != "removal" || document.Operation.Outcome != "stalled" || document.Operation.Step != stepRemoving {
		t.Fatalf("err = %v, operation = %+v", err, document.Operation)
	}
}

// What fails after the machine is gone is not its removal failing.
func TestARemovalThatFailsCleaningUpSaysSo(t *testing.T) {
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	r.audit = &fakeAuditPurger{err: errors.New("the proxy would not purge")}
	err := r.DeleteSandbox(context.Background(), "sbx_1")
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, err, document.ID)
	if document.Operation.Outcome != "failed" || document.Operation.Step != stepCleaningUp {
		t.Fatalf("operation = %+v", document.Operation)
	}
}

// A removal that cannot take the whole tree away keeps the record of its
// snapshot, so each retry names that one.
func TestARemovalThatKeepsFailingNamesOneSnapshot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes what the test makes unremovable")
	}
	ctx := context.Background()
	f := createdMachine(t, "sbx_1")
	r := f.runtime
	stuck := filepath.Join(r.sandboxRoot("sbx_1"), "aa-stuck")
	after := filepath.Join(r.sandboxRoot("sbx_1"), "zz-after")
	if err := os.MkdirAll(after, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stuck, "held"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	first := r.DeleteSandbox(ctx, "sbx_1")
	document := wantSnapshots(t, &r.sandboxCore, "sbx_1", 1)[0]
	wantNamed(t, first, document.ID)
	// What can be removed is, whatever sorts before it.
	if _, err := os.Stat(after); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an entry after the stuck one outlived the removal: %v", err)
	}
	// Sent, so the record alone remembers it.
	sending, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	r.SendDiagnostics(sending, slog.Default(), func(context.Context, sandboxdiagnostic.Document) error {
		stop()
		return nil
	})
	wantNamed(t, r.DeleteSandbox(ctx, "sbx_1"), document.ID)
	wantSnapshots(t, &r.sandboxCore, "sbx_1", 0)
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteSandbox(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if r.hostsSandbox("sbx_1") {
		t.Fatal("the tree outlived its removal")
	}
}
