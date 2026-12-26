package poolruntime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/callbudget"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A write to a sandbox the pool's agent takes and never answers (a sentinel,
// egress or gateway re-delivery, a power instruction, a power-down) ends at
// the deadline of its own as the pool not being reachable, as a teardown
// does, instead of holding the reconcile, and its slot on the node, until the
// caller gives up (#2085). sandboxSentinels and sandboxProxyPolicy run four at
// once server-wide, so four such updates to one hung pool used to stop
// re-delivery to every box on the server. The agent sees the request end, so
// its wait for the sandbox's power lock is abandoned with it.
func TestPoolProviderWriteThePoolDoesNotAnswerIsThePoolNotReachable(t *testing.T) {
	shortCallDeadline(t)
	for name, tc := range map[string]struct {
		route string
		// verb and within are what the error says of the call it cut.
		verb, within string
		call         func(context.Context, *Provider, sandbox.SandboxRef, []byte) error
	}{
		"update": {"/sandbox-1", "update", "2s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, _, err := p.Update(ctx, ref, state, sandbox.UpdateOptions{Sentinels: []string{}})
			return err
		}},
		"start": {"/start", "start", "3s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, err := p.Start(ctx, ref, state)
			return err
		}},
		"stop": {"/stop", "stop", "2s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, err := p.Stop(ctx, ref, state, time.Second)
			return err
		}},
		"restart": {"/restart", "restart", "3s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, err := p.Restart(ctx, ref, state, time.Second)
			return err
		}},
		"suspend": {"/suspend", "suspend", "2s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, err := p.Suspend(ctx, ref, state)
			return err
		}},
		// An action's ensure-running is a start too, and can boot a machine.
		"ensure-running": {"/ensure-running", "start", "3s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			return p.EnsureRunning(ctx, ref, state)
		}},
		"power-down": {"/power-down", "power-down", "2s", func(ctx context.Context, p *Provider, ref sandbox.SandboxRef, state []byte) error {
			_, _, err := p.PowerDown(ctx, ref, state, sandbox.PowerDownIdle)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runtimeProvider, abandoned := newHangingRuntimeProvider(t, "project-1", "pool-1", tc.route)
			manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
			provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
			ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
			state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

			// The reconcile engine's context has no deadline; this one stands
			// in for "forever" so the test ends, and is the stalling agent's
			// much longer cap.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := tc.call(ctx, provider, ref, state)
			if !errors.Is(err, sandbox.ErrPoolNotReachable) || ctx.Err() != nil {
				t.Fatalf("%s the pool never answers = %v (caller's context: %v), want the pool not reachable before the caller gives up", name, err, ctx.Err())
			}
			if want := "pool pool-1 did not answer the " + tc.verb + " of sandbox sandbox-1 within " + tc.within; !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error = %q, want it to say %q", name, err, want)
			}
			select {
			case <-abandoned:
			case <-time.After(5 * time.Second):
				t.Fatalf("the agent's %s request did not end with the server's deadline", name)
			}
		})
	}
}

// A caller that stops waiting on an update is not the pool failing to answer:
// its own context ending is reported as itself.
func TestPoolProviderUpdateCanceledByItsCallerIsNotTheDeadline(t *testing.T) {
	runtimeProvider, _ := newHangingRuntimeProvider(t, "project-1", "pool-1", "/sandbox-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err := provider.Update(ctx, ref, state, sandbox.UpdateOptions{Sentinels: []string{}})
	if err == nil || errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("update canceled by its caller = %v, want the caller's own end", err)
	}
	if ctx.Err() == nil {
		t.Fatal("update returned before its caller's context ended")
	}
}

// queuedUpdateRuntime is an agent whose update waits, as one queued on the
// sandbox's power lock behind a start that never finishes does, for as long
// as its request's context lives, and says why that ended.
type queuedUpdateRuntime struct {
	*sandboxruntime.MemorySandboxRuntime
	ended chan error
}

func (r *queuedUpdateRuntime) UpdateSandbox(ctx context.Context, _ string, _ *workerapimodel.PoolSandboxUpdateRequest) (*sandboxruntime.Sandbox, error) {
	<-ctx.Done()
	r.ended <- context.Cause(ctx)
	return nil, ctx.Err()
}

// The agent stops waiting on an update the server bounded at the server's own
// deadline, less a margin, whether or not the server's going away reaches it
// (#2085): an edge that does not carry the cancel would otherwise leave the
// update queued on the lock, to run after the retry the server sends and put
// back what that retry replaced, a secret unbound or egress narrowed.
func TestPoolAgentEndsABoundedUpdateBeforeTheServerGivesUp(t *testing.T) {
	shortCallDeadline(t)
	runtime := &queuedUpdateRuntime{MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(), ended: make(chan error, 1)}
	provider := newQueuedUpdateProvider(t, runtime)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := provider.Update(ctx, ref, state, sandbox.UpdateOptions{Sentinels: []string{}})
	// The same answer as the server's own deadline gives, though the agent
	// gave up first: a failure here would settle a teardown or spend a wake.
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("update the agent stopped at its budget = %v, want the pool not reachable", err)
	}
	if want := "pool pool-1 did not answer the update of sandbox sandbox-1 within 2s"; !strings.Contains(err.Error(), want) {
		t.Fatalf("update error = %q, want it to say %q", err, want)
	}
	select {
	case cause := <-runtime.ended:
		// Its own budget, not the server's connection closing.
		if !errors.Is(cause, callbudget.ErrSpent) {
			t.Fatalf("the agent's update ended with %v, want its budget spent before the server gave up", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the agent's update never ended")
	}
}

// A caller whose own deadline is shorter than the call's (an action's attach
// wait gives each attempt one) is sent that deadline, and the agent stops a
// margin before it. That is the caller's end, not the pool failing to answer
// within the call's bound: it is reported as itself, once it comes.
func TestPoolAgentBudgetOfAShorterCallerIsTheCallersOwnEnd(t *testing.T) {
	shortCallDeadline(t)
	runtime := &queuedUpdateRuntime{MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(), ended: make(chan error, 1)}
	provider := newQueuedUpdateProvider(t, runtime)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := provider.Update(ctx, ref, state, sandbox.UpdateOptions{Sentinels: []string{}})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("update whose caller's deadline came first = %v, want the caller's own end", err)
	}
	if ctx.Err() == nil {
		t.Fatal("update returned before its caller's deadline")
	}
	if cause := <-runtime.ended; !errors.Is(cause, callbudget.ErrSpent) {
		t.Fatalf("the agent's update ended with %v, want the caller's budget spent", cause)
	}
}

// newQueuedUpdateProvider is a pool provider whose agent is the real router
// over runtime, so the agent applies the call's budget as it does in a pool.
func newQueuedUpdateProvider(t *testing.T, runtime *queuedUpdateRuntime) *Provider {
	t.Helper()
	controlPlaneKey, poolToken := newPoolAgentTestAuth(t, "project-1", "pool-1", poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	router, err := poolagentserver.NewRouter(poolagentserver.Config{
		Identity:              poolagentserver.Identity{ProjectID: "project-1", PoolID: "pool-1"},
		Runtime:               runtime,
		ControlPlanePublicKey: controlPlaneKey,
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	agent := newCreateProtocolTestServer(router)
	t.Cleanup(agent.Close)
	runtimeProvider := &testRuntimeProvider{baseURL: agent.URL, client: agent.Client(), token: poolToken, runtime: runtime.MemorySandboxRuntime}
	return New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: activePool("pool-1"), schedulable: true}, nil, nil, nil)
}
