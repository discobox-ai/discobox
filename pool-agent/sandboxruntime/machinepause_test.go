package sandboxruntime

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
)

// firstStateBatch is what the state channel publishes at its first poll, a
// complete sync, with the runtime as it finds it now.
func firstStateBatch(t *testing.T, r *MachineSandboxRuntime) SandboxStateBatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	batches := make(chan SandboxStateBatch, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchSandboxStates(ctx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			select {
			case batches <- batch:
			default:
			}
			cancel()
			return nil
		})
	}()
	<-done
	select {
	case batch := <-batches:
		return batch
	default:
		t.Fatal("the state channel published nothing")
		return SandboxStateBatch{}
	}
}

// waitForNoResume waits out the state poll's background resume of sandboxID.
func waitForNoResume(t *testing.T, r *MachineSandboxRuntime, sandboxID string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		if _, resuming := r.resuming.Load(sandboxID); !resuming {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the state poll's resume did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// reportedState is the state batch reports for sandboxID, or "" for none.
func reportedState(batch SandboxStateBatch, sandboxID string) string {
	for _, observation := range batch.States {
		if observation.SandboxID == sandboxID {
			return observation.State
		}
	}
	return ""
}

// The issue's done-when (#1523): a machine its provider paused (Archil at a
// sandbox's session limit, here the fake driver's hook) or stopped, with no
// call from discobox, is reported as it is on the state channel, as a pause
// (`suspended`) or stopped; reading it wakes nothing; and the next use
// resumes the paused one as it was, booting nothing, and thaws it.
func TestMachinePausedByItsProviderIsReportedAndResumedByUse(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_p")); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-p")
	if err != nil {
		t.Fatal(err)
	}
	agent := f.agents.get(t, "sbx_p")
	deliveries := len(agent.revisions())
	f.driver.takeEvents("sbx-p")
	if got := reportedState(firstStateBatch(t, r), "sbx_p"); got != StateRunning {
		t.Fatalf("state channel before the pause = %q, want running", got)
	}

	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if sb, err := r.GetSandbox(ctx, "sbx_p"); err != nil || sb.Status != StatusPaused {
		t.Fatalf("paused sandbox = %+v, %v; want paused", sb, err)
	}
	if state, err := f.owner.State(ctx, inst); err != nil || state != machine.StatePaused {
		t.Fatalf("machine after the pool read it = %q, %v; want it still paused", state, err)
	}

	// The next use resumes it: the same guest and agent, no boot.
	if err := r.EnsureSandboxRunning(ctx, "sbx_p"); err != nil {
		t.Fatal(err)
	}
	if state, err := f.owner.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("machine after use = %q, %v; want running", state, err)
	}
	if events := f.driver.takeEvents("sbx-p"); !slices.Equal(events, []string{"resume"}) {
		t.Fatalf("what the use did to the machine = %v, want a resume alone", events)
	}
	if f.agents.get(t, "sbx_p") != agent {
		t.Fatal("the resumed machine's agent was started again, want the one it was paused with")
	}
	// Its document delivered again, and its agent not told it resumed: a
	// wake due across a provider's pause is still owed.
	if got := len(agent.revisions()); got != deliveries+1 {
		t.Fatalf("runtime-config deliveries after the resume = %d, want %d", got, deliveries+1)
	}
	if confirms, resumes := agent.autostopCalls(); confirms != 0 || resumes != 0 {
		t.Fatalf("the resume from a provider's pause made %d autostop confirms and %d resumed calls, want none", confirms, resumes)
	}
	if _, err := sandboxAgentHealth(ctx, mustDialer(t, r, "sbx_p")); err != nil {
		t.Fatalf("reach the resumed sandbox: %v", err)
	}

	// Paused again, the state channel reports the pause it finds; its poll
	// then resumes it in the background, which is waited out.
	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if got := reportedState(firstStateBatch(t, r), "sbx_p"); got != StateSuspended {
		t.Fatalf("state channel after the provider's pause = %q, want suspended", got)
	}
	waitForNoResume(t, r, "sbx_p")

	// Stopped behind the pool's back, it is reported stopped.
	if err := (&engine.Engine{Driver: f.owner, Pool: machineTestPool}).Stop(ctx, inst, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := reportedState(firstStateBatch(t, r), "sbx_p"); got != StateStopped {
		t.Fatalf("state channel after the provider's stop = %q, want stopped", got)
	}
}

// An explicit start resumes a paused machine as use does, and a stop stops
// it, the engine resuming it first so its guest shuts down in order.
func TestMachinePausedByItsProviderStartsAndStops(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_q")); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-q")
	if err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents("sbx-q")

	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, "sbx_q", nil); err != nil {
		t.Fatal(err)
	}
	if sb, err := r.GetSandbox(ctx, "sbx_q"); err != nil || sb.Status != StatusRunning {
		t.Fatalf("started sandbox = %+v, %v; want running", sb, err)
	}
	if events := f.driver.takeEvents("sbx-q"); !slices.Equal(events, []string{"resume"}) {
		t.Fatalf("what the start did to the machine = %v, want a resume alone", events)
	}

	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if err := r.StopSandbox(ctx, "sbx_q", nil); err != nil {
		t.Fatal(err)
	}
	if sb, err := r.GetSandbox(ctx, "sbx_q"); err != nil || sb.Status != StatusStopped {
		t.Fatalf("stopped sandbox = %+v, %v; want stopped", sb, err)
	}
	if state, err := f.owner.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Fatalf("machine after the stop = %q, %v; want stopped", state, err)
	}
}

