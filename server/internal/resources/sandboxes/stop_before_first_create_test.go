package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// stallingCreateProvider answers its first create stalled, as a pool that lost
// the machine's guest during the first start does, and records whether each
// create asked for a start.
type stallingCreateProvider struct {
	powerProvider
	creates []bool
	stops   int
	// createEpochs is the epoch each create's start was fenced on, nil for
	// none.
	createEpochs []*int64
	// duringCreate runs as a create reaches the pool, and answers it when it
	// errs.
	duringCreate func() error
	// stopErr is what Stop answers with.
	stopErr error
}

func (p *stallingCreateProvider) Create(_ context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	p.creates = append(p.creates, opts.Start)
	p.createEpochs = append(p.createEpochs, ref.StartEpoch)
	if p.duringCreate != nil {
		if err := p.duringCreate(); err != nil {
			return nil, state, err
		}
	}
	if len(p.creates) == 1 {
		return nil, state, fmt.Errorf("%w: the guest was lost during the first start", sandbox.ErrPoolOperationStalled)
	}
	return &sandbox.Sandbox{ID: "runtime-1"}, state, nil
}

func (p *stallingCreateProvider) Stop(context.Context, sandbox.SandboxRef, []byte, time.Duration) ([]byte, error) {
	p.stops++
	return nil, p.stopErr
}

// A person's stop of a box whose first create has not converged wins over the
// reconciler's retry of that create: the retry does not start the box.
func TestAStopBeforeTheFirstCreateConvergesIsNotUndoneByItsRetry(t *testing.T) {
	ctx := context.Background()
	f := newPowerFixture(t)
	provider := &stallingCreateProvider{}
	manager := sandbox.NewProviderManager(f.svc.store)
	manager.RegisterProvider("test", provider)
	manager.SetDefault("test")
	f.svc.sandboxProviders = manager
	r := NewSandboxReconciler(f.st, WithSandboxProviderManager(manager))

	if sb := f.load(t); sb.State != model.SandboxStatePending {
		t.Fatalf("state = %q, want a box whose first create has yet to land", sb.State)
	}
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("first create = %v, want it stalled", err)
	}
	if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if provider.stops != 1 {
		t.Fatalf("stops sent to the pool = %d, want 1", provider.stops)
	}
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
		t.Fatalf("retried create: %v", err)
	}
	if len(provider.creates) != 2 {
		t.Fatalf("creates = %v, want the stalled one and its retry", provider.creates)
	}
	if provider.creates[1] {
		t.Fatalf("the retried create asked for a start (creates %v) after a person stopped the box", provider.creates)
	}
}

// stoppedBeforeFirstCreate is a sandbox whose first create stalled and which a
// person then stopped, with a reconciler to retry that create.
func stoppedBeforeFirstCreate(t *testing.T) (*powerFixture, *stallingCreateProvider, *SandboxReconciler) {
	t.Helper()
	ctx := context.Background()
	f := newPowerFixture(t)
	provider := &stallingCreateProvider{}
	manager := sandbox.NewProviderManager(f.svc.store)
	manager.RegisterProvider("test", provider)
	manager.SetDefault("test")
	f.svc.sandboxProviders = manager
	r := NewSandboxReconciler(f.st, WithSandboxProviderManager(manager))
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("first create = %v, want it stalled", err)
	}
	if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !f.load(t).StoppedBeforeRun {
		t.Fatal("the stop of a sandbox that has yet to run was not recorded")
	}
	return f, provider, r
}

// A start or restart after the stop takes it back, so the retried create
// starts the box again.
func TestAStartAfterAStopBeforeTheFirstCreateIsHonoredByItsRetry(t *testing.T) {
	ctx := context.Background()
	for name, instruct := range map[string]func(*Service, string) error{
		"start": func(s *Service, id string) error {
			_, err := s.StartSandbox(ctx, "project-1", id, services.StartSandboxBody{})
			return err
		},
		"restart": func(s *Service, id string) error {
			_, err := s.RestartSandbox(ctx, "project-1", id, services.RestartSandboxBody{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, provider, r := stoppedBeforeFirstCreate(t)
			if err := instruct(f.svc, f.sandboxID); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
				t.Fatalf("retried create: %v", err)
			}
			if len(provider.creates) != 2 || !provider.creates[1] {
				t.Fatalf("creates = %v, want the retry to ask for a start", provider.creates)
			}
		})
	}
}

