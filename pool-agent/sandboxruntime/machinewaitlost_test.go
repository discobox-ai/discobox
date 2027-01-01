package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// lostProvider is a driver whose provider stops answering reads of a
// machine: at once when lost is set, or, when loseOnURL is set, once the
// wait for the agent has asked for the machine's URL.
type lostProvider struct {
	machine.Driver
	lost, loseOnURL atomic.Bool
}

func (d *lostProvider) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if d.lost.Load() {
		return machine.Instance{}, fmt.Errorf("read %s: %w", name, machine.ErrUnavailable)
	}
	return d.Driver.Instance(ctx, name)
}

func (d *lostProvider) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	service, err := d.Driver.Service(ctx, inst)
	if d.loseOnURL.Load() {
		d.lost.Store(true)
	}
	return service, err
}

// A wait for a machine's agent that ends while the provider cannot be read
// does not know how the start ended, so the start is stalled, not failed.
// A wait on a machine the pool could read is failed.
func TestAnAgentWaitThatLostItsProviderIsStalled(t *testing.T) {
	for name, tc := range map[string]struct {
		lose    func(f *machineFixture, provider *lostProvider)
		stalled bool
	}{
		"the machine cannot be read": {func(_ *machineFixture, p *lostProvider) { p.lost.Store(true) }, true},
		"its power state cannot be read": {func(f *machineFixture, _ *lostProvider) {
			f.driver.stateUnknown.Store(true)
			f.runtime.observed.Delete("sbx_1")
		}, true},
		"the machine reads running and its agent never answers": {func(f *machineFixture, _ *lostProvider) { f.agents.stop("sbx-1") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			provider := &lostProvider{Driver: f.runtime.engine.Driver}
			f.runtime.engine.Driver = provider
			if _, err := f.runtime.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
				t.Fatal(err)
			}
			tc.lose(f, provider)
			f.runtime.agentReadyTimeout = 600 * time.Millisecond
			err := f.runtime.waitForSandboxAgent(t.Context(), "sbx_1")
			if err == nil {
				t.Fatal("the wait ended without an error")
			}
			if got := errors.Is(PowerOutcome(err), ErrStalled); got != tc.stalled {
				t.Errorf("PowerOutcome(%v) stalled = %t, want %t", err, got, tc.stalled)
			}
			if got := errors.Is(err, errAgentNeverUp); got == tc.stalled {
				t.Errorf("waitForSandboxAgent = %v, marked errAgentNeverUp = %t, want %t", err, got, !tc.stalled)
			}
		})
	}
}

// A wait that its caller's context ended says nothing of the agent, even after
// a pass that asked it: it is not marked errAgentNeverUp, its outcome is
// unknown, and it leaves the agent-unseen mark for the next start to wait on.
// No caller in the product ends it (finishBoot runs it detached).
func TestAMachineAgentWaitItsCallerEndedSaysNothingOfTheAgent(t *testing.T) {
	f := newMachineFixture(t, nil)
	if _, err := f.runtime.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
		t.Fatal(err)
	}
	f.agents.stop("sbx-1")
	f.runtime.agentReadyTimeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	err := f.runtime.waitForSandboxAgent(ctx, "sbx_1")
	if err == nil || errors.Is(err, errAgentNeverUp) {
		t.Fatalf("waitForSandboxAgent = %v, want an error not marked errAgentNeverUp", err)
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("PowerOutcome(%v) is not stalled", err)
	}
	wantAgentUnseen(t, f, true)
}

// A first start from a snapshot whose wait lost its provider says nothing of
// the snapshot, which stays for the next create.
func TestAnAgentWaitThatLostItsProviderKeepsTheSnapshot(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	provider := &lostProvider{Driver: r.engine.Driver}
	r.engine.Driver = provider
	first := machineSnapshotCreate("sbx_1")
	key := machineSnapshotKey(t, f, first)
	if _, err := r.CreateSandbox(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	waitForSnapshotBuilds(t, r)
	if _, ok, _ := r.readSnapshotRecord(key); !ok {
		t.Fatal("no snapshot was built")
	}

	f.agents.mu.Lock()
	f.agents.sealedBroken = true
	f.agents.mu.Unlock()
	r.agentReadyTimeout = 2 * time.Second
	provider.loseOnURL.Store(true)
	_, err := r.CreateSandbox(t.Context(), machineSnapshotCreate("sbx_2"))
	if err == nil || !provider.lost.Load() {
		t.Fatalf("CreateSandbox = %v, provider lost = %t, want an error from a lost provider", err, provider.lost.Load())
	}
	if !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Errorf("PowerOutcome(%v) is failed, want stalled", err)
	}
	if _, ok, err := r.readSnapshotRecord(key); err != nil || !ok {
		t.Errorf("the snapshot's record is gone (%v), want it kept", err)
	}
	if report, err := r.Snapshots(t.Context()); err != nil || len(report.Failed) != 0 {
		t.Errorf("snapshots = %+v, %v, want no plan failed", report, err)
	}
}