// A paused machine whose placement moved while it was paused (here, its
// record of it lost) is resumed, then placed as a running machine is: applied
// in place, its agent restarted onto what it boots on now, and the machine
// not restarted (ADR 26-11-23-458).
func TestMachinePausedWithAMovedPlacementIsPlacedInPlace(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_s")); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-s")
	if err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents("sbx-s")
	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.placedRecordPath("sbx_s")); err != nil {
		t.Fatal(err)
	}
	if err := r.EnsureSandboxRunning(ctx, "sbx_s"); err != nil {
		t.Fatal(err)
	}
	if got, want := f.driver.takeEvents("sbx-s"), []string{"resume", "stop agent", "apply in place"}; !slices.Equal(got, want) {
		t.Fatalf("what the use did to the machine = %v, want %v: a resume, then its placement applied in place", got, want)
	}
	if _, ok, err := r.readPlaced("sbx_s"); err != nil || !ok {
		t.Fatalf("placement record = %v, %v; want it written again", ok, err)
	}
	if _, err := sandboxAgentHealth(ctx, mustDialer(t, r, "sbx_s")); err != nil {
		t.Fatalf("reach the restarted sandbox: %v", err)
	}
}

// A machine its provider paused since the last poll still reads as running to
// the runtime, so a request is answered from that (answersRunning) and dials
// it; the dial that fails is what finds it, and the next use resumes it
// rather than answering running again.
func TestMachinePausedSinceThePollIsResumedAfterADialFails(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_t")); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-t")
	if err != nil {
		t.Fatal(err)
	}
	f.driver.takeEvents("sbx-t")
	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	if !r.answersRunning(ctx, "sbx_t") {
		t.Fatal("a sandbox paused since the runtime last looked is not answered running from what it saw; the case this tests is gone")
	}
	// A paused machine answers nothing at its URL: here, a closed port.
	closed, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := closed.Addr().String()
	_ = closed.Close()
	cache := &machineEndpointCache{}
	cache.endpoint.Store(&machine.Endpoint{URL: "http://" + address})
	r.endpoints.Store("sbx_t", cache)
	dial := mustDialer(t, r, "sbx_t")
	if _, err := sandboxAgentHealth(ctx, dial); err == nil {
		t.Fatal("a dial to a paused machine's closed URL answered")
	}
	if r.answersRunning(ctx, "sbx_t") {
		t.Fatal("a sandbox whose dial failed is still answered running from what was seen")
	}
	if err := r.EnsureSandboxRunning(ctx, "sbx_t"); err != nil {
		t.Fatal(err)
	}
	if events := f.driver.takeEvents("sbx-t"); !slices.Equal(events, []string{"resume"}) {
		t.Fatalf("what the use did to the machine = %v, want a resume alone", events)
	}
	if _, err := sandboxAgentHealth(ctx, mustDialer(t, r, "sbx_t")); err != nil {
		t.Fatalf("reach the resumed sandbox: %v", err)
	}
}

// The state poll publishes the pause it finds before it resumes the machine:
// a resume publishes its own states, reported later, and the control plane
// drops a report older than one it holds, so a pause published after them
// would never be seen (as on a live boxd pool, where the server went from
// running to starting and never showed the pause).
func TestThePollReportsAPauseBeforeItResumesIt(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_u")); err != nil {
		t.Fatal(err)
	}
	inst, err := f.owner.Instance(ctx, "sbx-u")
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Pause(ctx, f.owner, inst); err != nil {
		t.Fatal(err)
	}
	type report struct {
		at    time.Time
		state string
	}
	var (
		mu      sync.Mutex
		reports []report
	)
	watchCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			// A publish is a call to the control plane, which takes time:
			// the batch that carries the pause is slowed, so a resume begun
			// before it is out would publish first.
			for _, o := range batch.States {
				if o.SandboxID == "sbx_u" && o.State == StateSuspended {
					time.Sleep(time.Second)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for _, o := range batch.States {
				if o.SandboxID == "sbx_u" {
					reports = append(reports, report{at: batch.ReportedAt, state: o.State})
					if o.State == StateRunning && len(reports) > 1 {
						cancel()
					}
				}
			}
			return nil
		})
	}()
	<-done
	waitForNoResume(t, r, "sbx_u")
	mu.Lock()
	defer mu.Unlock()
	pause := -1
	for i, rep := range reports {
		if rep.state == StateSuspended {
			pause = i
			break
		}
	}
	if pause < 0 {
		t.Fatalf("reports %v: the pause was never published", reports)
	}
	for _, rep := range reports[:pause] {
		if rep.at.After(reports[pause].at) {
			t.Fatalf("reports %v: a report newer than the pause went out before it, so the control plane would drop the pause", reports)
		}
	}
	if last := reports[len(reports)-1].state; last != StateRunning {
		t.Fatalf("reports %v: want the poll's resume to end running", reports)
	}
}

// A complete sync still says a sandbox the pool no longer holds is gone while
// another of its machines cannot be read: one unreadable machine is no reason
// to withhold every other sandbox's state, and a sync that never comes leaves
// the control plane reading the gone one as running for ever, while the
// pool answers its power-down "sandbox not found".
func TestAnUnreadableMachineDoesNotWithholdTheCompleteSync(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	for _, id := range []string{"sbx_v", "sbx_w"} {
		if _, err := r.CreateSandbox(ctx, machineCreate(id)); err != nil {
			t.Fatal(err)
		}
	}
	// sbx_w's machine goes behind the pool's back: the pool holds its tree
	// and no machine, so it answers not-found for it.
	inst, err := f.owner.Instance(ctx, "sbx-w")
	if err != nil {
		t.Fatal(err)
	}
	if err := (&engine.Engine{Driver: f.owner, Pool: machineTestPool}).Remove(ctx, inst, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PowerDownSandbox(ctx, "sbx_w", PowerDownIdle); !errors.Is(err, ErrNotFound) {
		t.Fatalf("power-down of the gone sandbox = %v, want not found", err)
	}
	// sbx_v's machine cannot be read, and the agent has seen no state of it
	// since it started (as after an agent restart).
	f.driver.stateUnknown.Store(true)
	r.observed.Delete("sbx_v")

	// Two polls: the first, and one more at the interval.
	watchCtx, cancel := context.WithTimeout(ctx, machineStatePollInterval+5*time.Second)
	defer cancel()
	var complete []SandboxStateBatch
	r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
		if batch.Complete {
			complete = append(complete, batch)
			cancel()
		}
		return nil
	})
	if len(complete) == 0 {
		t.Fatal("no complete sync was published while one machine could not be read, so the gone sandbox is never reported gone")
	}
	if state := reportedState(complete[0], "sbx_w"); state != "" {
		t.Fatalf("the complete sync reports the gone sandbox as %q, want it omitted", state)
	}
	// The unreadable one is held, so the sync names it unread rather than
	// leaving it out, which the control plane would read as gone.
	if state := reportedState(complete[0], "sbx_v"); state != "" {
		t.Fatalf("the complete sync reports the unreadable sandbox as %q, want no state", state)
	}
	if !slices.Equal(complete[0].Unread, []string{"sbx_v"}) {
		t.Fatalf("the complete sync's unread = %v, want [sbx_v]", complete[0].Unread)
	}
}

