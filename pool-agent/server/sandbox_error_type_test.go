package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/vm/pkg/machine"
)

// Archived and already-exists are both 409, and the control plane has to tell
// them apart to act on either: one means its create is done, the other that
// nothing will run until the sandbox is unarchived. The type is what carries
// that, since the detail is prose and the status is shared.
func TestArchivedErrorCarriesItsType(t *testing.T) {
	service := &sandboxService{}
	response := service.NewError(context.Background(), mapRuntimeError(sandboxruntime.ErrArchived))

	if response.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusConflict)
	}
	errorType, ok := response.Response.Type.Get()
	if !ok {
		t.Fatal("archived 409 carries no type; the control plane cannot tell it from already-exists")
	}
	if got := errorType.String(); got != workerapimodel.ErrorTypeSandboxArchived {
		t.Fatalf("type = %q, want %q", got, workerapimodel.ErrorTypeSandboxArchived)
	}
	if detail, ok := response.Response.Detail.Get(); !ok || detail != sandboxruntime.ErrArchived.Error() {
		t.Fatalf("detail = %q, want the archived message", detail)
	}
}

// An image the pool cannot obtain is an answer about the sandbox's pin, and the
// control plane records it as the reason the sandbox failed so a client can
// offer the upgrade that fixes it. It is not a 409: an older control plane reads
// every untyped-to-it 409 as "already exists" and would settle the sandbox as
// healthy with no container.
func TestImageUnavailableErrorCarriesItsType(t *testing.T) {
	service := &sandboxService{}
	cause := fmt.Errorf("%w: \"harness:local\" is not on this pool", sandboxruntime.ErrImageUnavailable)
	response := service.NewError(context.Background(), mapRuntimeError(cause))

	if response.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusUnprocessableEntity)
	}
	errorType, ok := response.Response.Type.Get()
	if !ok || errorType.String() != workerapimodel.ErrorTypeSandboxImageUnavailable {
		t.Fatalf("type = %v, want %q", errorType, workerapimodel.ErrorTypeSandboxImageUnavailable)
	}
	if detail, ok := response.Response.Detail.Get(); !ok || detail != cause.Error() {
		t.Fatalf("detail = %q, want the runtime's message", detail)
	}
}

// Only the errors that name a type get one; everything else stays as it was.
func TestUntypedErrorsCarryNoType(t *testing.T) {
	service := &sandboxService{}
	for name, err := range map[string]error{
		"already exists": mapRuntimeError(sandboxruntime.ErrAlreadyExists),
		"not found":      mapRuntimeError(sandboxruntime.ErrNotFound),
	} {
		t.Run(name, func(t *testing.T) {
			response := service.NewError(context.Background(), err)
			if _, ok := response.Response.Type.Get(); ok {
				t.Fatal("error carries a type it never set")
			}
		})
	}
}

// A sandbox whose tree is here and whose container is not is a third 409, and
// the one the control plane has to answer with "repair it" rather than either
// of the other two.
func TestNoContainerErrorCarriesItsType(t *testing.T) {
	service := &sandboxService{}
	response := service.NewError(context.Background(), mapRuntimeError(sandboxruntime.ErrNoContainer))

	if response.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusConflict)
	}
	errorType, ok := response.Response.Type.Get()
	if !ok || errorType.String() != workerapimodel.ErrorTypeSandboxNoContainer {
		t.Fatalf("type = %v, want %q", errorType, workerapimodel.ErrorTypeSandboxNoContainer)
	}
}

// refusingRuntime refuses every power instruction with one error.
type refusingRuntime struct {
	sandboxruntime.Runtime
	err error
}

func (r *refusingRuntime) StartSandbox(context.Context, string, *workerapimodel.PoolSandboxOperationRequest) error {
	return r.err
}

func (r *refusingRuntime) StopSandbox(context.Context, string, *workerapimodel.PoolSandboxOperationRequest) error {
	return r.err
}

func (r *refusingRuntime) RestartSandbox(context.Context, string, *workerapimodel.PoolSandboxOperationRequest) error {
	return r.err
}

func (r *refusingRuntime) EnsureSandboxRunning(context.Context, string) error {
	return r.err
}

func (r *refusingRuntime) PowerDownSandbox(context.Context, string, sandboxruntime.PowerDownReason) (sandboxruntime.Wake, error) {
	return sandboxruntime.Wake{}, r.err
}

