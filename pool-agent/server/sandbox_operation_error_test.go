package server

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/discobox-ai/discobox/pkg/callbudget"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// A call whose budget ran out after its operation was accepted is answered
// operation-running, and one that ran out before is answered call-budget-spent
// (ADR 26-12-12-825 §3). The budget's end is what the request's context says
// either way, so the typed answer is read first.
func TestACallBudgetThatEndedAnAcceptedOperationIsAnsweredOperationRunning(t *testing.T) {
	service := &sandboxService{}
	spent, cancel := context.WithCancelCause(context.Background())
	cancel(callbudget.ErrSpent)

	running := &sandboxruntime.OperationRunningError{Kind: "start", Err: context.Cause(spent)}
	response := service.NewError(spent, mapRuntimeError(sandboxruntime.PowerOutcome(running)))
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.StatusCode)
	}
	if errorType, ok := response.Response.Type.Get(); !ok || errorType.String() != workerapimodel.ErrorTypeOperationRunning {
		t.Fatalf("type = %v, want operation-running", errorType)
	}

	queued := context.Canceled
	response = service.NewError(spent, mapRuntimeError(sandboxruntime.PowerOutcome(queued)))
	if errorType, ok := response.Response.Type.Get(); !ok || errorType.String() != workerapimodel.ErrorTypeCallBudgetSpent {
		t.Fatalf("a call that gave up on the lock: type = %v, want call-budget-spent", errorType)
	}
}

// A stop whose budget ran out behind an accepted operation is answered
// behind-operation, naming it, and did nothing.
func TestAStopBehindAnAcceptedOperationIsAnsweredBehindOperation(t *testing.T) {
	service := &sandboxService{}
	spent, cancel := context.WithCancelCause(context.Background())
	cancel(callbudget.ErrSpent)
	behind := &sandboxruntime.BehindOperationError{Kind: "start", Err: context.Cause(spent)}
	if !errors.Is(behind, sandboxruntime.ErrBehindOperation) {
		t.Fatal("a BehindOperationError is not ErrBehindOperation")
	}
	response := service.NewError(spent, mapRuntimeError(sandboxruntime.PowerOutcome(behind)))
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.StatusCode)
	}
	if errorType, ok := response.Response.Type.Get(); !ok || errorType.String() != workerapimodel.ErrorTypeBehindOperation {
		t.Fatalf("type = %v, want behind-operation", errorType)
	}
	if detail, _ := response.Response.Detail.Get(); detail == "" {
		t.Fatal("the answer names nothing of the operation")
	}
}