// A machine that stops reading is not reported stopped by the deltas that
// follow, and is not restated when it reads again as it was: a delta says
// nothing of a sandbox whose state it could not read (ADR 26-12-05-569 §3).
func TestAnUnreadableMachineIsNotReportedStoppedByADelta(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_v")); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, r, "sbx_v", StatusRunning, "created")

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	batches := make(chan SandboxStateBatch, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			batches <- batch
			return nil
		})
	}()
	select {
	case first := <-batches:
		if !first.Complete || reportedState(first, "sbx_v") != StateRunning {
			t.Fatalf("first batch = %+v, want a complete sync with sbx_v running", first)
		}
	case <-time.After(time.Minute):
		t.Fatal("no first batch")
	}

	// A poll with the machine unread and no state seen since the agent
	// started, then a poll with it read again, running as it was. No
	// complete sync falls in either: the sync interval is longer.
	f.driver.stateUnknown.Store(true)
	r.observed.Delete("sbx_v")
	time.Sleep(machineStatePollInterval + 2*time.Second)
	f.driver.stateUnknown.Store(false)
	time.Sleep(machineStatePollInterval)
	cancel()
	<-done
	close(batches)
	for batch := range batches {
		if state := reportedState(batch, "sbx_v"); state != "" {
			t.Fatalf("a batch after the machine went unread reports it %q (complete %v), want nothing said of it", state, batch.Complete)
		}
	}
}

// A machine whose driver does not answer for its state does not hold up the
// others: the state poll and ListSandboxes still report them promptly, and
// the slow one keeps the state last seen of it.
func TestASlowStateReadDoesNotDelayTheOtherMachines(t *testing.T) {
	saved := machineListReadTimeout
	machineListReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { machineListReadTimeout = saved })
	const prompt = 5 * time.Second

	f := newMachineFixture(t, nil)
	r := f.runtime
	for _, id := range []string{"sbx_a", "sbx_b"} {
		if _, err := r.CreateSandbox(context.Background(), machineCreate(id)); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, r, id, StatusRunning, "created")
	}
	f.driver.stateHangsFor.Store("sbx-a", true)

	t.Run("ListSandboxes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type result struct {
			sandboxes []*Sandbox
			err       error
		}
		listed := make(chan result, 1)
		go func() {
			sandboxes, err := r.ListSandboxes(ctx)
			listed <- result{sandboxes, err}
		}()
		select {
		case got := <-listed:
			if got.err != nil {
				t.Fatal(got.err)
			}
			states := map[string]Status{}
			for _, sb := range got.sandboxes {
				states[sb.SandboxID] = sb.Status
			}
			if len(states) != 2 || states["sbx_a"] != StatusRunning || states["sbx_b"] != StatusRunning {
				t.Fatalf("listed %v, want sbx_a and sbx_b running", states)
			}
		case <-time.After(prompt):
			cancel()
			<-listed
			t.Fatalf("ListSandboxes had not answered after %s while one machine's state read hung", prompt)
		}
	})

	t.Run("WatchSandboxStates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		batches := make(chan SandboxStateBatch, 16)
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.WatchSandboxStates(ctx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
				select {
				case batches <- batch:
				default:
				}
				return nil
			})
		}()
		defer func() {
			cancel()
			<-done
		}()
		select {
		case batch := <-batches:
			if state := reportedState(batch, "sbx_b"); state != StateRunning {
				t.Fatalf("the first batch reports sbx_b as %q, want %q", state, StateRunning)
			}
		case <-time.After(prompt):
			t.Fatalf("no state batch was published within %s while one machine's state read hung", prompt)
		}
	})
}