// A refused power instruction answers with the runtime's own status, not a 500:
// an id this pool does not hold is not found, and a sandbox with no container
// or an archived one is a conflict that says what to do. The ensure the control
// plane calls before an action answers the same way, and the no-container type
// on it is what the control plane repairs on (ADR 26-10-12-711 §3).
func TestPowerInstructionsMapRuntimeErrors(t *testing.T) {
	identity := Identity{ProjectID: "proj_a", PoolID: "pool_a"}
	cases := map[error]struct {
		status    int
		errorType string
	}{
		sandboxruntime.ErrNotFound:    {status: http.StatusNotFound},
		sandboxruntime.ErrNoContainer: {status: http.StatusConflict, errorType: workerapimodel.ErrorTypeSandboxNoContainer},
		sandboxruntime.ErrArchived:    {status: http.StatusConflict, errorType: workerapimodel.ErrorTypeSandboxArchived},
		// A power-down the sandbox did not confirm changed nothing, and the
		// control plane must tell it from every other 409 to treat it so.
		sandboxruntime.ErrPowerDownRefused: {status: http.StatusConflict, errorType: workerapimodel.ErrorTypeSandboxPowerDownRefused},
	}
	for cause, want := range cases {
		service := &sandboxService{identity: identity, runtime: &refusingRuntime{err: cause}}
		ctx := context.Background()
		req := &workerapimodel.PoolSandboxOperationRequest{}
		operations := map[string]func() error{
			"start": func() error {
				_, err := service.PoolStartSandbox(ctx, req, workerapi.PoolStartSandboxParams{ProjectId: "proj_a", PoolId: "pool_a", SandboxId: "sbx_1"})
				return err
			},
			"stop": func() error {
				_, err := service.PoolStopSandbox(ctx, req, workerapi.PoolStopSandboxParams{ProjectId: "proj_a", PoolId: "pool_a", SandboxId: "sbx_1"})
				return err
			},
			"restart": func() error {
				_, err := service.PoolRestartSandbox(ctx, req, workerapi.PoolRestartSandboxParams{ProjectId: "proj_a", PoolId: "pool_a", SandboxId: "sbx_1"})
				return err
			},
			"ensure-running": func() error {
				_, err := service.PoolEnsureSandboxRunning(ctx, req, workerapi.PoolEnsureSandboxRunningParams{ProjectId: "proj_a", PoolId: "pool_a", SandboxId: "sbx_1"})
				return err
			},
			"power-down": func() error {
				_, err := service.PoolPowerDownSandbox(ctx, &workerapimodel.PoolSandboxPowerDownRequest{Reason: workerapi.PoolSandboxPowerDownRequestReasonSleep}, workerapi.PoolPowerDownSandboxParams{ProjectId: "proj_a", PoolId: "pool_a", SandboxId: "sbx_1"})
				return err
			},
		}
		for name, operate := range operations {
			t.Run(name+"/"+cause.Error(), func(t *testing.T) {
				response := service.NewError(ctx, operate())
				if response.StatusCode != want.status {
					t.Fatalf("status = %d, want %d", response.StatusCode, want.status)
				}
				errorType, _ := response.Response.Type.Get()
				if got := errorType.String(); got != want.errorType {
					t.Fatalf("type = %q, want %q", got, want.errorType)
				}
			})
		}
	}
}

// A power-down stops a sandbox, so it needs the scope stop needs.
func TestPowerDownNeedsSandboxWrite(t *testing.T) {
	if got := requiredPoolOperationScope(workerapi.PoolPowerDownSandboxOperation); got != ScopeSandboxWrite {
		t.Fatalf("power-down scope = %q, want %q", got, ScopeSandboxWrite)
	}
}

// Every power operation needs the scope stop needs: a restart scoped to
// nothing could be asked for with any token the control plane minted for the
// sandbox, such as the one its HTTP proxy carries.
func TestEveryPowerOperationNeedsSandboxWrite(t *testing.T) {
	for _, operation := range []workerapi.OperationName{
		workerapi.PoolStartSandboxOperation,
		workerapi.PoolStopSandboxOperation,
		workerapi.PoolRestartSandboxOperation,
		workerapi.PoolEnsureSandboxRunningOperation,
		workerapi.PoolSuspendSandboxOperation,
		workerapi.PoolPowerDownSandboxOperation,
	} {
		if got := requiredPoolOperationScope(operation); got != ScopeSandboxWrite {
			t.Errorf("%s scope = %q, want %q", operation, got, ScopeSandboxWrite)
		}
	}
}