// scriptedProvider is a driver whose reads of a machine, and of its URL, a
// test answers itself. The functions are set before the wait starts.
type scriptedProvider struct {
	machine.Driver
	// instance runs before read number read, from 1, of a machine.
	instance func(ctx context.Context, read int32) error
	// service runs before each read of a machine's URL.
	service func() error
	reads   atomic.Int32
}

func (d *scriptedProvider) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if d.instance != nil {
		if err := d.instance(ctx, d.reads.Add(1)); err != nil {
			return machine.Instance{}, fmt.Errorf("read %s: %w", name, err)
		}
	}
	return d.Driver.Instance(ctx, name)
}

func (d *scriptedProvider) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	if d.service != nil {
		if err := d.service(); err != nil {
			return machine.Service{}, fmt.Errorf("the URL of %s: %w", inst.Name, err)
		}
	}
	return d.Driver.Service(ctx, inst)
}

// What the provider last answered decides how a wait that ran out ends. The
// agent answers in none of these cases. neverUp is the mark that blames a
// snapshot, which only a pass that asked the agent earns.
func TestAnAgentWaitEndsByWhatItsProviderLastAnswered(t *testing.T) {
	hang := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	for name, tc := range map[string]struct {
		instance    func(ctx context.Context, read int32) error
		service     func() error
		stateLost   bool
		readTimeout time.Duration
		stalled     bool
		neverUp     bool
	}{
		// Each pass reads the machine twice: itself, then for its URL. The
		// third read is the second pass's first, after one failed health check.
		"the end of the wait cut a read after a failed health check": {
			instance: func(ctx context.Context, read int32) error {
				if read > 2 {
					return hang(ctx)
				}
				return nil
			},
			readTimeout: time.Minute,
			neverUp:     true,
		},
		"the end of the wait cut the first read": {
			instance:    func(ctx context.Context, _ int32) error { return hang(ctx) },
			readTimeout: time.Minute,
			stalled:     true,
		},
		"the provider hung after a failed health check": {
			instance: func(ctx context.Context, read int32) error {
				if read > 2 {
					return hang(ctx)
				}
				return nil
			},
			readTimeout: 100 * time.Millisecond,
			stalled:     true,
		},
		"the machine's URL cannot be read": {
			service:     func() error { return machine.ErrUnavailable },
			readTimeout: time.Minute,
			stalled:     true,
		},
		"the provider refuses the machine's URL": {
			service:     func() error { return errors.New("too many requests") },
			readTimeout: time.Minute,
		},
		"the provider refuses the read of the machine": {
			instance:    func(context.Context, int32) error { return errors.New("the key was revoked") },
			readTimeout: time.Minute,
		},
		// The state last seen stands in for the one not read, as it does in
		// every start, which records running before it waits.
		"the machine's state cannot be read and one is held": {
			stateLost:   true,
			readTimeout: time.Minute,
			stalled:     true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			r := f.runtime
			if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
				t.Fatal(err)
			}
			f.agents.stop("sbx-1")
			r.endpoints.Delete("sbx_1")
			saved := machineStateReadTimeout
			machineStateReadTimeout = tc.readTimeout
			t.Cleanup(func() { machineStateReadTimeout = saved })
			provider := &scriptedProvider{Driver: r.engine.Driver, instance: tc.instance, service: tc.service}
			r.engine.Driver = provider
			t.Cleanup(func() { r.engine.Driver = provider.Driver })
			f.driver.stateUnknown.Store(tc.stateLost)
			r.agentReadyTimeout = 1500 * time.Millisecond
			err := r.waitForSandboxAgent(t.Context(), "sbx_1")
			if err == nil {
				t.Fatal("the wait ended without an error")
			}
			if got := errors.Is(PowerOutcome(err), ErrStalled); got != tc.stalled {
				t.Errorf("PowerOutcome(%v) stalled = %t, want %t", err, got, tc.stalled)
			}
			if got := errors.Is(err, errAgentNeverUp); got != tc.neverUp {
				t.Errorf("waitForSandboxAgent = %v, marked errAgentNeverUp = %t, want %t", err, got, tc.neverUp)
			}
		})
	}
}