// Several machines whose driver does not answer are waited on together, not
// one after another, up to machineListReads at once. Each keeps the state last
// seen of it. One never seen is named unread by the state channel, and fails
// ListSandboxes.
func TestSlowStateReadsDoNotAddUp(t *testing.T) {
	savedTimeout, savedReads := machineListReadTimeout, machineListReads
	machineListReadTimeout = time.Second
	t.Cleanup(func() { machineListReadTimeout, machineListReads = savedTimeout, savedReads })

	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := context.Background()
	slow := []string{"sbx_a", "sbx_b", "sbx_c", "sbx_d", "sbx_e", "sbx_f"}
	all := append(slices.Clone(slow), "sbx_g")
	for _, id := range all {
		if _, err := r.CreateSandbox(ctx, machineCreate(id)); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, r, id, StatusRunning, "created")
	}
	for _, id := range slow {
		name, err := machineName(id)
		if err != nil {
			t.Fatal(err)
		}
		f.driver.stateHangsFor.Store(name, true)
	}
	// One after another the six reads take six seconds.
	const prompt = 4 * time.Second
	list := func(t *testing.T) ([]*Sandbox, error) {
		t.Helper()
		f.driver.hungReadsPeak.Store(0)
		started := time.Now()
		sandboxes, err := r.ListSandboxes(ctx)
		if took := time.Since(started); took > prompt {
			t.Errorf("ListSandboxes took %s with %d machines not answering, want under %s", took, len(slow), prompt)
		}
		return sandboxes, err
	}
	requireAllRunning := func(t *testing.T, sandboxes []*Sandbox) {
		t.Helper()
		var ids []string
		for _, sb := range sandboxes {
			ids = append(ids, sb.SandboxID)
			if sb.Status != StatusRunning {
				t.Errorf("%s is listed %s, want the running last seen", sb.SandboxID, sb.Status)
			}
		}
		slices.Sort(ids)
		if !slices.Equal(ids, all) {
			t.Errorf("listed %v, want %v", ids, all)
		}
	}

	t.Run("together", func(t *testing.T) {
		sandboxes, err := list(t)
		if err != nil {
			t.Fatal(err)
		}
		requireAllRunning(t, sandboxes)
		if peak := int(f.driver.hungReadsPeak.Load()); peak != len(slow) {
			t.Errorf("%d reads waited at once, want all %d", peak, len(slow))
		}
	})

	t.Run("no more than the cap at once", func(t *testing.T) {
		machineListReads = 3
		defer func() { machineListReads = savedReads }()
		sandboxes, err := list(t)
		if err != nil {
			t.Fatal(err)
		}
		requireAllRunning(t, sandboxes)
		if peak := int(f.driver.hungReadsPeak.Load()); peak != machineListReads {
			t.Errorf("%d reads waited at once, want the cap, %d", peak, machineListReads)
		}
	})

	t.Run("never seen", func(t *testing.T) {
		// As after an agent restart.
		r.observed.Delete("sbx_c")
		if sandboxes, err := list(t); err == nil || !strings.Contains(err.Error(), "sbx_c") {
			t.Errorf("ListSandboxes = %d sandboxes, %v; want an error naming sbx_c", len(sandboxes), err)
		}
		watchCtx, cancel := context.WithTimeout(ctx, prompt)
		defer cancel()
		var first *SandboxStateBatch
		r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			if first == nil {
				first = &batch
			}
			cancel()
			return nil
		})
		if first == nil {
			t.Fatalf("no state batch was published within %s", prompt)
		}
		if !first.Complete || !slices.Equal(first.Unread, []string{"sbx_c"}) {
			t.Errorf("first batch complete %v, unread %v; want a complete sync with [sbx_c] unread", first.Complete, first.Unread)
		}
		for _, id := range all {
			want := StateRunning
			if id == "sbx_c" {
				want = ""
			}
			if state := reportedState(*first, id); state != want {
				t.Errorf("the first batch reports %s as %q, want %q", id, state, want)
			}
		}
	})
}

// A state the driver gives once the read's context has ended is not recorded:
// disco-vm's fake driver answers a canceled read stopped, and a machine that
// runs would be reported so at the next read its driver does not answer.
func TestACanceledStateReadIsNotTheStateLastSeen(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := context.Background()
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_a")); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, r, "sbx_a", StatusRunning, "created")
	inst, err := r.instance(ctx, "sbx_a")
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := r.readMachineRecord("sbx_a")
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if state := r.engine.State(canceled, inst); state != engine.Stopped {
		t.Fatalf("the fake driver answers a canceled read %q, want the stopped this test is about", state)
	}
	if status, read, err := r.status(canceled, "sbx_a", inst, record); err != nil || status != StatusRunning || read {
		t.Errorf("status of a canceled read = %q, read %t, %v; want the running last seen, not read", status, read, err)
	}
	f.driver.stateUnknown.Store(true)
	requireStatus(t, r, "sbx_a", StatusRunning, "after a canceled read")
}

// A driver that never answers the list of the pool's machines fails
// ListSandboxes within the pool's own limit, and does not stop the state
// poll: a later poll reports the sandboxes once the driver answers.
func TestAListTheDriverNeverAnswersIsGivenUp(t *testing.T) {
	shortenMachineLists(t)
	const prompt = 5 * time.Second

	f := newMachineFixture(t, nil)
	r := f.runtime
	if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_v")); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, r, "sbx_v", StatusRunning, "created")

	t.Run("ListSandboxes", func(t *testing.T) {
		f.driver.listHangs.Store(true)
		defer f.driver.listHangs.Store(false)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		listed := make(chan error, 1)
		go func() {
			_, err := r.ListSandboxes(ctx)
			listed <- err
		}()
		select {
		case err := <-listed:
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not list the pool's machines within") {
				t.Fatalf("ListSandboxes = %v, want its deadline exceeded, and saying so", err)
			}
		case <-time.After(prompt):
			cancel()
			<-listed
			t.Fatalf("ListSandboxes had not given up after %s on a list the driver never answers", prompt)
		}
	})

	t.Run("WatchSandboxStates", func(t *testing.T) {
		f.driver.listHangs.Store(true)
		defer f.driver.listHangs.Store(false)
		givenUp := f.driver.listsGivenUp.Load()
		batches := watchStates(t, r, slog.Default())
		waitForLists(t, &f.driver.listsGivenUp, givenUp+1)
		select {
		case batch := <-batches:
			t.Fatalf("published %+v while the driver had not listed the pool", batch)
		default:
		}
		f.driver.listHangs.Store(false)
		select {
		case batch := <-batches:
			if state := reportedState(batch, "sbx_v"); !batch.Complete || state != StateRunning {
				t.Fatalf("the first batch = %+v, want a complete sync with sbx_v running", batch)
			}
		case <-time.After(prompt):
			t.Fatalf("no state batch was published within %s of the driver answering again", prompt)
		}
	})
}