// The reconcile judges the stop as it sends the create, not from the row it
// read when it began.
func TestAStopWhileTheRetryIsUnderWayIsNotUndoneByIt(t *testing.T) {
	ctx := context.Background()
	f, provider, r := stoppedBeforeFirstCreate(t)
	if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, services.StartSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	read := f.load(t)
	if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReconcileSandbox(ctx, read); err != nil {
		t.Fatal(err)
	}
	if len(provider.creates) != 2 || provider.creates[1] {
		t.Fatalf("creates = %v, want a retry that asks for no start", provider.creates)
	}
}

// Once the first create lands the record is cleared, and a stop of a box that
// has run records nothing: neither may hold down a later first start.
func TestAStopIsRecordedOnlyUntilTheFirstCreateLands(t *testing.T) {
	ctx := context.Background()
	f, _, r := stoppedBeforeFirstCreate(t)
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
		t.Fatal(err)
	}
	if sb := f.load(t); sb.State != model.SandboxStateReady || sb.StoppedBeforeRun {
		t.Fatalf("after the create landed: state %q, stopped before run %v; want ready and cleared", sb.State, sb.StoppedBeforeRun)
	}
	if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	if f.load(t).StoppedBeforeRun {
		t.Fatal("a stop of a sandbox whose first create landed was recorded as one before it")
	}
}

// A stop that lands while a create is on its way moves the epoch the create
// was sent on, so the pool refuses it. Nothing settles, and the retry asks for
// no start.
func TestACreateAStopOvertookIsSentAgainWithoutAStart(t *testing.T) {
	ctx := context.Background()
	f, provider, r := stoppedBeforeFirstCreate(t)
	if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, services.StartSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	sent := f.load(t).WakeEpoch
	provider.duringCreate = func() error {
		if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
			t.Fatal(err)
		}
		if epoch := f.load(t).WakeEpoch; epoch == sent {
			t.Fatal("the stop did not move the epoch")
		}
		return sandbox.ErrStartNotAuthorized
	}
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); !errors.Is(err, sandbox.ErrStartNotAuthorized) {
		t.Fatalf("overtaken create = %v, want it returned for a retry", err)
	}
	if got := provider.createEpochs[1]; got == nil || *got != sent {
		t.Fatalf("create fenced on %v, want epoch %d", got, sent)
	}
	if sb := f.load(t); sb.State != model.SandboxStatePending || sb.ErrorMessage != nil {
		t.Fatalf("after the refused create: state %q, error %v; want nothing settled", sb.State, sb.ErrorMessage)
	}
	provider.duringCreate = nil
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
		t.Fatal(err)
	}
	if len(provider.creates) != 3 || provider.creates[2] || provider.createEpochs[2] != nil {
		t.Fatalf("creates = %v, want the last to ask for no start", provider.creates)
	}
}

// A stop succeeds while the pool holds nothing of the box yet, because the
// create that makes it will not start it. A box that has run is still refused.
func TestAStopBeforeThePoolHoldsTheBoxSucceeds(t *testing.T) {
	ctx := context.Background()
	for _, answer := range []error{sandbox.ErrNotFound, sandbox.ErrNoContainer} {
		f, provider, r := stoppedBeforeFirstCreate(t)
		provider.stopErr = answer
		if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
			t.Fatalf("stop answered %v by the pool = %v, want success", answer, err)
		}
		if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err == nil {
			t.Fatalf("stop of a box that was made, answered %v by the pool, succeeded", answer)
		}
	}
}