// A machine whose state cannot be read still has its agent asked, and an
// answer ends the wait.
func TestAnAgentThatAnswersEndsTheWaitWithItsStateUnread(t *testing.T) {
	f := newMachineFixture(t, nil)
	if _, err := f.runtime.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
		t.Fatal(err)
	}
	f.driver.stateUnknown.Store(true)
	if err := f.runtime.waitForSandboxAgent(t.Context(), "sbx_1"); err != nil {
		t.Fatalf("waitForSandboxAgent = %v, want nil from an agent that answers", err)
	}
}

// stallAgentWait stops the agent of sbx_1 and leaves the sandbox as a create or
// a start that stalled in its wait for that agent does. A stalled operation
// keeps no outcome for its retry to answer with, so what earlier ones kept is
// dropped.
func stallAgentWait(t *testing.T, f *machineFixture) {
	t.Helper()
	f.agents.stop("sbx-1")
	f.driver.stateUnknown.Store(true)
	f.runtime.agentReadyTimeout = 600 * time.Millisecond
	if err := f.runtime.waitForSandboxAgent(t.Context(), "sbx_1"); !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("waitForSandboxAgent = %v, want it stalled", err)
	}
	f.driver.stateUnknown.Store(false)
	f.runtime.dropKept("sbx_1")
	wantAgentUnseen(t, f, true)
}

// restoreAgent starts the agent that stop stopped.
func restoreAgent(f *machineFixture, agent *fakeMachineAgent) {
	f.agents.mu.Lock()
	defer f.agents.mu.Unlock()
	f.agents.servers["sbx-1"] = agent
}

func wantAgentUnseen(t *testing.T, f *machineFixture, want bool) {
	t.Helper()
	if unseen, err := f.runtime.agentUnseen("sbx_1"); err != nil || unseen != want {
		t.Errorf("agentUnseen = %t, %v, want %t", unseen, err, want)
	}
}

// A create that ended stalled in its wait for the agent is retried. The retry
// finds the machine running, and must not answer until the agent does.
func TestTheRetryOfAStalledAgentWaitWaitsForTheAgent(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
		t.Fatal(err)
	}
	agent := f.agents.get(t, "sbx_1")
	delivered := len(agent.revisions())

	stallAgentWait(t, f)
	if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); !errors.Is(err, errAgentNeverUp) {
		t.Fatalf("a retry whose agent never answers = %v, want errAgentNeverUp", err)
	}
	wantAgentUnseen(t, f, false)

	stallAgentWait(t, f)
	restoreAgent(f, agent)
	sb, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1"))
	if err != nil || sb.Status != StatusRunning {
		t.Fatalf("a retry whose agent answers = %+v, %v, want it running", sb, err)
	}
	if got := len(agent.revisions()); got <= delivered {
		t.Errorf("runtime-config deliveries = %d, want more than %d: the retry delivers the document", got, delivered)
	}
	wantAgentUnseen(t, f, false)
}

// shortHealthChecks sets the bound of one health check for the test.
func shortHealthChecks(t *testing.T, bound time.Duration) {
	t.Helper()
	saved := sandboxAgentHealthTimeout
	sandboxAgentHealthTimeout = bound
	t.Cleanup(func() { sandboxAgentHealthTimeout = saved })
}