// A list that times out is a failed list, not an empty one: ListSandboxes
// gives no list, and the state poll, which has reported the sandboxes,
// reports none of them gone or stopped, neither while the lists time out nor
// once the driver answers. It logs why each poll published nothing.
func TestAListThatTimesOutReportsNoSandboxGone(t *testing.T) {
	shortenMachineLists(t)

	f := newMachineFixture(t, nil)
	r := f.runtime
	all := []string{"sbx_v", "sbx_w"}
	for _, id := range all {
		if _, err := r.CreateSandbox(context.Background(), machineCreate(id)); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, r, id, StatusRunning, "created")
	}

	var log lockedBuffer
	batches := watchStates(t, r, slog.New(slog.NewTextHandler(&log, nil)))
	select {
	case batch := <-batches:
		for _, id := range all {
			if state := reportedState(batch, id); !batch.Complete || state != StateRunning {
				t.Fatalf("the first batch = %+v, want a complete sync with %s running", batch, id)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no first state batch was published")
	}

	f.driver.listHangs.Store(true)
	waitForLists(t, &f.driver.listsGivenUp, f.driver.listsGivenUp.Load()+2)
	if sandboxes, err := r.ListSandboxes(context.Background()); err == nil || sandboxes != nil {
		t.Errorf("ListSandboxes = %v, %v; want no list and an error", sandboxes, err)
	}
	f.driver.listHangs.Store(false)
	// The second answered list begins after the first one's batch is out.
	waitForLists(t, &f.driver.listsAnswered, f.driver.listsAnswered.Load()+2)

	// Nothing changed, so there is nothing to report.
	select {
	case batch := <-batches:
		t.Errorf("published %+v around lists that timed out, want nothing", batch)
	default:
	}
	if got := log.String(); !strings.Contains(got, "did not list the pool's machines within") {
		t.Errorf("the log does not say why the pool was not reported:\n%s", got)
	}
}

// A list that takes longer than a caller with a deadline can wait, as the
// resource report's does, fails that caller at half of its time. The state
// poll has no deadline, so the same list still reports the pool's boxes.
func TestASlowListFailsTheReportButNotTheStatePoll(t *testing.T) {
	shortenMachineLists(t)
	machineListTimeout = 10 * time.Second

	f := newMachineFixture(t, nil)
	r := f.runtime
	if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_v")); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, r, "sbx_v", StatusRunning, "created")
	f.driver.listTakes.Store(int64(2 * time.Second))

	report, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if sandboxes, err := r.ListSandboxes(report); err == nil || sandboxes != nil {
		t.Errorf("ListSandboxes with two seconds left = %v, %v; want no list and an error", sandboxes, err)
	}
	if report.Err() != nil {
		t.Error("the list used all of its caller's time, want half of it left")
	}

	select {
	case batch := <-watchStates(t, r, slog.Default()):
		if state := reportedState(batch, "sbx_v"); !batch.Complete || state != StateRunning {
			t.Errorf("the first batch = %+v, want a complete sync with sbx_v running", batch)
		}
	case <-time.After(8 * time.Second):
		t.Error("the state poll published nothing from a list that took two seconds")
	}
}

// shortenMachineLists has the state poll look, and give up on a list,
// sooner, for the test.
func shortenMachineLists(t *testing.T) {
	t.Helper()
	timeout, interval := machineListTimeout, machineStatePollInterval
	machineListTimeout, machineStatePollInterval = 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { machineListTimeout, machineStatePollInterval = timeout, interval })
}

// watchStates runs the state channel until the test ends, and gives the
// batches it publishes.
func watchStates(t *testing.T, r *MachineSandboxRuntime, logger *slog.Logger) <-chan SandboxStateBatch {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	batches := make(chan SandboxStateBatch, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.WatchSandboxStates(ctx, logger, func(_ context.Context, batch SandboxStateBatch) error {
			select {
			case batches <- batch:
			default:
			}
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return batches
}

// waitForLists waits until the driver has counted want lists.
func waitForLists(t *testing.T, lists *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for lists.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("the driver counted %d lists, want %d", lists.Load(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A box created while the driver lists the pool's machines is not left out of
// the complete sync built from that list, which the control plane would read
// as its machine being gone. The create can finish before the driver reads its
// machines or after.
func TestACompleteSyncKeepsASandboxCreatedWhileThePoolIsListed(t *testing.T) {
	for _, tc := range []struct {
		name string
		hook func(*agentDriver) *atomic.Pointer[func()]
	}{
		{"before the driver reads its machines", func(d *agentDriver) *atomic.Pointer[func()] { return &d.beforeList }},
		{"after the driver reads its machines", func(d *agentDriver) *atomic.Pointer[func()] { return &d.afterList }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			r := f.runtime
			if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_v")); err != nil {
				t.Fatal(err)
			}
			create := func() {
				if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_w")); err != nil {
					t.Errorf("create a sandbox while the pool is listed: %v", err)
				}
			}
			tc.hook(f.driver).Store(&create)

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			// lastState is the last state published for sbx_w before the sync.
			var lastState string
			var complete *SandboxStateBatch
			r.WatchSandboxStates(ctx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
				if complete != nil {
					return nil
				}
				if batch.Complete {
					complete = &batch
					cancel()
				} else if state := reportedState(batch, "sbx_w"); state != "" {
					lastState = state
				}
				return nil
			})
			if complete == nil {
				t.Fatal("no complete sync was published")
			}
			if lastState != StateRunning {
				t.Fatalf("the create published %q before the sync, want %q", lastState, StateRunning)
			}
			if state := reportedState(*complete, "sbx_w"); state != StateRunning && !slices.Contains(complete.Unread, "sbx_w") {
				t.Fatalf("the complete sync after the create reports sbx_w as %q and unread %v, want it running or unread: leaving it out reports it gone", state, complete.Unread)
			}
		})
	}
}

// statesToSync runs the state channel until it has published a complete sync
// and, with after, the delta that follows it, and returns what was published.
func statesToSync(t *testing.T, r *MachineSandboxRuntime, after bool) []SandboxStateBatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var mu sync.Mutex
	var batches []SandboxStateBatch
	var synced bool
	r.WatchSandboxStates(ctx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return nil
		}
		batches = append(batches, batch)
		if synced || (batch.Complete && !after) {
			cancel()
		}
		synced = synced || batch.Complete
		return nil
	})
	mu.Lock()
	defer mu.Unlock()
	if !synced {
		t.Fatal("no complete sync was published")
	}
	return batches
}

