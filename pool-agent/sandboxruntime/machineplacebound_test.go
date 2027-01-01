package sandboxruntime

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
)

// A start that places what a running machine boots on, which its earlier
// start did not finish, into a guest whose apply never answers, and never
// heartbeats as an agent from before the heartbeat does not, is cut short
// at the apply's fixed bound and fails, rather than holding the sandbox's power
// lock for as long as the guest stays silent: every sentinel and
// proxy-policy update, exec and status read of the box waits behind that
// lock (#2319). The log names the step while it runs and once it ends.
func TestAPlacementIntoAGuestThatNeverAnswersFailsTheStart(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	logged := captureLog(t)
	f := newMachineFixture(t, nil)
	r := f.runtime
	// The first start died after the machine was running, before its
	// placement was recorded, as an Archil control-plane timeout cut it.
	placedNotRecorded(t, f, "sbx_45")
	// An agent from before the heartbeat says nothing as it applies.
	endHang := hangApplyWithin(f, &placeApplyTimeout, 300*time.Millisecond)

	err := startWithin(t, r, "sbx_45", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "apply in place did not finish within 300ms") {
		t.Fatalf("start whose apply never answered = %v, want it cut short at the apply's bound", err)
	}
	log := logged.String()
	for _, want := range []string{
		`a step of a sandbox machine's placement is still running" sandboxId=sbx_45 step="apply in place"`,
		`a slow step of a sandbox machine's placement ended" sandboxId=sbx_45 step="apply in place"`,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	// The failed start stopped the machine, so the next places it again.
	endHang()
	if err := startWithin(t, r, "sbx_45", 10*time.Second); err != nil {
		t.Fatalf("the next start: %v", err)
	}
}

// A copy into a guest that never answers, as the same resumed placement
// makes, is cut short at the step's bound, shorter than the apply's, and
// fails the start.
func TestACopyIntoAGuestThatNeverAnswersFailsTheStart(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	f := newMachineFixture(t, nil)
	r := f.runtime
	placedNotRecorded(t, f, "sbx_46")
	f.driver.copyHangs.Store(true)
	// With no placement recorded, the start stops the agent placed before
	// right before it copies the bootstrap.
	restoreBound := shortenStepAfter(f, 200*time.Millisecond, func(argv []string) bool {
		return slices.Equal(argv, stopAgentCommand)
	})
	err := startWithin(t, r, "sbx_46", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "copy the bootstrap did not finish within 200ms") {
		t.Fatalf("start whose copy never answered = %v, want it cut short at the step's bound", err)
	}
	f.driver.copyHangs.Store(false)
	restoreBound()
	if err := startWithin(t, r, "sbx_46", 10*time.Second); err != nil {
		t.Fatalf("the next start: %v", err)
	}
}

// startWithin starts sandboxID, failing the test if the start still runs
// after limit: well past any bound a test sets.
func startWithin(t *testing.T, r *MachineSandboxRuntime, sandboxID string, limit time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- r.StartSandbox(ctx, sandboxID, nil) }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("a start of %s still holds the power lock after %s: nothing bounds its placement's guest calls", sandboxID, limit)
		return nil
	}
}

func shortenPlaceBounds(t *testing.T, step, apply time.Duration) {
	t.Helper()
	previousStep, previousApply, previousSilence := placeStepTimeout, placeApplyTimeout, placeApplySilence
	previousLog, previousCheck, previousCeiling := placeStepLogEvery, placeStepCheckEvery, placeApplyCeiling
	placeStepTimeout, placeApplyTimeout = step, apply
	placeStepLogEvery, placeStepCheckEvery = 100*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		placeStepTimeout, placeApplyTimeout, placeApplySilence = previousStep, previousApply, previousSilence
		placeStepLogEvery, placeStepCheckEvery, placeApplyCeiling = previousLog, previousCheck, previousCeiling
	})
}

// shortenStepAfter sets placeStepTimeout to bound when the guest call that
// last matches is made. A step reads its bound before it calls the guest, so
// the matched call's own step keeps the long bound and the steps after it get
// the short one. Match the call of the step right before the one the test
// makes hang: no step that does real work then runs under the short bound,
// which a loaded host can exceed. The returned function puts the bound back,
// for the placements the test expects to succeed afterwards.
func shortenStepAfter(f *machineFixture, bound time.Duration, last func(argv []string) bool) (restore func()) {
	previous := placeStepTimeout
	called := func(argv []string) {
		if last(argv) {
			placeStepTimeout = bound
		}
	}
	f.driver.onGuestCall.Store(&called)
	return func() {
		f.driver.onGuestCall.Store(nil)
		placeStepTimeout = previous
	}
}