func (r *refusingRuntime) ArchiveSandbox(context.Context, string) error {
	return r.err
}

func (r *refusingRuntime) DeleteSandbox(context.Context, string) error {
	return r.err
}

// A power operation whose outcome the pool does not know is a 503 typed
// operation-stalled on every power route, which the control plane records
// apart from a failure; one the pool does know failed stays the 500 it was
// (ADR 26-12-12-853 §1). Power-down is not a power operation here and keeps
// its own mapping.
func TestPowerRoutesAnswerAStallAsOperationStalled(t *testing.T) {
	identity := Identity{ProjectID: "proj_a", PoolID: "pool_a"}
	params := struct{ project, pool, sandbox string }{"proj_a", "pool_a", "sbx_1"}
	for name, want := range map[string]struct {
		cause     error
		status    int
		errorType string
	}{
		"provider unavailable":  {fmt.Errorf("archil: GET /api/sandboxes: %w", machine.ErrUnavailable), http.StatusServiceUnavailable, workerapimodel.ErrorTypeOperationStalled},
		"provider timed out":    {fmt.Errorf("archil: GET /api/sandboxes: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, workerapimodel.ErrorTypeOperationStalled},
		"an unclassified fault": {errors.New("the apply exited 1"), http.StatusInternalServerError, ""},
	} {
		service := &sandboxService{identity: identity, runtime: &refusingRuntime{err: want.cause}}
		ctx := context.Background()
		req := &workerapimodel.PoolSandboxOperationRequest{}
		for route, operate := range map[string]func() error{
			"start": func() error {
				_, err := service.PoolStartSandbox(ctx, req, workerapi.PoolStartSandboxParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
				return err
			},
			"stop": func() error {
				_, err := service.PoolStopSandbox(ctx, req, workerapi.PoolStopSandboxParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
				return err
			},
			"restart": func() error {
				_, err := service.PoolRestartSandbox(ctx, req, workerapi.PoolRestartSandboxParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
				return err
			},
			"ensure-running": func() error {
				_, err := service.PoolEnsureSandboxRunning(ctx, req, workerapi.PoolEnsureSandboxRunningParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
				return err
			},
			"archive": func() error {
				return service.PoolArchiveSandbox(ctx, workerapi.PoolArchiveSandboxParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
			},
			"delete": func() error {
				return service.PoolDeleteSandbox(ctx, workerapi.PoolDeleteSandboxParams{ProjectId: params.project, PoolId: params.pool, SandboxId: params.sandbox})
			},
		} {
			t.Run(name+"/"+route, func(t *testing.T) {
				response := service.NewError(ctx, operate())
				if response.StatusCode != want.status {
					t.Fatalf("status = %d, want %d", response.StatusCode, want.status)
				}
				errorType, _ := response.Response.Type.Get()
				if got := errorType.String(); got != want.errorType {
					t.Fatalf("type = %q, want %q", got, want.errorType)
				}
				if detail, _ := response.Response.Detail.Get(); detail != want.cause.Error() {
					t.Fatalf("detail = %q, want the operation's own %q", detail, want.cause.Error())
				}
			})
		}
	}
}

// A lost root is a failed start, a 500 as before, typed so the control plane
// adds no repair advice to it: a repair starts the same disk.
func TestRootLostErrorCarriesItsType(t *testing.T) {
	service := &sandboxService{}
	cause := fmt.Errorf("start sandbox sbx_1's machine: %w", sandboxruntime.ErrRootLost)
	response := service.NewError(context.Background(), mapRuntimeError(sandboxruntime.PowerOutcome(cause)))

	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusInternalServerError)
	}
	errorType, ok := response.Response.Type.Get()
	if !ok || errorType.String() != workerapimodel.ErrorTypeSandboxRootLost {
		t.Fatalf("type = %v, want %q", errorType, workerapimodel.ErrorTypeSandboxRootLost)
	}
	if detail, ok := response.Response.Detail.Get(); !ok || detail != cause.Error() {
		t.Fatalf("detail = %q, want the runtime's message", detail)
	}
}