// A box started after the poll read it as stopped is left unread by the
// complete sync, which would otherwise record it stopped over the start's own
// report, and the next poll reports it running. Every batch published before
// the sync has a lower sequence than the sync.
func TestACompleteSyncLeavesASandboxStartedAfterItWasReadUnread(t *testing.T) {
	interval := machineStatePollInterval
	machineStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { machineStatePollInterval = interval })
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_w")); err != nil {
		t.Fatal(err)
	}
	if err := r.StopSandbox(ctx, "sbx_w", nil); err != nil {
		t.Fatal(err)
	}
	r.AwaitBackground(ctx)
	f.driver.afterState.Store("sbx-w", func() {
		if err := r.EnsureSandboxRunning(ctx, "sbx_w"); err != nil {
			t.Errorf("start a sandbox while the pool is read: %v", err)
		}
	})

	batches := statesToSync(t, r, true)

	var sync, last int
	for i, batch := range batches {
		if batch.Complete {
			sync = i
		}
		if batch.Sequence > batches[last].Sequence {
			last = i
		}
	}
	complete := batches[sync]
	if state := reportedState(complete, "sbx_w"); state != "" || !slices.Equal(complete.Unread, []string{"sbx_w"}) {
		t.Fatalf("complete sync reports sbx_w as %q and unread %v, want unread alone", state, complete.Unread)
	}
	for _, batch := range batches[:sync] {
		if batch.Sequence >= complete.Sequence {
			t.Fatalf("a batch published before the sync has sequence %d, the sync %d", batch.Sequence, complete.Sequence)
		}
	}
	if got := reportedState(batches[last], "sbx_w"); last <= sync || got != StateRunning {
		t.Fatalf("the poll after the sync reports sbx_w as %q, want running", got)
	}
}

// A box whose machine is gone is left out of the next complete sync, though a
// state of it published during an earlier poll had that one leave it unread.
func TestACompleteSyncAfterAPublishStillLeavesOutAMachineThatIsGone(t *testing.T) {
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_w")); err != nil {
		t.Fatal(err)
	}
	remove := func() {
		r.publishSandboxState(ctx, "sbx_w", StateRunning, nil)
		inst, err := f.owner.Instance(ctx, "sbx-w")
		if err != nil {
			t.Error(err)
			return
		}
		if err := (&engine.Engine{Driver: f.owner, Pool: machineTestPool}).Remove(ctx, inst, true); err != nil {
			t.Error(err)
		}
	}
	f.driver.beforeList.Store(&remove)

	first := statesToSync(t, r, false)
	complete := first[len(first)-1]
	if !slices.Equal(complete.Unread, []string{"sbx_w"}) {
		t.Fatalf("the sync built as the state was published has unread %v, want sbx_w", complete.Unread)
	}

	// A new watch begins with a complete sync.
	second := statesToSync(t, r, false)
	complete = second[len(second)-1]
	if state := reportedState(complete, "sbx_w"); state != "" || len(complete.Unread) != 0 {
		t.Fatalf("the next sync reports sbx_w as %q and unread %v, want it left out", state, complete.Unread)
	}
}

// A state published once the sync is built, while it is being sent, has a
// later place than the sync, so the control plane keeps it over the sync
// whichever reaches it first.
func TestAStatePublishedAsACompleteSyncIsSentIsPlacedAfterIt(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	if _, err := r.CreateSandbox(context.Background(), machineCreate("sbx_w")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var complete, published SandboxStateBatch
	r.WatchSandboxStates(ctx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
		switch {
		case !batch.Complete:
			published = batch
		case complete.Sequence == 0:
			complete = batch
			r.publishSandboxState(context.Background(), "sbx_w", StateStopping, nil)
			cancel()
		}
		return nil
	})
	if reportedState(published, "sbx_w") != StateStopping || published.Sequence <= complete.Sequence {
		t.Fatalf("published %+v while sending the sync at sequence %d, want stopping placed after it", published, complete.Sequence)
	}
}

// A start still under way when the next poll reads its machine as stopped is
// not reported stopped over the start's own report: the poll sends what it
// reads of a box only when that differs from what it last sent, or in the first
// poll, from what it read then.
func TestAPollDoesNotReportASandboxStillStartingAsStopped(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first has the start begin during the watch's first poll, rather
		// than after it has sent the box as stopped.
		first bool
		want  []string
	}{
		{"during the first poll", true, []string{StateStarting}},
		{"during a later poll", false, []string{StateStopped, StateStarting}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAPollDuringAStart(t, tc.first, tc.want)
		})
	}
}

func testAPollDuringAStart(t *testing.T, first bool, want []string) {
	t.Helper()
	interval := machineStatePollInterval
	machineStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { machineStatePollInterval = interval })
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if _, err := r.CreateSandbox(ctx, machineCreate("sbx_w")); err != nil {
		t.Fatal(err)
	}
	if err := r.StopSandbox(ctx, "sbx_w", nil); err != nil {
		t.Fatal(err)
	}
	r.AwaitBackground(ctx)

	watchCtx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var batches []SandboxStateBatch
	done := make(chan struct{})
	// The start's machine goes on reading stopped.
	start := func() { r.publishSandboxState(ctx, "sbx_w", StateStarting, nil) }
	if first {
		f.driver.beforeList.Store(&start)
	}
	go func() {
		defer close(done)
		r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			mu.Lock()
			defer mu.Unlock()
			batches = append(batches, batch)
			if !first && len(batches) == 1 {
				f.driver.beforeList.Store(&start)
			}
			return nil
		})
	}()
	waitForLists(t, &f.driver.listsAnswered, f.driver.listsAnswered.Load()+5)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	var states []string
	for _, batch := range batches {
		if state := reportedState(batch, "sbx_w"); state != "" {
			states = append(states, state)
		}
	}
	if !slices.Equal(states, want) {
		t.Fatalf("reported %v, want %v: a later poll restated the box", states, want)
	}
}