// hangApplyWithin makes every apply in place hang, and sets bound, which is
// placeApplyTimeout or placeApplySilence, to limit. Call it after the
// placements the test expects to succeed: their applies do real work, which
// takes longer than a short limit on a loaded host. The returned function
// ends the hang and puts bound back, for the start the test expects to
// succeed afterwards.
func hangApplyWithin(f *machineFixture, bound *time.Duration, limit time.Duration) (end func()) {
	previous := *bound
	*bound = limit
	f.driver.applyHangs.Store(true)
	return func() {
		f.driver.applyHangs.Store(false)
		*bound = previous
	}
}

func shortenApplySilence(t *testing.T, d time.Duration) {
	t.Helper()
	// shortenPlaceBounds, called first, puts it back.
	placeApplySilence = d
}

// placedNotRecorded leaves sandboxID's machine running with what it boots
// on placed but not recorded, as a start the Archil control plane cut
// short after the machine ran does: the next start places it again, in
// place.
func placedNotRecorded(t *testing.T, f *machineFixture, sandboxID string) {
	t.Helper()
	if _, err := f.runtime.CreateSandbox(context.Background(), machineCreate(sandboxID)); err != nil {
		t.Fatal(err)
	}
	f.agents.stop(strings.ReplaceAll(sandboxID, "_", "-"))
	if err := os.Remove(f.runtime.placedRecordPath(sandboxID)); err != nil {
		t.Fatal(err)
	}
	f.runtime.observe(sandboxID, StatusRunning)
}

// An apply that has written the agent's heartbeat and then writes nothing,
// as a guest that stops answering mid-apply does, is cut once its silence
// reaches placeApplySilence, and the log names what it last said.
func TestAnApplyWhoseHeartbeatStopsFailsTheStart(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	logged := captureLog(t)
	f := newMachineFixture(t, nil)
	placedNotRecorded(t, f, "sbx_47")
	shortenApplySilence(t, 300*time.Millisecond)
	script := `echo "` + agentlayer.ApplyHeartbeat + ` every 30s"; echo "` + agentlayer.ApplyHeartbeat + `: systemctl start discobox-wire-in-place.service, applying for 30s"; exec sleep 60`
	f.driver.applyFirst.Store(&script)

	err := startWithin(t, f.runtime, "sbx_47", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "apply in place wrote nothing for 300ms after its heartbeat") || !strings.Contains(err.Error(), "systemctl start discobox-wire-in-place.service") {
		t.Fatalf("start whose apply's heartbeat stopped = %v, want it cut for its silence, naming what it last said", err)
	}
	if log := logged.String(); !strings.Contains(log, `lastSaid="`+agentlayer.ApplyHeartbeat+`: systemctl start discobox-wire-in-place.service`) {
		t.Fatalf("the log does not say what the apply last said:\n%s", log)
	}
}

// An apply that goes on heartbeating is not cut for running long, past the
// bound an apply without one gets: a move of a box's data onto its volume
// runs until placeApplyCeiling, or the start's own budget where it has one.
func TestAnApplyThatKeepsItsHeartbeatRunsPastTheFixedBound(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	f := newMachineFixture(t, nil)
	placedNotRecorded(t, f, "sbx_48")
	// The fixed bound leaves the guest two seconds to start the apply and
	// relay its first heartbeat, however loaded the host; the apply then
	// heartbeats for a second past it. It is set after the create, whose
	// apply does not heartbeat.
	placeApplyTimeout = 2 * time.Second
	shortenApplySilence(t, time.Second)
	script := `i=0; while [ "$i" -lt 30 ]; do echo "` + agentlayer.ApplyHeartbeat + `: moving, applying for ${i}s"; i=$((i + 1)); sleep 0.1; done`
	f.driver.applyFirst.Store(&script)

	if err := startWithin(t, f.runtime, "sbx_48", 20*time.Second); err != nil {
		t.Fatalf("start whose apply heartbeat for 3s against a 2s bound: %v", err)
	}
}

// A box can write the heartbeat itself, its binaries being its own: an apply
// that heartbeats for ever is still cut at placeApplyCeiling, so no box
// holds its own power lock, and its credentials with it, for as long as it
// likes.
func TestAnApplyThatHeartbeatsForeverIsCutAtTheCeiling(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	f := newMachineFixture(t, nil)
	heartbeatingAgent(t, f)
	placedNotRecorded(t, f, "sbx_50")
	// Set after the create, whose apply is not the one to cut.
	shortenApplySilence(t, time.Second)
	placeApplyCeiling = 1500 * time.Millisecond
	script := `while :; do echo "` + agentlayer.ApplyHeartbeat + `"; sleep 0.05; done`
	f.driver.applyFirst.Store(&script)

	err := startWithin(t, f.runtime, "sbx_50", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "apply in place did not finish within 1.5s, heartbeat or not") {
		t.Fatalf("start whose apply heartbeat for ever = %v, want it cut at the ceiling", err)
	}
}