// What takes back a stop of a box owed its source: a start sent after the
// delivery, and an archive. The delivery itself does not.
func TestWhatTakesBackAStopOfABoxOwedItsSource(t *testing.T) {
	ctx := context.Background()
	for name, takeBack := range map[string]func(*testing.T, *Service, string){
		"start after the delivery": func(t *testing.T, s *Service, id string) {
			deliverOwed(t, s, id)
			if sb, err := s.store.GetSandbox(ctx, "project-1", id); err != nil || !sb.StoppedBeforeRun {
				t.Fatalf("after the delivery: %v, stopped %v; want the stop kept", err, sb.StoppedBeforeRun)
			}
			if _, err := s.StartSandbox(ctx, "project-1", id, services.StartSandboxBody{}); err != nil {
				t.Fatal(err)
			}
		},
		"archive": func(t *testing.T, s *Service, id string) {
			if _, err := s.DeleteSandbox(ctx, "project-1", id); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, provider, _ := stoppedBeforeFirstCreate(t)
			owe(t, f)
			if !f.load(t).StoppedBeforeRun {
				t.Fatal("a save of the row dropped the stop")
			}
			takeBack(t, f.svc, f.sandboxID)
			if f.load(t).StoppedBeforeRun {
				t.Fatalf("the stop outlived the %s", name)
			}
			if awaitingSourcePush(f.load(t)) && provider.starts != 0 {
				t.Fatal("the pool was asked to run a box owed its source")
			}
		})
	}
}

// A start or a restart of a box owed its source is refused and changes
// nothing. The stop stays, and so does the power revision, so the start that a
// client on the origin host sends once it has delivered the source is still
// taken (ADR 26-12-22-301 §3).
func TestARefusedStartOfABoxOwedItsSourceChangesNothing(t *testing.T) {
	ctx := context.Background()
	for name, instruct := range map[string]func(*Service, string) error{
		"start": func(s *Service, id string) error {
			_, err := s.StartSandbox(ctx, "project-1", id, services.StartSandboxBody{})
			return err
		},
		"restart": func(s *Service, id string) error {
			_, err := s.RestartSandbox(ctx, "project-1", id, services.RestartSandboxBody{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, provider, _ := stoppedBeforeFirstCreate(t)
			owe(t, f)
			read := f.load(t).WakeEpoch
			requireStatus(t, instruct(f.svc, f.sandboxID), http.StatusConflict)
			if sb := f.load(t); !sb.StoppedBeforeRun || sb.WakeEpoch != read {
				t.Fatalf("after the refusal: stopped %v, epoch %d; want the stop kept and epoch %d", sb.StoppedBeforeRun, sb.WakeEpoch, read)
			}
			if provider.starts != 0 {
				t.Fatal("the pool was asked to run a box owed its source")
			}
			deliverOwed(t, f.svc, f.sandboxID)
			if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, startIfRevision(strconv.FormatInt(read, 10))); err != nil {
				t.Fatalf("the start that waited for the delivery = %v, want it taken", err)
			}
		})
	}
}

// A start refused because a newer stop superseded it does not take that stop
// back, so the create that is retried does not start the box.
func TestASupersededStartLeavesTheStopThatSupersededIt(t *testing.T) {
	ctx := context.Background()
	f, provider, r := stoppedBeforeFirstCreate(t)
	if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, services.StartSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	read := f.load(t).WakeEpoch
	if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	stopped := f.load(t).WakeEpoch
	starts := provider.starts
	_, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, startIfRevision(strconv.FormatInt(read, 10)))
	requireSuperseded(t, err)
	if sb := f.load(t); !sb.StoppedBeforeRun || sb.WakeEpoch != stopped {
		t.Fatalf("after the refusal: stopped %v, epoch %d; want the stop kept and epoch %d", sb.StoppedBeforeRun, sb.WakeEpoch, stopped)
	}
	if provider.starts != starts {
		t.Fatal("the pool was asked to run the box")
	}
	if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
		t.Fatal(err)
	}
	if len(provider.creates) != 2 || provider.creates[1] {
		t.Fatalf("creates = %v, want a retry that asks for no start", provider.creates)
	}
}

const owedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// owe parks the fixture's sandbox waiting for a source its client delivers.
func owe(t *testing.T, f *powerFixture) {
	t.Helper()
	slug, commit := "primary", owedCommit
	sb := f.load(t)
	sb.Source = &model.GitSource{Slug: &slug, Delivery: model.GitSourceDeliveryPush, Checkout: &model.GitSourceCheckout{Commit: &commit}}
	sb.SetState(model.SandboxStateAwaitingSource)
	if err := f.st.UpdateSandbox(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
}

func deliverOwed(t *testing.T, s *Service, id string) {
	t.Helper()
	if _, err := s.CompleteSandboxSourcePush(context.Background(), "project-1", id, services.CompleteSandboxSourcePushBody{Sources: map[string]string{"primary": owedCommit}}); err != nil {
		t.Fatal(err)
	}
}

// runtimeProvider holds one box's runtime as both pool runtimes do: a create
// that asks for a start starts only a runtime that has never run, and a start
// starts any the pool holds.
type runtimeProvider struct {
	powerProvider
	held, hasRun, running bool
	// duringCreate runs once as a create reaches the pool, before it makes
	// anything.
	duringCreate func()
}

func (p *runtimeProvider) Create(_ context.Context, _ sandbox.SandboxRef, state []byte, opts sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	if during := p.duringCreate; during != nil {
		p.duringCreate = nil
		during()
	}
	p.held = true
	if opts.Start && !p.hasRun {
		p.hasRun, p.running = true, true
	}
	return &sandbox.Sandbox{ID: "runtime-1"}, state, nil
}

func (p *runtimeProvider) Start(_ context.Context, _ sandbox.SandboxRef, state []byte) ([]byte, error) {
	if !p.held {
		return state, sandbox.ErrNotFound
	}
	p.hasRun, p.running = true, true
	return state, nil
}

func (p *runtimeProvider) Stop(_ context.Context, _ sandbox.SandboxRef, state []byte, _ time.Duration) ([]byte, error) {
	if !p.held {
		return state, sandbox.ErrNotFound
	}
	p.running = false
	return state, nil
}

// A start after a stop made before the first create converged ends with the box
// running, whatever the pool held when each of them arrived.
func TestAStartAfterAStopBeforeTheFirstCreateRunsTheBox(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*powerFixture, *runtimeProvider, *SandboxReconciler) {
		f := newPowerFixture(t)
		provider := &runtimeProvider{}
		manager := sandbox.NewProviderManager(f.svc.store)
		manager.RegisterProvider("test", provider)
		manager.SetDefault("test")
		f.svc.sandboxProviders = manager
		return f, provider, NewSandboxReconciler(f.st, WithSandboxProviderManager(manager))
	}
	stop := func(t *testing.T, f *powerFixture) {
		t.Helper()
		if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
			t.Fatalf("stop: %v", err)
		}
	}
	start := func(t *testing.T, f *powerFixture) {
		t.Helper()
		if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, services.StartSandboxBody{}); err != nil {
			t.Fatalf("start: %v", err)
		}
	}
	settled := func(t *testing.T, f *powerFixture, provider *runtimeProvider, r *SandboxReconciler) {
		t.Helper()
		if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
			t.Fatal(err)
		}
		if sb := f.load(t); sb.State != model.SandboxStateReady || !provider.running {
			t.Fatalf("state %q, running %v; want a ready box that runs", sb.State, provider.running)
		}
	}

	t.Run("stopped while it ran and waited for its source", func(t *testing.T) {
		f, provider, r := setup(t)
		owe(t, f)
		if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
			t.Fatal(err)
		}
		if !provider.running || f.load(t).State != model.SandboxStateAwaitingSource {
			t.Fatal("want a box that waits for its source with its runtime up")
		}
		stop(t, f)
		deliverOwed(t, f.svc, f.sandboxID)
		start(t, f)
		settled(t, f, provider, r)
	})
	t.Run("before the pool holds it", func(t *testing.T) {
		f, provider, r := setup(t)
		stop(t, f)
		start(t, f)
		settled(t, f, provider, r)
	})
	t.Run("while a create without a start is on its way", func(t *testing.T) {
		f, provider, r := setup(t)
		stop(t, f)
		provider.duringCreate = func() { start(t, f) }
		if _, err := r.ReconcileSandbox(ctx, f.load(t)); !errors.Is(err, sandbox.ErrStartNotAuthorized) {
			t.Fatalf("overtaken create = %v, want it returned for a retry", err)
		}
		if sb := f.load(t); sb.State != model.SandboxStatePending || provider.running {
			t.Fatalf("state %q, running %v; want nothing settled", sb.State, provider.running)
		}
		settled(t, f, provider, r)
	})
}

