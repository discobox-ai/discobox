package sandboxes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

var execReadScope = []string{poolagentauth.ScopeExecRead}

// stateReportSequence orders the reports a test makes. A clock does not: two
// reports can land in one tick of a coarse one, and the second is then
// ignored as no newer than the first.
var stateReportSequence atomic.Int64

func reportRuntimeState(t *testing.T, service *Service, state string) {
	t.Helper()
	if _, err := service.store.ApplySandboxStateReports(context.Background(), store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: stateReportSequence.Add(1), ReportedAt: time.Now().UTC(), Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sb-1", State: state}},
	}); err != nil {
		t.Fatalf("state report: %v", err)
	}
}

func wantStatus(t *testing.T, err error, status int, contains string) {
	t.Helper()
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != status {
		t.Fatalf("error = %v, want status %d", err, status)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("error = %q, want it to say %q", err, contains)
	}
}

// A request a sandbox that is not running cannot answer is refused with how to
// start it, except while it is already on its way up (#1711).
func TestSandboxNotRunningSaysWhatToDo(t *testing.T) {
	ctx := context.Background()
	service, _, _ := attachWaitFixture(t)

	// The fixture's sandbox is still being created: it reads starting.
	err := service.SandboxNotRunning(ctx, "project-1", "sb-1")
	wantStatus(t, err, http.StatusConflict, "discobox sb-1 is still starting")
	if strings.Contains(err.Error(), "discobox start") {
		t.Fatalf("error = %q, want no advice to start a discobox already starting", err)
	}

	sb, err := service.store.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	sb.SetState(model.SandboxStateReady)
	if err := service.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	reportRuntimeState(t, service, model.SandboxRuntimeStateStopped)
	// The CLI knows the answer by these words (sandboxcreate.NotRunning).
	wantStatus(t, service.SandboxNotRunning(ctx, "project-1", "sb-1"), http.StatusConflict, "discobox sb-1 is not running")
	wantStatus(t, service.SandboxNotRunning(ctx, "project-1", "sb-1"), http.StatusConflict, "Start it with `discobox start sb-1`")
	wantStatus(t, service.SandboxNotRunning(ctx, "project-1", "sb-2"), http.StatusNotFound, "")
}

// It is authorized as any other way into a sandbox is.
func TestAcquireRunningSandboxHTTPClientRequiresTheScope(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)
	for name, ctx := range map[string]context.Context{
		"no principal": context.Background(),
		"a user without exec:read": auth.WithPrincipal(context.Background(), auth.Principal{
			Type: auth.PrincipalTypeUser, UserID: "user-1", Scopes: []string{poolagentauth.ScopeSandboxRead},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := service.AcquireRunningSandboxHTTPClient(ctx, "project-1", "sb-1", execReadScope, services.SandboxInspect)
			wantStatus(t, err, http.StatusForbidden, "")
		})
	}
}

// Whether a sandbox is running is its pool agent's to say, so a client is
// leased whatever the row says — a row that still says stopped after an action
// started the sandbox must not turn its reads into stale ones. Only a stopped
// sandbox whose pool cannot be asked is refused as not running.
func TestAcquireRunningSandboxHTTPClientRefusesOnlyAStoppedSandboxOnAnUnreachablePool(t *testing.T) {
	service, provider, _ := attachWaitFixture(t)
	provider.ready.Store(true)

	for _, state := range []string{"", model.SandboxRuntimeStateRunning, model.SandboxRuntimeStateStarting, model.SandboxRuntimeStateStopped} {
		if state != "" {
			reportRuntimeState(t, service, state)
		}
		if lease, _, err := service.AcquireRunningSandboxHTTPClient(metaCaller(), "project-1", "sb-1", execReadScope, services.SandboxInspect); err != nil || lease == nil {
			t.Fatalf("sandbox recorded as %q on a reachable pool: lease = %v, err = %v; want a client", state, lease, err)
		}
	}

	provider.hostDown.Store(true)
	lease, sandboxModel, err := service.AcquireRunningSandboxHTTPClient(metaCaller(), "project-1", "sb-1", execReadScope, services.SandboxInspect)
	if !errors.Is(err, sandbox.ErrNotRunning) || lease != nil {
		t.Fatalf("stopped sandbox, pool unreachable: lease = %v, err = %v; want sandbox.ErrNotRunning and no client", lease, err)
	}
	if sandboxModel == nil || sandboxModel.ID != "sb-1" {
		t.Fatalf("model = %+v", sandboxModel)
	}
	wantStatus(t, err, http.StatusConflict, "is stopped")

	// A running sandbox on an unreachable pool is not refused as not running.
	reportRuntimeState(t, service, model.SandboxRuntimeStateRunning)
	_, _, err = service.AcquireRunningSandboxHTTPClient(metaCaller(), "project-1", "sb-1", execReadScope, services.SandboxInspect)
	if err == nil || errors.Is(err, sandbox.ErrNotRunning) || !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("running sandbox, pool unreachable: err = %v; want the pool's unreachability", err)
	}
}
