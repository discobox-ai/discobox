package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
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
	f.agents.stop("sbx-1")
	f.driver.stateUnknown.Store(true)
	r.agentReadyTimeout = 600 * time.Millisecond
	if err := r.waitForSandboxAgent(t.Context(), "sbx_1"); !errors.Is(PowerOutcome(err), ErrStalled) {
		t.Fatalf("waitForSandboxAgent = %v, want it stalled", err)
	}

	// The wait above stands for the end of a stalled create, which keeps no
	// outcome for its retry to answer with, so what each create here kept is
	// dropped.
	f.driver.stateUnknown.Store(false)
	r.dropKept("sbx_1")
	if _, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1")); !errors.Is(err, errAgentNeverUp) {
		t.Fatalf("a retry whose agent never answers = %v, want errAgentNeverUp", err)
	}

	f.agents.mu.Lock()
	f.agents.servers["sbx-1"] = agent
	f.agents.mu.Unlock()
	r.dropKept("sbx_1")
	sb, err := r.CreateSandbox(t.Context(), machineCreate("sbx_1"))
	if err != nil || sb.Status != StatusRunning {
		t.Fatalf("a retry whose agent answers = %+v, %v, want it running", sb, err)
	}
	if got := len(agent.revisions()); got <= delivered {
		t.Errorf("runtime-config deliveries = %d, want more than %d: the retry delivers the document", got, delivered)
	}
	if unseen, err := r.agentUnseen("sbx_1"); err != nil || unseen {
		t.Errorf("agentUnseen = %t, %v, want the mark gone once the agent answered", unseen, err)
	}
}