// A delivery alone does not run a box that was stopped while it waited for its
// source, whether or not its runtime had run by then. The box is ready and
// stopped. `discobox start` on the origin host then sends a start on the power
// revision it read before the delivery, and that start runs the box (ADR
// 26-12-22-301).
func TestTheStartAfterADeliveryRunsAStoppedBox(t *testing.T) {
	ctx := context.Background()
	for name, ranFirst := range map[string]bool{"its runtime had run": true, "its runtime had never run": false} {
		t.Run(name, func(t *testing.T) {
			f := newPowerFixture(t)
			provider := &runtimeProvider{}
			manager := sandbox.NewProviderManager(f.svc.store)
			manager.RegisterProvider("test", provider)
			manager.SetDefault("test")
			f.svc.sandboxProviders = manager
			r := NewSandboxReconciler(f.st, WithSandboxProviderManager(manager))
			reconcile := func() {
				t.Helper()
				if _, err := r.ReconcileSandbox(ctx, f.load(t)); err != nil {
					t.Fatal(err)
				}
			}
			owe(t, f)
			if ranFirst {
				reconcile()
			}
			if _, err := f.svc.StopSandbox(ctx, "project-1", f.sandboxID, services.StopSandboxBody{}); err != nil {
				t.Fatal(err)
			}
			if !ranFirst {
				reconcile()
			}
			if provider.hasRun != ranFirst {
				t.Fatalf("runtime has run = %v, want %v", provider.hasRun, ranFirst)
			}

			read := f.load(t).WakeEpoch
			deliverOwed(t, f.svc, f.sandboxID)
			reconcile()
			if sb := f.load(t); sb.State != model.SandboxStateReady || provider.running {
				t.Fatalf("after the delivery: state %q, running %v; want ready and stopped", sb.State, provider.running)
			}
			if _, err := f.svc.StartSandbox(ctx, "project-1", f.sandboxID, startIfRevision(strconv.FormatInt(read, 10))); err != nil {
				t.Fatal(err)
			}
			if !provider.running {
				t.Fatal("the start after the delivery did not run the box")
			}
		})
	}
}

// A start or a restart that takes back a stop counts on the first create to run
// the box, so it makes that create due, though the create is backing off. An
// instruction that takes nothing back leaves the backoff alone.
func TestTakingBackAStopEndsTheCreatesBackoff(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		stopped     bool
		instruction sandboxInstruction
		want        bool
	}{
		{"start", true, sandboxStart, true},
		{"restart", true, sandboxRestart, true},
		{"start with no stop to take back", false, sandboxStart, false},
		{"stop", false, sandboxStop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPowerFixture(t)
			if tc.stopped {
				if _, err := f.svc.cancelSandboxWake(ctx, "project-1", f.sandboxID, sandboxStop, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.svc.engine.MarkDirtyAt(ctx, SandboxResourceType, f.id, time.Now().Add(5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.cancelSandboxWake(ctx, "project-1", f.sandboxID, tc.instruction, nil); err != nil {
				t.Fatal(err)
			}
			rows, err := f.svc.engine.ListDirty(ctx, SandboxResourceType)
			if err != nil || len(rows) != 1 {
				t.Fatalf("dirty rows = %v, %v; want the box's create", rows, err)
			}
			if due := !rows[0].NotBefore.After(time.Now()); due != tc.want {
				t.Fatalf("create due = %v, want %v (not before %s)", due, tc.want, rows[0].NotBefore)
			}
		})
	}
}