// stopBehindThePoolsBack stops sbx_w's machine with nothing published, as a
// power-off from inside does.
func stopBehindThePoolsBack(t *testing.T, f *machineFixture) {
	stopMachineBehindThePoolsBack(t, f, "sbx_w")
}

func stopMachineBehindThePoolsBack(t *testing.T, f *machineFixture, sandboxID string) {
	ctx := context.Background()
	inst, err := f.runtime.instance(ctx, sandboxID)
	if err == nil {
		err = (&engine.Engine{Driver: f.owner, Pool: machineTestPool}).Stop(ctx, inst, time.Minute)
	}
	if err != nil {
		t.Errorf("stop a sandbox machine behind the pool's back: %v", err)
	}
}

// What a box publishes during a read is what the next delta compares with, not
// the older state the poll last sent. Otherwise the poll restates a later
// start as stopped, or misses a stop that follows a start.
func TestAPollComparesWithWhatASandboxPublishedDuringTheRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stopped has the box stopped before the watch starts.
		stopped bool
		// during runs inside one read, and next inside the read after it.
		during, next func(*testing.T, *machineFixture)
		// sleep has the box frozen before the watch starts.
		sleep bool
		// second adds a second running box, sbx_x.
		second bool
		want   []string
	}{
		{
			name: "a start after a stop",
			during: func(t *testing.T, f *machineFixture) {
				if err := f.runtime.StopSandbox(context.Background(), "sbx_w", nil); err != nil {
					t.Errorf("stop a sandbox while the pool is listed: %v", err)
				}
			},
			// A start whose machine goes on reading stopped.
			next: func(_ *testing.T, f *machineFixture) {
				f.runtime.publishSandboxState(context.Background(), "sbx_w", StateStarting, nil)
			},
			want: []string{StateRunning, StateStopping, StateStopped, StateStarting},
		},
		{
			name:    "a boot that finished during the read",
			stopped: true,
			during: func(t *testing.T, f *machineFixture) {
				if err := f.runtime.StartSandbox(context.Background(), "sbx_w", nil); err != nil {
					t.Errorf("start a sandbox while the pool is listed: %v", err)
				}
				f.runtime.AwaitBackground(context.Background())
			},
			// Nothing else reports the boot finished.
			want: []string{StateStopped, StateStarting, StateRunning},
		},
		{
			name:    "a stop after a resume",
			stopped: true,
			// What a resume publishes, its machine then running.
			during: func(t *testing.T, f *machineFixture) {
				ctx := context.Background()
				inst, err := f.runtime.instance(ctx, "sbx_w")
				if err == nil {
					err = (&engine.Engine{Driver: f.owner, Pool: machineTestPool}).Start(ctx, inst, engine.StartOptions{Timeout: time.Minute})
				}
				if err != nil {
					t.Errorf("start a sandbox machine behind the pool's back: %v", err)
				}
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
				f.runtime.publishSandboxState(ctx, "sbx_w", StateRunning, nil)
			},
			next: stopBehindThePoolsBack,
			want: []string{StateStopped, StateStarting, StateRunning, StateStopped},
		},
		{
			name: "a start of a box that powered itself off unseen",
			during: func(t *testing.T, f *machineFixture) {
				stopBehindThePoolsBack(t, f)
				f.runtime.publishSandboxState(context.Background(), "sbx_w", StateStarting, nil)
			},
			want: []string{StateRunning, StateStarting},
		},
		{
			name:  "a restart of a box read frozen",
			sleep: true,
			during: func(_ *testing.T, f *machineFixture) {
				f.runtime.publishSandboxState(context.Background(), "sbx_w", StateStarting, nil)
			},
			// The machine goes off mid-start, after it was read.
			next: stopBehindThePoolsBack,
			want: []string{StateSuspended, StateStarting},
		},
		{
			name: "a start of a box whose machine is gone from the list",
			during: func(t *testing.T, f *machineFixture) {
				ctx := context.Background()
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
				inst, err := f.runtime.instance(ctx, "sbx_w")
				if err == nil {
					err = f.owner.Destroy(ctx, inst)
				}
				if err != nil {
					t.Errorf("destroy a sandbox machine behind the pool's back: %v", err)
				}
			},
			want: []string{StateRunning, StateStarting},
		},
		{
			name: "a restart of a box already read running",
			during: func(_ *testing.T, f *machineFixture) {
				ctx := context.Background()
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStopping, nil)
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStopped, nil)
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
			},
			// The machine goes off mid-start, after it was read.
			next: stopBehindThePoolsBack,
			want: []string{StateRunning, StateStopping, StateStopped, StateStarting},
		},
		{
			name: "a restart after a resume",
			during: func(t *testing.T, f *machineFixture) {
				ctx := context.Background()
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
				f.runtime.publishSandboxState(ctx, "sbx_w", StateRunning, nil)
				f.runtime.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
				stopBehindThePoolsBack(t, f)
			},
			want: []string{StateRunning, StateStarting, StateRunning, StateStarting},
		},
		{
			name: "a stop that published nothing after stopping",
			during: func(_ *testing.T, f *machineFixture) {
				f.runtime.publishSandboxState(context.Background(), "sbx_w", StateStopping, nil)
			},
			// The delta compares with the running it read, so it says
			// nothing; the next complete sync reports it.
			want: []string{StateRunning, StateStopping},
		},
		{
			name:   "a poll that fails to send",
			second: true,
			// The other box's stop gives the poll something to send, and
			// that send fails.
			during: func(t *testing.T, f *machineFixture) {
				stopMachineBehindThePoolsBack(t, f, "sbx_x")
				if err := f.runtime.StopSandbox(context.Background(), "sbx_w", nil); err != nil {
					t.Errorf("stop a sandbox while the pool is listed: %v", err)
				}
			},
			next: func(_ *testing.T, f *machineFixture) {
				f.runtime.publishSandboxState(context.Background(), "sbx_w", StateStarting, nil)
			},
			want: []string{StateRunning, StateStopping, StateStopped, StateStarting},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interval := machineStatePollInterval
			machineStatePollInterval = 10 * time.Millisecond
			t.Cleanup(func() { machineStatePollInterval = interval })
			f := newMachineFixture(t, nil)
			ctx := context.Background()
			r := f.runtime
			if _, err := r.CreateSandbox(ctx, machineCreate("sbx_w")); err != nil {
				t.Fatal(err)
			}
			if tc.stopped {
				if err := r.StopSandbox(ctx, "sbx_w", nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sleep {
				if _, err := r.PowerDownSandbox(ctx, "sbx_w", PowerDownSleep); err != nil {
					t.Fatal(err)
				}
			}
			r.AwaitBackground(ctx)

			if tc.second {
				if _, err := r.CreateSandbox(ctx, machineCreate("sbx_x")); err != nil {
					t.Fatal(err)
				}
				r.AwaitBackground(ctx)
			}

			var hookRan atomic.Bool
			next := func() {
				if tc.next != nil {
					tc.next(t, f)
				}
				hookRan.Store(true)
			}
			during := func() {
				tc.during(t, f)
				f.driver.beforeList.Store(&next)
			}
			watchCtx, cancel := context.WithCancel(ctx)
			var mu sync.Mutex
			var states []string
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
					mu.Lock()
					defer mu.Unlock()
					if batch.Complete {
						f.driver.beforeList.Store(&during)
					}
					if state := reportedState(batch, "sbx_w"); state != "" {
						states = append(states, state)
					}
					if !batch.Complete && reportedState(batch, "sbx_x") != "" {
						return errors.New("the control plane is away")
					}
					return nil
				})
			}()
			deadline := time.Now().Add(time.Minute)
			for !hookRan.Load() {
				if time.Now().After(deadline) {
					t.Fatal("the second read did not begin")
				}
				time.Sleep(10 * time.Millisecond)
			}
			waitForLists(t, &f.driver.listsAnswered, f.driver.listsAnswered.Load()+5)
			cancel()
			<-done

			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(states, tc.want) {
				t.Fatalf("reported %v, want %v", states, tc.want)
			}
		})
	}
}