// A health check that hangs does not say the agent never came up when the end
// of the wait cut it: the provider may have gone while it ran. One that ran to
// its own bound was asked, and the provider is read again after it.
func TestAHealthCheckThatHangsDoesNotHideTheProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		check   time.Duration
		lose    bool
		stalled bool
	}{
		"the end of the wait cut the only check":           {check: time.Minute, lose: true, stalled: true},
		"the provider went away during the check":          {check: 100 * time.Millisecond, lose: true, stalled: true},
		"the provider still answers after a check ran out": {check: 100 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			r := f.runtime
			f.agents.healthzHeld = make(chan struct{})
			shortHealthChecks(t, tc.check)
			provider := &lostProvider{Driver: r.engine.Driver}
			provider.loseOnURL.Store(tc.lose)
			r.engine.Driver = provider
			r.agentReadyTimeout = 1500 * time.Millisecond
			_, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1"))
			if err == nil {
				t.Fatal("the create succeeded with an agent that never answered")
			}
			if got := errors.Is(PowerOutcome(err), ErrStalled); got != tc.stalled {
				t.Errorf("PowerOutcome(%v) stalled = %t, want %t", err, got, tc.stalled)
			}
			if got := errors.Is(err, errAgentNeverUp); got == tc.stalled {
				t.Errorf("CreateSandbox = %v, marked errAgentNeverUp = %t, want %t", err, got, !tc.stalled)
			}
		})
	}
}

// The retry of a stalled create whose source is not delivered yet waits for
// the agent, under the wait's own bound, before it asks the agent about the
// source.
func TestTheRetryOfAStalledCreateWaitsForTheAgentBeforeItsSources(t *testing.T) {
	f := newMachineFixture(t, nil)
	r := f.runtime
	f.agents.healthzHeld = make(chan struct{})
	shortHealthChecks(t, 100*time.Millisecond)
	provider := &lostProvider{Driver: r.engine.Driver}
	provider.loseOnURL.Store(true)
	r.engine.Driver = provider
	r.agentReadyTimeout = 1500 * time.Millisecond
	create := func() *workerapimodel.PoolSandboxCreateRequest {
		req := machineCreate("sbx_1")
		req.Config.Source = workerclient.NewOptGitSource(workerapimodel.GitSource{
			Kind:     workerclient.GitSourceKindGit,
			Slug:     workerclient.NewOptString("repo"),
			URL:      workerclient.NewOptURI(url.URL{Scheme: "https", Host: "git.example.com", Path: "/repo.git"}),
			Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryClone),
		})
		return req
	}
	if _, err := r.CreateSandbox(t.Context(), create()); !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("CreateSandbox = %v, want it stalled", err)
	}
	if doc, ok, err := r.readRuntimeConfig("sbx_1"); err != nil || !ok || doc.Document.SourcesDelivered() {
		t.Fatalf("runtime config = %t, %v, delivered = %t, want a source left to deliver", ok, err, doc.Document.SourcesDelivered())
	}

	provider.loseOnURL.Store(false)
	provider.lost.Store(false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := r.CreateSandbox(ctx, create()); !errors.Is(err, errAgentNeverUp) {
		t.Fatalf("a retry whose agent never answers = %v, want errAgentNeverUp", err)
	}
}

// A start that ended stalled in its wait for the agent is sent again, and a
// request to the sandbox starts it too. Each finds the machine running and
// must not succeed until the agent answers.
func TestTheRetryOfAStalledStartWaitsForTheAgent(t *testing.T) {
	for name, start := range map[string]func(ctx context.Context, r *MachineSandboxRuntime) error{
		"a start": func(ctx context.Context, r *MachineSandboxRuntime) error { return r.StartSandbox(ctx, "sbx_1", nil) },
		"a wake": func(ctx context.Context, r *MachineSandboxRuntime) error {
			return r.StartSandbox(ctx, "sbx_1", wakeStart(wakeTime))
		},
		"a request": func(ctx context.Context, r *MachineSandboxRuntime) error { return r.EnsureSandboxRunning(ctx, "sbx_1") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			r := f.runtime
			if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
				t.Fatal(err)
			}
			agent := f.agents.get(t, "sbx_1")

			stallAgentWait(t, f)
			if err := start(t.Context(), r); !errors.Is(err, errAgentNeverUp) {
				t.Fatalf("a retry whose agent never answers = %v, want errAgentNeverUp", err)
			}
			// Known dead, the agent is not waited for by every request after.
			wantAgentUnseen(t, f, false)

			stallAgentWait(t, f)
			restoreAgent(f, agent)
			f.driver.takeEvents("sbx-1")
			r.ObserveAgentReachability("sbx_1", time.Now(), AgentAnswered)
			if err := start(t.Context(), r); err != nil {
				t.Fatalf("a retry whose agent answers = %v, want nil", err)
			}
			// The machine was running, so nothing booted: it is told of no
			// wake, and the run it is in is still the one that answered.
			if got := agent.told(); slices.ContainsFunc(got, func(call string) bool { return strings.HasPrefix(call, "woken") }) {
				t.Errorf("the agent was told %v, want no wake", got)
			}
			if got := f.driver.takeEvents("sbx-1"); len(got) != 0 {
				t.Errorf("the retry did %v to the machine, want nothing", got)
			}
			wantAgentUnseen(t, f, false)
			value, _ := r.agentReachability.Load("sbx_1")
			if evidence, ok := value.(*agentReachability); !ok || !evidence.answered {
				t.Errorf("agent evidence = %+v, want its run still known to have answered", evidence)
			}
		})
	}
}

