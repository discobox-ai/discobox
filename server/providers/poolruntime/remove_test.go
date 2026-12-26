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

// A create that failed or went unanswered after the agent made the container
// leaves the sandbox with no provider state. Removing it must still ask the
// sandbox's pool to delete it: answering not-found from the empty state lets
// the control plane drop the row while the container stays on the pool.
func TestPoolProviderRemoveWithoutProviderStateDeletesOnThePool(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	if _, err := runtimeProvider.runtime.CreateSandbox(context.Background(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	if _, err := provider.Remove(context.Background(), ref, nil); err != nil {
		t.Fatalf("remove without provider state: %v", err)
	}
	if _, err := runtimeProvider.runtime.GetSandbox(context.Background(), "sandbox-1"); !errors.Is(err, sandboxruntime.ErrNotFound) {
		t.Fatalf("sandbox on the pool after remove: err = %v, want it gone", err)
	}
}

// A sandbox the pool never made is asked of its pool too, and the answer that
// nothing is there lets its row go.
func TestPoolProviderRemoveWithoutProviderStateOfASandboxThePoolNeverMade(t *testing.T) {
	runtimeProvider := newClearCacheRuntimeProvider(t, poolagentserver.ScopeSandboxRead, poolagentserver.ScopeSandboxWrite)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}
	if _, err := provider.Remove(context.Background(), ref, nil); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("remove of a sandbox the pool never made: %v, want nil or not found", err)
	}
}

// A sandbox with no state is the one most likely to sit on a pool that never
// came up, which cannot be deleted while it holds sandboxes. Its delete does
// not wait on that pool: unreachable now, the answer is not-found and the row
// goes, leaving what the pool made to its reaper. A sandbox with state still
// waits for its pool.
func TestPoolProviderRemoveWithoutProviderStateDoesNotWaitOnAnUnreachablePool(t *testing.T) {
	hostDown := fmt.Errorf("pool %q: %w", "pool-1", sandbox.ErrPoolNotReachable)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.unreachable = hostDown
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}

	if _, err := provider.Remove(context.Background(), ref, nil); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("remove without state on an unreachable pool: %v, want not found", err)
	}
	if runtimeProvider.acquireCalls.Load() != 1 || manager.scheduledReconciles != 0 {
		t.Fatalf("acquires = %d, reconciles = %d; want one acquire and no reconcile of the pool", runtimeProvider.acquireCalls.Load(), manager.scheduledReconciles)
	}

	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := provider.Remove(ctx, ref, state); err == nil || errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("remove with state on an unreachable pool: %v, want it to fail and be retried", err)
	}
}

// A pool reached for a sandbox with no state whose agent then does not answer
// the remove is the same pool not there: the answer is not-found and the row
// goes, as when the acquire refuses, never a retry that holds the delete (and
// the pool) on that agent coming back (#1095, #1043).
func TestPoolProviderRemoveWithoutProviderStateDoesNotWaitOnAnUnansweringAgent(t *testing.T) {
	runtimeProvider, sent := newDroppingRuntimeProvider(t, "project-1", "pool-1", "/sandbox-1", 1, nil)
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}

	_, err := provider.Remove(context.Background(), ref, nil)
	if !errors.Is(err, sandbox.ErrNotFound) || errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("remove without state lost to the agent leaving = %v, want not found", err)
	}
	if got := sent.Load(); got != 1 {
		t.Fatalf("remove sent = %d, want 1", got)
	}
}

// An edge refusing the server's credential is no sign the pool's agent is
// gone: it is up, and answers once the server's renewed credential reaches it.
// A remove of a sandbox with no state refused at the edge is retried, never
// settled as not-found with the sandbox left to the reaper.
func TestPoolProviderRemoveWithoutProviderStateWaitsOutAnEdgeRefusal(t *testing.T) {
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(&edgeRefusesFirstLease{testRuntimeProvider: runtimeProvider}, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1"}

	_, err := provider.Remove(context.Background(), ref, nil)
	if errors.Is(err, sandbox.ErrNotFound) || !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("remove without state refused at the edge = %v, want the pool not reachable, to be retried", err)
	}
}