// The ordinary start from stopped is bounded the same way: a box whose
// placement moved while it was stopped, as a create's restart into moved
// bundles starts it, places in place on boot, and an apply that never
// answers fails that start too (#2319's second case, which held its lock
// for 50 minutes under a create, which has no call budget).
func TestAStartFromStoppedWhoseApplyNeverAnswersFails(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := context.Background()
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_49")); err != nil {
		t.Fatal(err)
	}
	if err := r.StopSandbox(ctx, "sbx_49", nil); err != nil {
		t.Fatal(err)
	}
	// What it boots on moved while it was stopped.
	if err := os.Remove(r.placedRecordPath("sbx_49")); err != nil {
		t.Fatal(err)
	}
	endHang := hangApplyWithin(f, &placeApplyTimeout, 300*time.Millisecond)

	err := startWithin(t, r, "sbx_49", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "apply in place did not finish within 300ms") {
		t.Fatalf("start from stopped whose apply never answered = %v, want it cut short at the apply's bound", err)
	}
	endHang()
	if err := startWithin(t, r, "sbx_49", 10*time.Second); err != nil {
		t.Fatalf("the next start: %v", err)
	}
}

// An imported tree is as large as the box it came from, so its copy is
// judged by the bytes the guest takes: a guest that takes none is cut once
// placeApplySilence passes, however short the step's own bound, and the
// staged tree stays for the next create.
func TestACopyOfAnImportedTreeTheGuestStopsTakingFailsTheCreate(t *testing.T) {
	requirePOSIXHost(t)
	shortenPlaceBounds(t, time.Minute, time.Minute)
	shortenApplySilence(t, 300*time.Millisecond)
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := context.Background()
	const sandboxID = "sbx_importhang"
	if err := r.ImportTree(ctx, sandboxID, importedBox(t)); err != nil {
		t.Fatal(err)
	}
	f.driver.copyToRootHangs.Store(true)

	done := make(chan error, 1)
	go func() {
		_, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "copy the imported tree moved nothing for 300ms") {
			t.Fatalf("create whose imported tree's copy stalled = %v, want it cut for moving nothing", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a create whose imported tree's copy stalled still holds the power lock after 10s")
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || !staged {
		t.Fatalf("staged after a cut copy = %v, %v; want it kept", staged, err)
	}
	f.driver.copyToRootHangs.Store(false)
	// The next create's copy is a real one.
	shortenApplySilence(t, time.Minute)
	if _, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID)); err != nil {
		t.Fatalf("the next create: %v", err)
	}
}

// An apply of an agent that heartbeats, whose exec never relays a byte, as
// a guest that stopped answering does, is judged from its start: it is cut
// once placeApplySilence passes, not at the fixed bound an agent from before
// the heartbeat gets, which a start from stopped can run out its whole
// budget before (#2319's review).
func TestAnApplyOfAHeartbeatingAgentThatSaysNothingIsCutForItsSilence(t *testing.T) {
	shortenPlaceBounds(t, time.Minute, time.Minute)
	f := newMachineFixture(t, nil)
	heartbeatingAgent(t, f)
	placedNotRecorded(t, f, "sbx_51")
	endHang := hangApplyWithin(f, &placeApplySilence, 300*time.Millisecond)

	err := startWithin(t, f.runtime, "sbx_51", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "apply in place wrote nothing for 300ms, not even its agent's heartbeat") {
		t.Fatalf("start whose heartbeating agent's apply said nothing = %v, want it cut for its silence", err)
	}
	endHang()
	if err := startWithin(t, f.runtime, "sbx_51", 10*time.Second); err != nil {
		t.Fatalf("the next start: %v", err)
	}
}

// heartbeatingAgent has f's sandboxes made from here on placed an agent that
// writes the heartbeat (agentlayer.Heartbeats).
func heartbeatingAgent(t *testing.T, f *machineFixture) {
	t.Helper()
	f.runtime.agentLayers = &fakeAgentLayers{digest: "sha256:" + strings.Repeat("d", 64), layer: gzippedAgentLayer(t, "agent-v1 "+agentlayer.ApplyHeartbeat)}
}