// A create that stalled in its wait for the agent leaves the machine running,
// and its provider may stop it before the server sends the create again. The
// placement is recorded, so only the agent-unseen mark says the box never came
// up: the retry starts the machine. A stop someone asked for (StopSandbox)
// removes the mark, so a sandbox someone stopped stays stopped.
func TestTheRetryOfAStalledCreateStartsAMachineStoppedSince(t *testing.T) {
	for name, tc := range map[string]struct {
		stop    func(t *testing.T, f *machineFixture)
		started bool
	}{
		"its provider stopped it": {func(t *testing.T, f *machineFixture) {
			inst, err := f.owner.Instance(t.Context(), "sbx-1")
			if err != nil {
				t.Fatal(err)
			}
			m, err := f.owner.Attach(t.Context(), inst)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Kill(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.runtime.observed.Delete("sbx_1")
		}, true},
		"someone stopped it": {func(t *testing.T, f *machineFixture) {
			if err := f.runtime.StopSandbox(t.Context(), "sbx_1", nil); err != nil {
				t.Fatal(err)
			}
			wantAgentUnseen(t, f, false)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMachineFixture(t, nil)
			r := f.runtime
			if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
				t.Fatal(err)
			}
			agent := f.agents.get(t, "sbx_1")
			stallAgentWait(t, f)
			tc.stop(t, f)
			restoreAgent(f, agent)
			r.dropKept("sbx_1")
			f.driver.takeEvents("sbx-1")

			sb, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1"))
			if err != nil {
				t.Fatal(err)
			}
			want := StatusStopped
			if tc.started {
				want = StatusRunning
			}
			if sb.Status != want {
				t.Fatalf("retried create = %s, want %s", sb.Status, want)
			}
			if booted := slices.Contains(f.driver.takeEvents("sbx-1"), "boot"); booted != tc.started {
				t.Errorf("retried create booted the machine = %t, want %t", booted, tc.started)
			}
			wantAgentUnseen(t, f, false)
		})
	}
}

// A start that follows a create whose wait stalled stalls after the boot, in
// its placement: a retried create's start of the machine its provider stopped
// since, or a restart's, whose stop comes before its start, as a restart onto
// moved pins does. Neither stop the pool makes on the way, before the start
// or after it failed, removes the mark: no start since has learned whether the
// box came up, so the next retry starts the machine.
func TestThePoolsOwnStopsKeepTheAgentUnseenMark(t *testing.T) {
	for name, start := range map[string]func(t *testing.T, f *machineFixture) error{
		"a retried create's start": func(t *testing.T, f *machineFixture) error {
			inst, err := f.owner.Instance(t.Context(), "sbx-1")
			if err != nil {
				t.Fatal(err)
			}
			m, err := f.owner.Attach(t.Context(), inst)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Kill(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.runtime.observed.Delete("sbx_1")
			_, err = f.runtime.CreateSandbox(t.Context(), machineCreate("sbx_1"))
			return err
		},
		"a restart's start": func(t *testing.T, f *machineFixture) error {
			return f.runtime.RestartSandbox(t.Context(), "sbx_1", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			shortenPlaceBounds(t, time.Minute, time.Minute)
			f := newMachineFixture(t, nil)
			r := f.runtime
			if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); err != nil {
				t.Fatal(err)
			}
			agent := f.agents.get(t, "sbx_1")
			stallAgentWait(t, f)
			restoreAgent(f, agent)
			r.dropKept("sbx_1")

			f.driver.copyToRootHangs.Store(true)
			// The placement is recorded, so the start copies the bootstrap
			// right after it reaches the guest: the first attach after the
			// boot. A restart's stop attaches before it.
			f.driver.takeEvents("sbx-1")
			restoreBound := shortenStepAfter(f, 200*time.Millisecond, func(argv []string) bool {
				return argv == nil && slices.Contains(f.driver.takeEvents("sbx-1"), "boot")
			})
			err := start(t, f)
			f.driver.copyToRootHangs.Store(false)
			restoreBound()
			if !errors.Is(PowerOutcome(err), ErrStalled) || !strings.Contains(err.Error(), "copy the bootstrap did not finish within 200ms") {
				t.Fatalf("a start whose placement never answered = %v, want it stalled at the bootstrap's copy", err)
			}
			if sb, err := r.GetSandbox(t.Context(), "sbx_1"); err != nil || sb.Status != StatusStopped {
				t.Fatalf("after the failed start = %+v, %v; want the machine stopped", sb, err)
			}
			wantAgentUnseen(t, f, true)
			f.driver.takeEvents("sbx-1")

			sb, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1"))
			if err != nil {
				t.Fatal(err)
			}
			if sb.Status != StatusRunning {
				t.Fatalf("next retry = %s, want running", sb.Status)
			}
			if !slices.Contains(f.driver.takeEvents("sbx-1"), "boot") {
				t.Error("next retry did not boot the machine")
			}
			wantAgentUnseen(t, f, false)
		})
	}
}

