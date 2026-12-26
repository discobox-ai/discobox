package poolruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	poolagentserver "github.com/discobox-ai/discobox/pool-agent/server"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A create that never recorded its answer leaves no provider state, while the
// pool may hold the sandbox and report it running. Its power-down must still
// ask the pool the row names: answering not-found from the empty state settles
// the power reconcile, and the sandbox runs for ever (#2251).
func TestPoolProviderPowerDownWithoutProviderStateAsksThePool(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	if _, err := runtimeProvider.runtime.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	if _, _, err := provider.PowerDown(context.Background(), ref, nil, sandbox.PowerDownIdle); err != nil {
		t.Fatalf("power-down without provider state = %v, want the pool that holds the sandbox asked", err)
	}
	if got := memorySandboxStatus(t, runtimeProvider, "sandbox-1"); got != sandboxruntime.StatusStopped {
		t.Fatalf("sandbox status on the pool after an idle power-down = %q, want stopped", got)
	}
}

// A stop is an instruction, and reaches a sandbox with no state the same way:
// on the pool the row names.
func TestPoolProviderStopWithoutProviderStateStopsOnThePool(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	if _, err := runtimeProvider.runtime.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	if _, err := provider.Stop(context.Background(), ref, nil, time.Second); err != nil {
		t.Fatalf("stop without provider state: %v", err)
	}
	if got := memorySandboxStatus(t, runtimeProvider, "sandbox-1"); got != sandboxruntime.StatusStopped {
		t.Fatalf("sandbox status on the pool after stop = %q, want stopped", got)
	}
}

// A pool that holds nothing by the sandbox's id still answers not-found, which
// the power reconcile settles on and an explicit instruction reports as the
// sandbox having no runtime on its pool.
func TestPoolProviderPowerWithoutProviderStateOnAPoolThatHoldsNothingIsNotFound(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}

	if _, _, err := provider.PowerDown(context.Background(), ref, nil, sandbox.PowerDownIdle); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("power-down without state on a pool that holds nothing = %v, want not found", err)
	}
	if _, err := provider.Stop(context.Background(), ref, nil, time.Second); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("stop without state on a pool that holds nothing = %v, want not found", err)
	}
}

// A sandbox with no state whose pool cannot be reached is the pool not being
// reachable, never not-found: a wake's start keeps the wake on the first and
// spends it on the second (startNotTaken), and the power reconcile settles a
// power-down on not-found.
func TestPoolProviderPowerWithoutProviderStateOnAnUnreachablePoolIsNotNotFound(t *testing.T) {
	hostDown := fmt.Errorf("pool %q: %w", "pool-1", sandbox.ErrPoolNotReachable)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = hostDown
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	epoch := int64(3)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", StartEpoch: &epoch}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := provider.Start(ctx, ref, nil); !errors.Is(err, sandbox.ErrPoolNotReachable) || errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("wake start without state on an unreachable pool = %v, want the pool not reachable", err)
	}
	if _, _, err := provider.PowerDown(ctx, ref, nil, sandbox.PowerDownIdle); !errors.Is(err, sandbox.ErrPoolNotReachable) || errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("power-down without state on an unreachable pool = %v, want the pool not reachable", err)
	}
}

// An update is settled on not-found too (an egress policy, secrets, a harness
// change's reservation), so one for a sandbox with no state is delivered to
// the pool the row names, which holds it.
func TestPoolProviderUpdateWithoutProviderStateUpdatesOnThePool(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	if _, err := runtimeProvider.runtime.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	updated, _, err := provider.Update(context.Background(), ref, nil, sandbox.UpdateOptions{SecretEnv: map[string]string{"TOKEN": "x"}})
	if err != nil {
		t.Fatalf("update without provider state = %v, want it delivered to the pool that holds the sandbox", err)
	}
	if updated == nil || updated.ID != "sandbox-1" {
		t.Fatalf("update without provider state answered %+v, want the pool's sandbox-1", updated)
	}
}

func memorySandboxStatus(t *testing.T, runtimeProvider *testRuntimeProvider, sandboxID string) sandboxruntime.Status {
	t.Helper()
	sb, err := runtimeProvider.runtime.GetSandbox(context.Background(), sandboxID)
	if err != nil {
		t.Fatalf("get sandbox %s on the pool: %v", sandboxID, err)
	}
	return sb.Status
}
