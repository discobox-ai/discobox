package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// stallingProvider answers every start an action asks for stalled, as a pool
// does that lost sight of it (ADR 26-12-12-853 §3), until it is told the box
// came up.
type stallingProvider struct {
	*provisioningProvider
	up     atomic.Bool
	starts atomic.Int32
}

func (p *stallingProvider) EnsureRunning(context.Context, sandbox.SandboxRef, []byte) error {
	p.starts.Add(1)
	if p.up.Load() {
		return nil
	}
	return fmt.Errorf("%w: apply wrote nothing for 5m0s after its heartbeat", sandbox.ErrPoolOperationStalled)
}

// stallFixture is a ready, stopped sandbox whose pool answers its start
// stalled, with the wait's ceiling and its interval between asks shortened.
func stallFixture(t *testing.T, ceiling, interval time.Duration) (*Service, *stallingProvider) {
	t.Helper()
	service, provisioning, _ := attachWaitFixture(t)
	provisioning.ready.Store(true)
	provider := &stallingProvider{provisioningProvider: provisioning}
	manager := sandbox.NewProviderManager(service.store)
	manager.RegisterProvider("test", provider)
	manager.SetDefault("test")
	service.sandboxProviders = manager
	restoreCeiling, restoreInterval := sandboxPoolHostWaitCeiling, sandboxStallRetryInterval
	sandboxPoolHostWaitCeiling, sandboxStallRetryInterval = ceiling, interval
	t.Cleanup(func() { sandboxPoolHostWaitCeiling, sandboxStallRetryInterval = restoreCeiling, restoreInterval })

	ctx := context.Background()
	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now(),
		Reports: []store.SandboxStateReport{{SandboxID: "sb-1", State: model.SandboxRuntimeStateStopped}},
	}); err != nil {
		t.Fatal(err)
	}
	return service, provider
}

// An action whose start the pool answers stalled waits, since the box may yet
// come up, for at most the pool-host ceiling from the first stalled answer,
// asking again no sooner than every retry interval, and then ends with the
// stall's own message, not the pool coming online (ADR 26-12-12-853 §3).
func TestAnActionWaitsOutAStalledStartToItsCeiling(t *testing.T) {
	service, provider := stallFixture(t, 300*time.Millisecond, 100*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	started := time.Now()
	_, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if !errors.Is(err, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("action = %v, want it ended with the stall", err)
	}
	if !strings.Contains(err.Error(), "apply wrote nothing for 5m0s after its heartbeat") {
		t.Fatalf("action = %q, want the stall's message", err.Error())
	}
	if strings.Contains(err.Error(), "come online") {
		t.Fatalf("action = %q, a stall reported as a pool coming online", err.Error())
	}
	if elapsed := time.Since(started); elapsed < 300*time.Millisecond || elapsed > 10*time.Second {
		t.Fatalf("action waited %s, want its ceiling", elapsed)
	}
	// 300ms at one ask every 100ms at most: four asks, and a margin for
	// the last pass.
	if got := provider.starts.Load(); got < 2 || got > 5 {
		t.Fatalf("starts asked = %d, want one about every retry interval", got)
	}
}

// A box that comes up after its start stalled takes the action that waited on
// it.
func TestAnActionTakesABoxThatCameUpAfterItsStartStalled(t *testing.T) {
	service, provider := stallFixture(t, 10*time.Second, 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		for provider.starts.Load() < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		provider.up.Store(true)
	}()
	lease, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if err != nil {
		t.Fatalf("action = %v, want the box that came up", err)
	}
	lease.Release()
}

// A stall the pool answered an explicit start, or a start on use, with is
// "try again shortly", and a request-run repair it stalled goes on in the
// background; each says the pool's own account, and neither is a 500 or the
// pool unreachable (ADR 26-12-12-853 §3).
func TestAStallIsAnsweredAsOneThatGoesOn(t *testing.T) {
	stall := fmt.Errorf("%w: apply wrote nothing for 5m0s after its heartbeat", sandbox.ErrPoolOperationStalled)
	sb := &model.Sandbox{ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady}}

	refusal := runtimeRefusal(stall, "start", sb)
	var status apperrors.StatusError
	if !errors.As(refusal, &status) || status.Status != http.StatusConflict {
		t.Fatalf("start refused with %v, want a 409", refusal)
	}
	if !errors.Is(refusal, sandbox.ErrPoolOperationStalled) || !strings.Contains(refusal.Error(), "apply wrote nothing") || !strings.Contains(refusal.Error(), "try again shortly") {
		t.Fatalf("start refused with %q, want the stall's message and to try again", refusal.Error())
	}

	waiting := waitingOnPool("repair", "pool-1", stall)
	if !errors.As(waiting, &status) || status.Status != http.StatusConflict {
		t.Fatalf("repair answered %v, want a 409", waiting)
	}
	if !strings.Contains(waiting.Error(), "goes on in the background") || !strings.Contains(waiting.Error(), "apply wrote nothing") {
		t.Fatalf("repair answered %q, want it said to go on, with the stall's message", waiting.Error())
	}

	if !sandboxCanBecomeReachable(stall, sb) {
		t.Fatal("an action's wait does not wait on a stalled start")
	}
}

// A wake's start the pool answered stalled was taken: it spends the wake,
// since keeping it would retry a start that stalls every time, for ever (ADR
// 26-12-12-853 §3).
func TestAStalledWakeStartSpendsTheWake(t *testing.T) {
	stall := fmt.Errorf("%w: archil: GET /api/sandboxes: context deadline exceeded", sandbox.ErrPoolOperationStalled)
	if startNotTaken(context.Background(), stall) {
		t.Fatal("a stalled wake start keeps its wake")
	}
}