// A machine whose wait for its agent stalled, then whose root was found lost,
// or whose guest was found to need a repair, by a start its provider left
// running, runs no agent: a retried create refuses it at once, as a start
// does, whether or not it asks for a start, rather than waiting for the agent
// or settling its source through it.
func TestTheRetryOfAStalledCreateRefusesWhatAStartRefuses(t *testing.T) {
	type verdict struct {
		mark    func(*machineRecord)
		refused func(error) bool
	}
	verdicts := map[string]verdict{
		"lost root": {func(m *machineRecord) { m.RootLost = true }, func(err error) bool { return errors.Is(err, ErrRootLost) }},
		"guest repair": {func(m *machineRecord) { m.GuestRepairNeeded = true }, func(err error) bool {
			repair := (*GuestRepairError)(nil)
			return errors.As(err, &repair)
		}},
	}
	for vname, v := range verdicts {
		for sname, start := range map[string]bool{"a create that starts": true, "a create that does not start": false} {
			t.Run(vname+"/"+sname, func(t *testing.T) {
				f := newMachineFixture(t, nil)
				r := f.runtime
				f.agents.healthzHeld = make(chan struct{})
				shortHealthChecks(t, 100*time.Millisecond)
				provider := &lostProvider{Driver: r.engine.Driver}
				provider.loseOnURL.Store(true)
				r.engine.Driver = provider
				r.agentReadyTimeout = 1500 * time.Millisecond
				req := machineCreate("sbx_1")
				req.Config.Source = workerclient.NewOptGitSource(workerapimodel.GitSource{
					Kind:     workerclient.GitSourceKindGit,
					Slug:     workerclient.NewOptString("repo"),
					URL:      workerclient.NewOptURI(url.URL{Scheme: "https", Host: "git.example.com", Path: "/repo.git"}),
					Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryClone),
				})
				if _, err := r.CreateSandbox(t.Context(), req); !errors.Is(PowerOutcome(err), ErrStalled) {
					t.Fatalf("CreateSandbox = %v, want it stalled", err)
				}
				wantAgentUnseen(t, f, true)
				provider.loseOnURL.Store(false)
				provider.lost.Store(false)
				record, ok, err := r.readMachineRecord("sbx_1")
				if err != nil || !ok {
					t.Fatalf("machine record = %t, %v", ok, err)
				}
				v.mark(&record)
				if err := r.writeMachineRecord("sbx_1", record); err != nil {
					t.Fatal(err)
				}
				f.agents.stop("sbx-1")
				r.agentReadyTimeout = time.Minute
				req.Config.Start = workerclient.NewOptBool(start)
				began := time.Now()
				_, err = r.CreateSandbox(t.Context(), req)
				if !v.refused(err) {
					t.Fatalf("a retried create = %v, want it refused with the %s", err, vname)
				}
				if took := time.Since(began); took > 10*time.Second {
					t.Fatalf("a retried create took %s, want it refused without waiting for the agent", took)
				}
			})
		}
	}
}