// A create publishes no state until it starts the machine or finishes. A
// complete sync that reads none for a box whose create is running names it
// unread rather than leaving it out (ADR 26-12-23-199 §1), whether the create
// began before the poll or while the driver was listing.
func TestACompleteSyncNamesABoxStillBeingCreatedUnread(t *testing.T) {
	for _, tc := range []struct {
		name       string
		duringList bool
	}{
		{"begun before the poll", false},
		{"begun while the driver lists", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			ctx := context.Background()
			r := f.runtime
			f.driver.createHeld, f.driver.createReached = make(chan struct{}), make(chan struct{}, 1)
			release := sync.OnceFunc(func() { close(f.driver.createHeld) })
			created := make(chan struct{})
			create := func() {
				go func() {
					defer close(created)
					if _, err := r.CreateSandbox(ctx, machineCreate("sbx_n")); err != nil {
						t.Errorf("create: %v", err)
					}
				}()
				<-f.driver.createReached
			}
			if tc.duringList {
				f.driver.beforeList.Store(&create)
			} else {
				create()
			}

			watchCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			syncs := make(chan SandboxStateBatch, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
					if batch.Complete {
						select {
						case syncs <- batch:
						default:
						}
					}
					return nil
				})
			}()
			var batch SandboxStateBatch
			select {
			case batch = <-syncs:
			case <-time.After(time.Minute):
				release()
				t.Fatal("no complete sync")
			}
			cancel()
			<-done
			release()
			<-created
			r.AwaitBackground(ctx)

			if len(batch.States) != 0 || !slices.Equal(batch.Unread, []string{"sbx_n"}) {
				t.Fatalf("complete sync states %v and unread %v, want the box unread alone", batch.States, batch.Unread)
			}
		})
	}
}

// The same holds for a box no poll has sent yet: a later poll with nothing to
// send still keeps what it read of it, so the one after does not send it as a
// change.
func TestAPollWithNothingToSendKeepsWhatItReadOfANewSandbox(t *testing.T) {
	interval := machineStatePollInterval
	machineStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { machineStatePollInterval = interval })
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime

	watchCtx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var states []string
	done := make(chan struct{})
	// The first poll sends an empty pool. The box is made and stopped during
	// the second, which does not read it. A start of it begins during the
	// third, which does, its machine still reading stopped.
	var hookRan atomic.Bool
	start := func() {
		r.publishSandboxState(ctx, "sbx_w", StateStarting, nil)
		hookRan.Store(true)
	}
	create := func() {
		if _, err := r.CreateSandbox(ctx, machineCreate("sbx_w")); err != nil {
			t.Errorf("create a sandbox while the pool is listed: %v", err)
		}
		if err := r.StopSandbox(ctx, "sbx_w", nil); err != nil {
			t.Errorf("stop a sandbox while the pool is listed: %v", err)
		}
		r.AwaitBackground(ctx)
		f.driver.beforeList.Store(&start)
	}
	go func() {
		defer close(done)
		r.WatchSandboxStates(watchCtx, slog.Default(), func(_ context.Context, batch SandboxStateBatch) error {
			mu.Lock()
			defer mu.Unlock()
			if batch.Complete {
				f.driver.beforeList.Store(&create)
			}
			if state := reportedState(batch, "sbx_w"); state != "" {
				states = append(states, state)
			}
			return nil
		})
	}()
	deadline := time.Now().Add(time.Minute)
	for !hookRan.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the start did not begin")
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitForLists(t, &f.driver.listsAnswered, f.driver.listsAnswered.Load()+5)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(states) == 0 || states[len(states)-1] != StateStarting {
		t.Fatalf("reported %v, want the start's %q last: a later poll restated the box", states, StateStarting)
	}
}
