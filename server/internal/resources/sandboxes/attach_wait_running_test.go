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
)

// runningProvider answers every start an action asks for as the pool does
// that accepted it and goes on with it (ADR 26-12-12-825 §3), until it is told
// the box came up.
type runningProvider struct {
	*provisioningProvider
	up     atomic.Bool
	starts atomic.Int32
}

func (p *runningProvider) EnsureRunning(context.Context, sandbox.SandboxRef, []byte) error {
	p.starts.Add(1)
	if p.up.Load() {
		return nil
	}
	return fmt.Errorf("%w: a start of this sandbox is running", sandbox.ErrPoolOperationRunning)
}

// An action whose ensure-running the pool answers as going on is not the pool
// coming online: its wait goes on past the pool-host ceiling, which is for a
// pool that does not answer, and takes the box when it comes up.
func TestAnActionWaitsOnAStartThePoolGoesOnWithPastThePoolHostCeiling(t *testing.T) {
	service, provisioning, _ := attachWaitFixture(t)
	provisioning.ready.Store(true)
	provider := &runningProvider{provisioningProvider: provisioning}
	manager := sandbox.NewProviderManager(service.store)
	manager.RegisterProvider("test", provider)
	manager.SetDefault("test")
	service.sandboxProviders = manager
	restoreCeiling, restoreInterval := sandboxPoolHostWaitCeiling, sandboxReachablePollInterval
	sandboxPoolHostWaitCeiling, sandboxReachablePollInterval = 100*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { sandboxPoolHostWaitCeiling, sandboxReachablePollInterval = restoreCeiling, restoreInterval })
	go func() {
		time.Sleep(500 * time.Millisecond)
		provider.up.Store(true)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lease, _, err := service.AcquireSandboxHTTPClient(ctx, "project-1", "sb-1", nil, services.SandboxAction("exec attach"))
	if err != nil {
		t.Fatalf("action = %v, want the box that came up after the pool-host ceiling", err)
	}
	lease.Release()
	if provider.starts.Load() < 3 {
		t.Fatalf("starts asked = %d, want the wait to have asked again while the start went on", provider.starts.Load())
	}
}

// A wake whose start the pool answers as going on keeps its wake: its next
// attempt carries the same epoch and wake time, and joins the start or reads
// its outcome.
func TestAWakeStartThePoolGoesOnWithIsKept(t *testing.T) {
	running := fmt.Errorf("%w: a start of this sandbox is running", sandbox.ErrPoolOperationRunning)
	if !startNotTaken(context.Background(), running) {
		t.Fatal("a wake whose start the pool goes on with is spent")
	}
}

// An explicit stop behind a start the pool accepted is told so, and that the
// stop was not done. The wait's error is the pool not answering for every other
// caller (a teardown retries it), and the person is not told the pool is down.
func TestAStopBehindAStartIsToldThatAStartIsStillRunning(t *testing.T) {
	behind := fmt.Errorf("%w: a start of this sandbox is running", sandbox.ErrPoolBehindOperation)
	if !errors.Is(behind, sandbox.ErrPoolNotReachable) {
		t.Fatal("the stop behind a start is not read as not answered by a teardown")
	}
	refusal := runtimeRefusal(behind, "stop", &model.Sandbox{})
	var status apperrors.StatusError
	if !errors.As(refusal, &status) || status.Status != http.StatusConflict {
		t.Fatalf("stop refused with %v, want a 409", refusal)
	}
	if !strings.Contains(refusal.Error(), "an operation the pool accepted is still running") || !strings.Contains(refusal.Error(), "was not done") || strings.Contains(refusal.Error(), "not answering") {
		t.Fatalf("stop refused with %q, want it to say a start is running and the stop was not done", refusal.Error())
	}
}

// A restart the pool goes on with is not sent again: the answer says it goes
// on, and the wait of a power instruction returns it at once, even in a wait
// that a rebuild has begun, where every other "not yet" is retried. An action's
// wait, which has nothing better to do, does wait on it.
func TestARestartThePoolGoesOnWithIsNotAskedAgain(t *testing.T) {
	running := fmt.Errorf("%w: a restart of this sandbox is running", sandbox.ErrPoolOperationRunning)
	refusal := runtimeRefusal(running, "restart", &model.Sandbox{})
	if !strings.Contains(refusal.Error(), "goes on on its pool") {
		t.Fatalf("restart answered %q, want it said to go on", refusal.Error())
	}
	service, provisioning, _ := attachWaitFixture(t)
	provisioning.ready.Store(true)
	restoreInterval := sandboxReachablePollInterval
	sandboxReachablePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { sandboxReachablePollInterval = restoreInterval })
	asked := func(wait useWait) int {
		var attempts atomic.Int32
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, _ = service.awaitUsable(ctx, "project-1", "sb-1", services.SandboxAction("restart"), wait, func(context.Context, *useWaitBudget) (*model.Sandbox, error) {
			attempts.Add(1)
			return nil, running
		})
		return int(attempts.Load())
	}
	if n := asked(waitOnceRebuilding); n != 1 {
		t.Fatalf("a restart wait asked the pool %d times, want once", n)
	}
	if n := asked(waitFromTheStart); n < 2 {
		t.Fatalf("an action's wait asked the pool %d times, want it to wait", n)
	}
}
